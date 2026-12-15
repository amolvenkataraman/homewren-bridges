// SPDX-License-Identifier: AGPL-3.0-or-later

// Package format converts between HCP message bodies (plain text plus
// code-point spans, spec §6.5) and Matrix message content (body plus
// org.matrix.custom.html). It knows a small, safe subset of HTML: bold,
// italic, code, links and user mentions. Everything else is kept as text.
package format

import (
	"html"
	"sort"
	"strings"
	"unicode/utf8"

	"hcp-bridges/matrix/internal/hcp"
)

// MentionOut resolves an HCP address to a Matrix user ID and display name.
type MentionOut func(addr string) (userID, name string, ok bool)

// MentionIn resolves a Matrix user ID to an HCP address.
type MentionIn func(userID string) (addr string, ok bool)

// ToMatrix renders an HCP body. html is "" when the text has no spans, and
// mentions lists the Matrix users mentioned (for m.mentions).
func ToMatrix(text string, spans []hcp.Span, mention MentionOut) (body, htmlOut string, mentions []string) {
	if len(spans) == 0 {
		return text, "", nil
	}
	runes := []rune(text)
	sorted := append([]hcp.Span(nil), spans...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].S != sorted[j].S {
			return sorted[i].S < sorted[j].S
		}
		return sorted[i].E > sorted[j].E
	})
	type open struct {
		end   int
		close string
	}
	var b strings.Builder
	var stack []open
	var plain strings.Builder // body with mention names, like Matrix clients
	next := 0
	closeUntil := func(pos int) {
		for len(stack) > 0 && stack[len(stack)-1].end <= pos {
			b.WriteString(stack[len(stack)-1].close)
			stack = stack[:len(stack)-1]
		}
	}
	writeText := func(from, to int) {
		seg := string(runes[from:to])
		plain.WriteString(seg)
		b.WriteString(strings.ReplaceAll(html.EscapeString(seg), "\n", "<br>"))
	}
	for _, sp := range sorted {
		if sp.S < next || sp.E <= sp.S || sp.E > len(runes) {
			continue // overlapping or out of range: keep as text
		}
		// Close spans that end before this one starts, writing text between.
		for len(stack) > 0 && stack[len(stack)-1].end <= sp.S {
			top := stack[len(stack)-1]
			writeText(next, top.end)
			next = top.end
			closeUntil(next)
		}
		if len(stack) > 0 && sp.E > stack[len(stack)-1].end {
			continue // crosses its parent: keep as text
		}
		writeText(next, sp.S)
		next = sp.S
		switch sp.T {
		case "bold":
			b.WriteString("<strong>")
			stack = append(stack, open{sp.E, "</strong>"})
		case "italic":
			b.WriteString("<em>")
			stack = append(stack, open{sp.E, "</em>"})
		case "code":
			b.WriteString("<code>")
			stack = append(stack, open{sp.E, "</code>"})
		case "link":
			if !safeHref(sp.Href) {
				continue
			}
			b.WriteString(`<a href="` + html.EscapeString(sp.Href) + `">`)
			stack = append(stack, open{sp.E, "</a>"})
		case "mention":
			uid, name, ok := "", "", false
			if mention != nil {
				uid, name, ok = mention(sp.Addr)
			}
			if !ok {
				continue
			}
			if name == "" {
				name = string(runes[sp.S:sp.E])
			}
			b.WriteString(`<a href="https://matrix.to/#/` + html.EscapeString(uid) + `">` + html.EscapeString(name) + `</a>`)
			plain.WriteString(name)
			mentions = append(mentions, uid)
			next = sp.E
		}
	}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		writeText(next, top.end)
		next = top.end
		closeUntil(next)
	}
	writeText(next, len(runes))
	return plain.String(), b.String(), mentions
}

func safeHref(h string) bool {
	l := strings.ToLower(h)
	return strings.HasPrefix(l, "https://") || strings.HasPrefix(l, "http://") || strings.HasPrefix(l, "mailto:")
}

// FromMatrix turns Matrix message content into HCP text and spans. With
// org.matrix.custom.html it parses formatted, otherwise it uses body. Reply
// fallbacks (<mx-reply> and leading "> " quote lines) are removed when
// isReply is set.
func FromMatrix(body, formatName, formatted string, isReply bool, mention MentionIn) (string, []hcp.Span) {
	if formatName == "org.matrix.custom.html" && formatted != "" {
		return parseHTML(formatted, mention)
	}
	if isReply {
		body = StripReplyFallback(body)
	}
	return body, nil
}

// StripReplyFallback removes the legacy "> <@user> quote" lines that older
// Matrix clients put before a reply's text.
func StripReplyFallback(body string) string {
	if !strings.HasPrefix(body, "> ") {
		return body
	}
	lines := strings.Split(body, "\n")
	i := 0
	for i < len(lines) && strings.HasPrefix(lines[i], ">") {
		i++
	}
	if i < len(lines) && lines[i] == "" {
		i++
	}
	return strings.Join(lines[i:], "\n")
}

type parser struct {
	out     strings.Builder
	n       int // runes written
	spans   []hcp.Span
	stack   []frame
	skip    int // depth inside <mx-reply>
	mention MentionIn
}

type frame struct {
	tag   string
	t     string // span type, "" for none
	start int
	href  string
	addr  string
}

func (p *parser) text(s string) {
	if p.skip > 0 || s == "" {
		return
	}
	s = html.UnescapeString(s)
	p.out.WriteString(s)
	p.n += utf8.RuneCountInString(s)
}

func (p *parser) newline() {
	if p.skip > 0 || p.n == 0 {
		return
	}
	if !strings.HasSuffix(p.out.String(), "\n") {
		p.out.WriteString("\n")
		p.n++
	}
}

func parseHTML(src string, mention MentionIn) (string, []hcp.Span) {
	p := &parser{mention: mention}
	for len(src) > 0 {
		lt := strings.IndexByte(src, '<')
		if lt < 0 {
			p.text(src)
			break
		}
		p.text(src[:lt])
		src = src[lt:]
		gt := strings.IndexByte(src, '>')
		if gt < 0 {
			p.text(src)
			break
		}
		tag := src[1:gt]
		src = src[gt+1:]
		p.tag(tag)
	}
	text := strings.TrimRight(p.out.String(), "\n")
	limit := utf8.RuneCountInString(text)
	var spans []hcp.Span
	for _, s := range p.spans {
		if s.E > limit {
			s.E = limit
		}
		if s.E > s.S {
			spans = append(spans, s)
		}
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].S < spans[j].S })
	return text, spans
}

func (p *parser) tag(raw string) {
	closing := strings.HasPrefix(raw, "/")
	raw = strings.TrimPrefix(raw, "/")
	raw = strings.TrimSuffix(strings.TrimSpace(raw), "/")
	name, attrs, _ := strings.Cut(raw, " ")
	name = strings.ToLower(strings.TrimSpace(name))
	if name == "mx-reply" {
		if closing {
			if p.skip > 0 {
				p.skip--
			}
		} else {
			p.skip++
		}
		return
	}
	switch name {
	case "br":
		if p.skip == 0 {
			p.out.WriteString("\n")
			p.n++
		}
		return
	case "p", "div", "li", "blockquote", "h1", "h2", "h3", "h4", "h5", "h6", "pre", "ul", "ol", "tr":
		p.newline()
		return
	}
	var t string
	switch name {
	case "b", "strong":
		t = "bold"
	case "i", "em":
		t = "italic"
	case "code":
		t = "code"
	case "a":
		t = "link"
	default:
		return
	}
	if !closing {
		f := frame{tag: name, t: t, start: p.n}
		if t == "link" {
			f.href = attr(attrs, "href")
			if uid, ok := strings.CutPrefix(f.href, "https://matrix.to/#/"); ok && strings.HasPrefix(uid, "@") {
				if p.mention != nil {
					if addr, ok := p.mention(uid); ok {
						f.t, f.addr = "mention", addr
					}
				}
			} else if !safeHref(f.href) {
				f.t = ""
			}
		}
		p.stack = append(p.stack, f)
		return
	}
	for i := len(p.stack) - 1; i >= 0; i-- {
		if p.stack[i].tag != name {
			continue
		}
		f := p.stack[i]
		p.stack = append(p.stack[:i], p.stack[i+1:]...)
		if f.t == "" || p.skip > 0 || p.n <= f.start {
			return
		}
		sp := hcp.Span{T: f.t, S: f.start, E: p.n}
		switch f.t {
		case "link":
			sp.Href = f.href
		case "mention":
			sp.Addr = f.addr
		}
		p.spans = append(p.spans, sp)
		return
	}
}

// attr reads one attribute's value from a tag's attribute string.
func attr(attrs, key string) string {
	for len(attrs) > 0 {
		attrs = strings.TrimLeft(attrs, " \t\n")
		eq := strings.IndexByte(attrs, '=')
		if eq < 0 {
			return ""
		}
		k := strings.ToLower(strings.TrimSpace(attrs[:eq]))
		rest := strings.TrimLeft(attrs[eq+1:], " ")
		var v string
		if len(rest) > 0 && (rest[0] == '"' || rest[0] == '\'') {
			end := strings.IndexByte(rest[1:], rest[0])
			if end < 0 {
				return ""
			}
			v, attrs = rest[1:1+end], rest[2+end:]
		} else {
			end := strings.IndexAny(rest, " \t\n")
			if end < 0 {
				end = len(rest)
			}
			v, attrs = rest[:end], rest[end:]
		}
		if k == key {
			return html.UnescapeString(v)
		}
	}
	return ""
}
