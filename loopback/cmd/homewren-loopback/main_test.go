// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import "testing"

// A setting under its old name is an error that gives the new one.
func TestRenamedSettings(t *testing.T) {
	if err := renamed(); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HCP_URL", "https://chat.home.example/v1")
	t.Setenv("HCP_BRIDGE_TOKEN", "made-up")
	want := "renamed settings: HCP_URL is now HOMEWREN_URL, HCP_BRIDGE_TOKEN is now HOMEWREN_BRIDGE_TOKEN"
	if err := renamed(); err == nil || err.Error() != want {
		t.Fatalf("%v, want %s", err, want)
	}
}
