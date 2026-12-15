// SPDX-License-Identifier: AGPL-3.0-or-later

package main

// The shopping lists: one per conversation, kept in a JSON file next to the
// bot (mode 0600: it holds what the household buys, and nothing leaves the
// house). The feed cursor is stored with them, so a restart resumes exactly
// where the bot stopped.

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

type item struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
	Qty  int    `json:"qty,omitempty"`
	By   string `json:"by"`
}

type list struct {
	Items []item `json:"items"`
	Next  int    `json:"next"`
}

type store struct {
	path string
	mu   sync.Mutex
	data struct {
		Cursor int64            `json:"cursor"`
		Lists  map[string]*list `json:"lists"` // by conversation id
	}
}

func openStore(path string) (*store, error) {
	s := &store{path: path}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, &s.data); err != nil {
			return nil, err
		}
	}
	if s.data.Lists == nil {
		s.data.Lists = map[string]*list{}
	}
	return s, nil
}

// save writes the file atomically: a crash leaves the old one or the new one.
func (s *store) save() error {
	b, err := json.MarshalIndent(&s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *store) cursor() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.Cursor
}

func (s *store) setCursor(c int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data.Cursor = c
	return s.save()
}

// update runs fn on a conversation's list and saves.
func (s *store) update(conv string, fn func(l *list)) (list, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.data.Lists[conv]
	if l == nil {
		l = &list{Next: 1}
		s.data.Lists[conv] = l
	}
	fn(l)
	if len(l.Items) == 0 {
		delete(s.data.Lists, conv)
	}
	return list{Items: slices.Clone(l.Items), Next: l.Next}, s.save()
}

// add puts an item on the list, or raises the quantity of one already there.
func (l *list) add(text string, qty int, by string) item {
	for i := range l.Items {
		if strings.EqualFold(l.Items[i].Text, text) {
			l.Items[i].Qty = max(l.Items[i].Qty, 1) + max(qty, 1)
			return l.Items[i]
		}
	}
	it := item{ID: l.Next, Text: text, Qty: qty, By: by}
	l.Next++
	l.Items = append(l.Items, it)
	return it
}

// remove takes an item off by id, or by name; it returns what it removed.
func (l *list) remove(id int, text string) (item, bool) {
	for i, it := range l.Items {
		if (id != 0 && it.ID == id) || (text != "" && strings.EqualFold(it.Text, text)) {
			l.Items = slices.Delete(l.Items, i, i+1)
			return it, true
		}
	}
	return item{}, false
}

func (it item) String() string {
	if it.Qty > 1 {
		return it.Text + " ×" + itoa(it.Qty)
	}
	return it.Text
}
