// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mxid maps Matrix user IDs to HCP addresses for bridged users
// (spec §3.2, §10.3) and reads what a person typed after "matrix/" in New
// chat (§10.5).
//
// A remote Matrix user such as @Sam:matrix.org is the HCP user
// "matrix/sam:matrix.org": the network, a slash, and the Matrix ID without
// its leading "@", in lowercase (HCP addresses are case-insensitive). hcpd
// keeps the exact Matrix ID as the user's remote_id, so nothing depends on
// reversing the address.
package mxid

import (
	"fmt"
	"strings"
	"unicode"
)

// Net is the network code of Matrix bridged users (spec §10.1).
const Net = "matrix"

// Split returns the localpart and server name of a Matrix user ID.
func Split(userID string) (localpart, server string, err error) {
	if !strings.HasPrefix(userID, "@") {
		return "", "", fmt.Errorf("mxid: %q is not a user ID", userID)
	}
	local, srv, ok := strings.Cut(userID[1:], ":")
	if !ok || local == "" || srv == "" {
		return "", "", fmt.Errorf("mxid: %q is not a user ID", userID)
	}
	return local, srv, nil
}

// Server returns the server name of a Matrix user ID, or "" if it is malformed.
func Server(userID string) string {
	_, srv, err := Split(userID)
	if err != nil {
		return ""
	}
	return srv
}

// Addr returns the HCP address of a remote Matrix user:
// "matrix/<localpart>:<server>", lowercase, without the leading "@".
func Addr(userID string) (string, error) {
	if _, _, err := Split(userID); err != nil {
		return "", err
	}
	return Net + "/" + strings.ToLower(userID[1:]), nil
}

// IsAddr reports whether addr is a Matrix bridged user's address.
func IsAddr(addr string) bool { return strings.HasPrefix(addr, Net+"/") }

// Target kinds, for what a person typed after "matrix/" (spec §10.5).
const (
	TargetUser  = "user"
	TargetAlias = "alias" // #room:server
	TargetRoom  = "room"  // !id:server
)

// ParseTarget reads the text after "matrix/" in New chat: a user ID with or
// without its "@" ("bob:matrix.org", "@bob:matrix.org"), a room alias
// ("#club:matrix.org") or a room ID ("!abc:matrix.org"). It returns the kind
// and the Matrix identifier, with "@" added for a user. Case is kept: Matrix
// compares IDs exactly.
func ParseTarget(text string) (kind, ident string, err error) {
	t := strings.TrimSpace(text)
	if t == "" {
		return "", "", fmt.Errorf("Type a Matrix user ID, such as bob:matrix.org.")
	}
	for _, r := range t {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", "", fmt.Errorf("%q isn't a Matrix ID: it has spaces in it.", t)
		}
	}
	kind = TargetUser
	switch t[0] {
	case '#':
		kind = TargetAlias
	case '!':
		kind = TargetRoom
	case '@':
		t = t[1:]
	}
	body := t
	if kind != TargetUser {
		body = t[1:]
	}
	local, srv, ok := strings.Cut(body, ":")
	if !ok || local == "" || srv == "" || strings.ContainsAny(local, "@#!") {
		return "", "", fmt.Errorf("%q isn't a Matrix ID. Type it like bob:matrix.org.", strings.TrimSpace(text))
	}
	if kind == TargetUser {
		return kind, "@" + t, nil
	}
	return kind, t, nil
}
