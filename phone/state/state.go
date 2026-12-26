// SPDX-License-Identifier: AGPL-3.0-or-later

// Package state keeps the bridge's memory: a small key-value table in one
// file, as a snapshot plus a journal of the changes since (one JSON line
// each, synced), so a crash loses nothing and no database is needed. The
// file is 0600 and locked: two bridges can't share it.
//
// A write that fails is taken back, so the next one doesn't join what is
// left of it. If a line can't be read all the same, the rest still is; the
// file is kept as it was beside the new one, and Damage says what is gone.
package state

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

type record struct {
	K string          `json:"k"`
	V json.RawMessage `json:"v,omitempty"` // absent: deleted
}

// Store is the table.
type Store struct {
	path string
	lock *os.File

	mu    sync.Mutex
	m     map[string]json.RawMessage
	f     file
	size  int64 // of the good part of the file
	torn  bool  // there is more behind it
	lines int
	lost  []string
}

// file is an *os.File, but for tests.
type file interface {
	Write([]byte) (int, error)
	Sync() error
	Truncate(int64) error
	Close() error
}

var create = createFile

func createFile(path string) (file, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
}

// Damage lists what couldn't be read when the file was opened: the key of
// each entry, or "" where not even that is left.
func (s *Store) Damage() []string { return s.lost }

func (s *Store) apply(r record) {
	if r.V == nil {
		delete(s.m, r.K)
	} else {
		s.m[r.K] = r.V
	}
}

var (
	start = []byte(`{"k":`) // of every record; inside a string the quotes are escaped
	keyRE = regexp.MustCompile(`^\{"k":("(?:[^"\\]|\\.)*")`)
)

// read takes in one line: one record, unless a write was cut short and the
// next went on behind it.
func (s *Store) read(line []byte) {
	var r record
	if json.Unmarshal(line, &r) == nil && r.K != "" {
		s.apply(r)
		s.lines++
		return
	}
	found := false
	for len(line) > 0 {
		i := bytes.Index(line, start)
		if i < 0 {
			break
		}
		found, line = true, line[i:]
		r = record{}
		d := json.NewDecoder(bytes.NewReader(line))
		if d.Decode(&r) == nil && r.K != "" {
			s.apply(r)
			s.lines++
			line = line[d.InputOffset():]
			continue
		}
		key := ""
		if m := keyRE.FindSubmatch(line); m != nil {
			json.Unmarshal(m[1], &key)
		}
		s.lost = append(s.lost, key)
		line = line[len(start):]
	}
	if !found {
		s.lost = append(s.lost, "")
	}
}

// Open reads the table at path, creating it if there is none.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("%s is in use by another homewren-phone", path)
	}
	s := &Store{path: path, lock: lock, m: map[string]json.RawMessage{}}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		lock.Close()
		return nil, err
	}
	for rest := b; len(rest) > 0; {
		line, next, whole := bytes.Cut(rest, []byte("\n"))
		if rest = next; whole || json.Valid(line) { // else a crash cut the last one short: it was never acknowledged
			s.read(line)
		}
	}
	if len(s.lost) > 0 {
		if s.lines == 0 {
			lock.Close()
			return nil, fmt.Errorf("%s isn't a state file, or nothing in it can be read", path)
		}
		if err := os.WriteFile(path+".damaged-"+time.Now().UTC().Format("20060102-150405"), b, 0o600); err != nil {
			lock.Close()
			return nil, fmt.Errorf("%s is damaged, and no copy of it could be kept: %w", path, err)
		}
	}
	if err := s.compact(); err != nil {
		lock.Close()
		return nil, err
	}
	return s, nil
}

// compact writes the table afresh, atomically, and reopens the journal. If
// it fails before that the old file stays as it is.
func (s *Store) compact() error {
	tmp := s.path + ".tmp"
	f, err := create(tmp)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	size := int64(0)
	for _, k := range s.keys("") {
		b, _ := json.Marshal(record{k, s.m[k]})
		n, _ := w.Write(append(b, '\n'))
		size += int64(n)
	}
	if err = w.Flush(); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Rename(tmp, s.path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if d, err := os.Open(filepath.Dir(s.path)); err == nil {
		d.Sync()
		d.Close()
	}
	if s.f != nil {
		s.f.Close()
	}
	j, err := os.OpenFile(s.path, os.O_APPEND|os.O_WRONLY, 0o600)
	s.f, s.size, s.torn, s.lines = j, size, err != nil, len(s.m)
	return err
}

// mend takes back what a failed write left in the file.
func (s *Store) mend() error {
	err := s.f.Truncate(s.size)
	if err == nil {
		err = s.f.Sync()
	}
	if err != nil {
		err = s.compact()
	}
	s.torn = err != nil
	return err
}

func (s *Store) keys(prefix string) []string {
	var out []string
	for k := range s.m {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func (s *Store) write(r record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if s.torn { // never write behind a torn line
		if err := s.mend(); err != nil {
			return fmt.Errorf("saving state: %w", err)
		}
	}
	if _, err = s.f.Write(b); err == nil {
		err = s.f.Sync()
	}
	if err != nil {
		s.mend() // tried again before the next write
		return fmt.Errorf("saving state: %w", err)
	}
	s.size += int64(len(b))
	s.apply(r)
	if s.lines++; s.lines > 2*len(s.m)+5000 {
		s.compact() // if it can't, the journal just goes on; r is safe
	}
	return nil
}

// Put saves v under k; it is on disk when Put returns.
func (s *Store) Put(k string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.write(record{k, b})
}

// Get reads k into v and says whether it was there.
func (s *Store) Get(k string, v any) bool {
	s.mu.Lock()
	b, ok := s.m[k]
	s.mu.Unlock()
	return ok && json.Unmarshal(b, v) == nil
}

// Delete removes k.
func (s *Store) Delete(k string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.m[k]; !ok {
		return nil
	}
	return s.write(record{K: k})
}

// Keys lists the keys with a prefix, sorted.
func (s *Store) Keys(prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keys(prefix)
}

// Close releases the file.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return errors.Join(s.f.Close(), s.lock.Close())
}
