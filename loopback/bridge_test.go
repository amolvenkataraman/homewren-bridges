// SPDX-License-Identifier: AGPL-3.0-or-later

package loopback

import (
	"os"
	"path/filepath"
	"testing"
)

// A bridge.json from before the protocol was renamed keeps its place in the
// home server's feed.
func TestCursorFromBeforeTheRename(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bridge.json"), []byte(`{"HCPCursor":77,"LoopCursor":5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 { // as it was, and as this version saves it
		b, err := New(Config{HFCPURL: "http://127.0.0.1:1/v1", Token: "t", StateDir: dir})
		if err != nil {
			t.Fatal(err)
		}
		if b.state.HFCPCursor != 77 || b.state.LoopCursor != 5 {
			t.Fatalf("state %+v", b.state)
		}
		if err := b.saveState(); err != nil {
			t.Fatal(err)
		}
	}
}
