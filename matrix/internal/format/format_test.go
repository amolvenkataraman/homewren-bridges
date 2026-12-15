// SPDX-License-Identifier: AGPL-3.0-or-later

package format

import (
	"reflect"
	"testing"

	"hcp-bridges/matrix/internal/hcp"
)

func mentionOut(addr string) (string, string, bool) {
	if addr == "mx.charlie__remote.example" {
		return "@charlie:remote.example", "Charlie", true
	}
	return "", "", false
}

func mentionIn(uid string) (string, bool) {
	if uid == "@alice:home.example" {
		return "alice", true
	}
	return "", false
}

func TestToMatrix(t *testing.T) {
	body, html, mentions := ToMatrix("Hi Charlie, read this <now>", []hcp.Span{
		{T: "mention", S: 3, E: 10, Addr: "mx.charlie__remote.example"},
		{T: "bold", S: 12, E: 21},
		{T: "italic", S: 17, E: 21},
		{T: "link", S: 22, E: 27, Href: "https://example.org/?a=1&b=2"},
	}, mentionOut)
	if body != "Hi Charlie, read this <now>" {
		t.Errorf("body %q", body)
	}
	want := `Hi <a href="https://matrix.to/#/@charlie:remote.example">Charlie</a>, <strong>read <em>this</em></strong> <a href="https://example.org/?a=1&amp;b=2">&lt;now&gt;</a>`
	if html != want {
		t.Errorf("html\n got %s\nwant %s", html, want)
	}
	if !reflect.DeepEqual(mentions, []string{"@charlie:remote.example"}) {
		t.Errorf("mentions %v", mentions)
	}
}

func TestToMatrixPlainAndUnsafe(t *testing.T) {
	if _, html, _ := ToMatrix("plain", nil, nil); html != "" {
		t.Errorf("plain text got html %q", html)
	}
	_, html, _ := ToMatrix("click", []hcp.Span{{T: "link", S: 0, E: 5, Href: "javascript:alert(1)"}}, nil)
	if html != "click" {
		t.Errorf("unsafe link kept: %q", html)
	}
}

func TestFromMatrixHTML(t *testing.T) {
	text, spans := FromMatrix("fallback", "org.matrix.custom.html",
		`<mx-reply><blockquote>quoted</blockquote></mx-reply>Hey <a href="https://matrix.to/#/@alice:home.example">Alice</a>, <b>bold</b> &amp; <code>x&lt;y</code><br>see <a href="https://example.org">this</a> <a href="javascript:x">no</a>`,
		true, mentionIn)
	if text != "Hey Alice, bold & x<y\nsee this no" {
		t.Fatalf("text %q", text)
	}
	want := []hcp.Span{
		{T: "mention", S: 4, E: 9, Addr: "alice"},
		{T: "bold", S: 11, E: 15},
		{T: "code", S: 18, E: 21},
		{T: "link", S: 26, E: 30, Href: "https://example.org"},
	}
	if !reflect.DeepEqual(spans, want) {
		t.Fatalf("spans\n got %+v\nwant %+v", spans, want)
	}
}

func TestRoundTrip(t *testing.T) {
	spans := []hcp.Span{{T: "bold", S: 0, E: 4}, {T: "code", S: 5, E: 9}}
	_, html, _ := ToMatrix("bold code ünï", spans, nil)
	text, back := FromMatrix("", "org.matrix.custom.html", html, false, nil)
	if text != "bold code ünï" || !reflect.DeepEqual(back, spans) {
		t.Fatalf("round trip: %q %+v", text, back)
	}
}

func TestStripReplyFallback(t *testing.T) {
	got := StripReplyFallback("> <@charlie:remote.example> original\n> more\n\nmy answer")
	if got != "my answer" {
		t.Fatalf("got %q", got)
	}
	if StripReplyFallback("no quote") != "no quote" {
		t.Fatal("changed a plain body")
	}
}
