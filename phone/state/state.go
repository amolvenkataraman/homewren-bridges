// SPDX-License-Identifier: AGPL-3.0-or-later

// Package state keeps the bridge's memory: a small key-value table in one
// file, as a snapshot plus a journal of the changes since (one JSON line
// each, synced), so a crash loses nothing and no database is needed. The
// file is 0600 and locked: two bridges can't share it.
package state

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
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
	f     *os.File
	lines int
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
		return nil, fmt.Errorf("%s is in use by another hcp-phone", path)
	}
	s := &Store{path: path, lock: lock, m: map[string]json.RawMessage{}}
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		lock.Close()
		return nil, err
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 16<<20)
	end := 0
	for sc.Scan() {
		var r record
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			if end+len(sc.Bytes()) >= len(b) {
				break // the last line, cut short by a crash: it was never acknowledged
			}
			lock.Close()
			return nil, fmt.Errorf("%s is damaged after byte %d: %w", path, end, err)
		}
		end += len(sc.Bytes()) + 1
		s.lines++
		if r.V == nil {
			delete(s.m, r.K)
		} else {
			s.m[r.K] = r.V
		}
	}
	if err := sc.Err(); err != nil {
		lock.Close()
		return nil, err
	}
	if err := s.compact(); err != nil {
		lock.Close()
		return nil, err
	}
	return s, nil
}

// compact writes the table afresh, atomically, and reopens the journal.
func (s *Store) compact() error {
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	for _, k := range s.keys("") {
		b, _ := json.Marshal(record{k, s.m[k]})
		w.Write(append(b, '\n'))
	}
	if err = errors.Join(w.Flush(), f.Sync(), f.Close(), os.Rename(tmp, s.path)); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(s.path)); err == nil {
		d.Sync()
		d.Close()
	}
	if s.f != nil {
		s.f.Close()
	}
	s.lines = len(s.m)
	s.f, err = os.OpenFile(s.path, os.O_APPEND|os.O_WRONLY, 0o600)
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
	if _, err = s.f.Write(append(b, '\n')); err == nil {
		err = s.f.Sync()
	}
	if err != nil {
		return fmt.Errorf("saving state: %w", err)
	}
	if r.V == nil {
		delete(s.m, r.K)
	} else {
		s.m[r.K] = r.V
	}
	if s.lines++; s.lines > 2*len(s.m)+5000 {
		return s.compact()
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
