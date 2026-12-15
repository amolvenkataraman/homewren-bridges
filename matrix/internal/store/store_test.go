// SPDX-License-Identifier: AGPL-3.0-or-later

package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPersistAndReindex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); !errors.Is(err, ErrLocked) {
		t.Fatalf("second open: %v, want ErrLocked", err)
	}
	err = s.Update(func(d *Data) error {
		d.PutPortal(&Portal{RoomID: "!r:x", ConvID: "c_1", Owner: "alice"})
		d.PutLink(&Link{EventID: "$a", MsgID: "m_1", ConvID: "c_1", N: 3, Extra: []string{"$b"}})
		d.AddEdit(d.LinkByEvent("$a"), "$c")
		d.PutReaction(&Reaction{EventID: "$r", MsgID: "m_1", Key: "+", Addr: "alice"})
		d.PutAccount(&Account{Addr: "alice", UserID: "@alice:x"})
		d.Cursor = 42
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.View(func(d *Data) {
		if d.PortalByConv("c_1") == nil || d.LinkByMsg("m_1") == nil || !d.IsSecondary("$b") || !d.IsSecondary("$c") ||
			d.ReactionFor("m_1", "+", "alice") == nil || d.Cursor != 42 || d.LatestLinkUpTo("c_1", 5).EventID != "$a" {
			t.Fatal("indexes not rebuilt after reload")
		}
		if addr, ok := d.AccountByUser("@alice:x"); !ok || addr != "alice" {
			t.Fatal("account index")
		}
	})
}

// A store written by the address-range gateway ("mx." usernames, grants)
// opens with the same account and sealed token, and its bridged users
// renamed to matrix/ addresses everywhere.
func TestMigrateFromAddressRange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	old := `{"cursor":7,"started":true,"bridge_device":"d_1","grants":{"alice":true},
"accounts":{"alice":{"addr":"alice","user_id":"@alice:home.example","device_id":"DEV","homeserver":"http://hs","token":"v1:sealed","next_batch":"s9","created":1}},
"portals":{"!r:x":{"room_id":"!r:x","conv_id":"c_1","owner":"alice","members":{"alice":true,"mx._43harlie__remote.example":true},"servers":["home.example","remote.example"],"reported_encrypted":true,"created":1}},
"links":{},"reactions":{"$r":{"event_id":"$r","room_id":"!r:x","msg_id":"m_1","key":"+","addr":"mx._43harlie__remote.example","sender":"@Charlie:remote.example"}},
"ghosts":{"@Charlie:remote.example":{"user_id":"@Charlie:remote.example","username":"mx._43harlie__remote.example","display_name":"Charlie"},
"@dave:remote.example":{"user_id":"@dave:remote.example","username":"matrix/dave:remote.example~2","display_name":"Dave"}},
"invites":{},"handled":{},"echoes":{}}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.View(func(d *Data) {
		a := d.Accounts["alice"]
		if a == nil || a.Token != "v1:sealed" || a.NextBatch != "s9" || d.Cursor != 7 || !d.Started {
			t.Fatalf("account or positions lost: %+v", a)
		}
		if g := d.Ghosts["@Charlie:remote.example"]; g.Addr != "matrix/charlie:remote.example" {
			t.Fatalf("ghost not migrated: %+v", g)
		}
		if g := d.Ghosts["@dave:remote.example"]; g.Addr != "matrix/dave:remote.example~2" {
			t.Fatalf("an address hcpd chose must be kept: %+v", g)
		}
		p := d.PortalByConv("c_1")
		if !p.Members["matrix/charlie:remote.example"] || p.Members["mx._43harlie__remote.example"] || !p.Members["alice"] {
			t.Fatalf("members %v", p.Members)
		}
		if d.ReactionFor("m_1", "+", "matrix/charlie:remote.example") == nil {
			t.Fatal("reaction not migrated")
		}
		if d.GhostByAddr("matrix/charlie:remote.example") == nil {
			t.Fatal("GhostByAddr")
		}
	})
	if err := s.Update(func(d *Data) error { return nil }); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "grants") || strings.Contains(string(raw), "mx._43") {
		t.Fatalf("old fields written back: %s", raw)
	}
}
