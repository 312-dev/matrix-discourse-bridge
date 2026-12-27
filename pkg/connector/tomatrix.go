// matrix-discourse-bridge - A Matrix-Discourse puppeting bridge.
// Copyright (C) 2026 Grayson Adams
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU Affero General Public License for more details.
//
// You should have received a copy of the GNU Affero General Public License
// along with this program.  If not, see <https://www.gnu.org/licenses/>.

package connector

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"

	"github.com/312-dev/matrix-discourse-bridge/pkg/discourse"
)

// attachment is a file inside a post, to be sent as a message of its own.
type attachment struct {
	URL    string
	Name   string
	Width  int
	Height int
	Kind   string // "image", "video", "audio" or "file"
}

// linkCard is a preview the forum made of a link (a "onebox").
type linkCard struct {
	URL         string
	Title       string
	Description string
	Site        string
	ImageURL    string
}

// cookedText is the result of converting a post's HTML.
type cookedText struct {
	HTML     string
	Files    []attachment
	Cards    []linkCard
	Polls    []string
	Mentions []id.UserID
}

// Body is the plain-text version. Apps offer it for editing, so links are
// written as Markdown: an edit would lose them otherwise.
func (t *cookedText) Body() string {
	parser := &format.HTMLParser{
		TabsToSpaces:   4,
		Newline:        "\n",
		HorizontalLine: "\n---\n",
		PillConverter:  format.DefaultPillConverter,
		LinkConverter: func(text, href string, _ format.Context) string {
			if text == href {
				return href
			}
			return "[" + text + "](" + href + ")"
		},
	}
	return strings.TrimSpace(parser.Parse(t.HTML, format.NewContext(context.Background())))
}

// cookedParser turns the HTML Discourse renders into the subset Matrix allows.
// Pictures and files are taken out of the text, and link previews become cards.
type cookedParser struct {
	// Resolve makes an address absolute.
	Resolve func(string) string
	// Mention finds the Matrix user for a forum username. ok is false for
	// people the bridge has not met.
	Mention func(username string) (mxid id.UserID, name string, ok bool)

	out     cookedText
	inQuote int
}

func (p *cookedParser) Parse(cooked string) *cookedText {
	nodes, err := html.ParseFragment(strings.NewReader(cooked), &html.Node{
		Type: html.ElementNode, Data: "body", DataAtom: atom.Body,
	})
	if err != nil {
		p.out.HTML = html.EscapeString(cooked)
		return &p.out
	}
	var sb strings.Builder
	paragraphs := 0
	for _, n := range nodes {
		if isBlank(n) {
			continue
		}
		part := p.node(n)
		if part == "" {
			continue
		}
		paragraphs++
		sb.WriteString(part)
	}
	p.out.HTML = strings.TrimSpace(sb.String())
	if paragraphs == 1 {
		p.out.HTML = format.UnwrapSingleParagraph(p.out.HTML)
	}
	return &p.out
}

func isBlank(n *html.Node) bool {
	return n.Type == html.TextNode && strings.TrimSpace(n.Data) == ""
}

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func hasClass(n *html.Node, class string) bool {
	for c := range strings.FieldsSeq(attr(n, "class")) {
		if c == class {
			return true
		}
	}
	return false
}

func find(n *html.Node, match func(*html.Node) bool) *html.Node {
	for c := range n.Descendants() {
		if c.Type == html.ElementNode && match(c) {
			return c
		}
	}
	return nil
}

func tagIs(tags ...atom.Atom) func(*html.Node) bool {
	return func(n *html.Node) bool {
		for _, t := range tags {
			if n.DataAtom == t {
				return true
			}
		}
		return false
	}
}

func textOf(n *html.Node) string {
	var sb strings.Builder
	for c := range n.Descendants() {
		if c.Type == html.TextNode {
			sb.WriteString(c.Data)
		}
	}
	return strings.Join(strings.Fields(sb.String()), " ")
}

func (p *cookedParser) children(n *html.Node) string {
	var sb strings.Builder
	block := isContainer(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if block && isBlank(c) {
			continue
		}
		sb.WriteString(p.node(c))
	}
	return sb.String()
}

// isContainer reports whether whitespace between an element's children means nothing.
func isContainer(n *html.Node) bool {
	switch n.DataAtom {
	case atom.Blockquote, atom.Ul, atom.Ol, atom.Table, atom.Thead, atom.Tbody, atom.Tr, atom.Details, atom.Div, atom.Aside:
		return true
	}
	return false
}

func wrap(tag, content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	return "<" + tag + ">" + content + "</" + tag + ">"
}

func link(href, content string) string {
	if strings.TrimSpace(content) == "" {
		return ""
	}
	if href == "" {
		return content
	}
	return `<a href="` + html.EscapeString(href) + `">` + content + "</a>"
}

func (p *cookedParser) node(n *html.Node) string {
	switch n.Type {
	case html.TextNode:
		return html.EscapeString(n.Data)
	case html.ElementNode:
	default:
		return ""
	}
	if hasClass(n, "spoiler") || hasClass(n, "spoiled") {
		content := strings.TrimSpace(p.children(n))
		if n.DataAtom == atom.Div {
			content = strings.ReplaceAll(strings.ReplaceAll(content, "<p>", ""), "</p>", "<br>")
			content = strings.TrimSuffix(content, "<br>")
		}
		if content == "" {
			return ""
		}
		return "<span data-mx-spoiler>" + content + "</span>"
	}
	switch n.DataAtom {
	case atom.Script, atom.Style, atom.Svg, atom.Template, atom.Button, atom.Input:
		return ""
	case atom.P, atom.Li, atom.Strong, atom.B, atom.Em, atom.I, atom.U, atom.S, atom.Del, atom.Sup, atom.Sub,
		atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Ul, atom.Blockquote, atom.Table, atom.Thead,
		atom.Tbody, atom.Tr, atom.Details, atom.Summary:
		return wrap(n.Data, p.children(n))
	case atom.Th, atom.Td:
		return "<" + n.Data + ">" + p.children(n) + "</" + n.Data + ">"
	case atom.Ol:
		if start, err := strconv.Atoi(attr(n, "start")); err == nil && start != 1 {
			return fmt.Sprintf(`<ol start="%d">%s</ol>`, start, p.children(n))
		}
		return wrap("ol", p.children(n))
	case atom.Ins:
		return wrap("u", p.children(n))
	case atom.Mark:
		return `<span data-mx-bg-color="#ffff80" data-mx-color="#000000">` + p.children(n) + "</span>"
	case atom.Br:
		return "<br>"
	case atom.Hr:
		return "<hr>"
	case atom.Kbd, atom.Samp:
		return wrap("code", p.children(n))
	case atom.Pre:
		return p.codeBlock(n)
	case atom.Code:
		return wrap("code", p.children(n))
	case atom.A:
		return p.anchor(n)
	case atom.Img:
		return p.image(n, "", "")
	case atom.Aside:
		return p.aside(n)
	case atom.Div:
		return p.div(n)
	case atom.Span:
		if hasClass(n, "math") {
			text := html.EscapeString(textOf(n))
			return `<span data-mx-maths="` + text + `"><code>` + text + "</code></span>"
		}
		return p.children(n)
	case atom.Video, atom.Audio:
		p.media(n)
		return ""
	case atom.Iframe:
		src := p.Resolve(attr(n, "src"))
		return wrap("p", link(src, html.EscapeString(src)))
	default:
		return p.children(n)
	}
}

func (p *cookedParser) codeBlock(n *html.Node) string {
	code := find(n, tagIs(atom.Code))
	if code == nil {
		code = n
	}
	var text strings.Builder
	for c := range code.Descendants() {
		if c.Type == html.TextNode {
			text.WriteString(c.Data)
		}
	}
	language := attr(n, "data-code-wrap")
	for class := range strings.FieldsSeq(attr(code, "class")) {
		if lang, ok := strings.CutPrefix(class, "lang-"); ok && language == "" {
			language = lang
		}
	}
	class := ""
	if language != "" && language != "auto" && language != "plaintext" {
		class = ` class="language-` + html.EscapeString(language) + `"`
	}
	return "<pre><code" + class + ">" + html.EscapeString(text.String()) + "</code></pre>"
}

func (p *cookedParser) anchor(n *html.Node) string {
	href := attr(n, "href")
	switch {
	case hasClass(n, "anchor"):
		// The hidden link beside a heading.
		return ""
	case hasClass(n, "mention"):
		username := strings.TrimPrefix(textOf(n), "@")
		if mxid, name, ok := p.Mention(username); ok {
			if p.inQuote == 0 {
				p.out.Mentions = append(p.out.Mentions, mxid)
			}
			return pill(mxid, name)
		}
		return link(p.Resolve(href), html.EscapeString("@"+username))
	case hasClass(n, "attachment"):
		if p.inQuote > 0 {
			return link(p.Resolve(href), html.EscapeString(textOf(n)))
		}
		p.addFile(attachment{URL: p.Resolve(href), Name: textOf(n), Kind: "file"})
		dropFileSize(n)
		return ""
	case hasClass(n, "lightbox"):
		if img := find(n, tagIs(atom.Img)); img != nil {
			return p.image(img, href, attr(n, "title"))
		}
	case hasClass(n, "hashtag-cooked"):
		return link(p.Resolve(href), html.EscapeString("#"+strings.TrimPrefix(textOf(n), "#")))
	}
	if strings.HasPrefix(href, "#") || href == "" {
		return p.children(n)
	}
	return link(p.Resolve(href), p.children(n))
}

func pill(mxid id.UserID, name string) string {
	return link(mxid.URI().MatrixToURL(), html.EscapeString(name))
}

// dropFileSize removes the " (12.3 KB)" that follows a file's name.
func dropFileSize(n *html.Node) {
	if next := n.NextSibling; next != nil && next.Type == html.TextNode {
		text := strings.TrimLeft(next.Data, " ")
		if end := strings.IndexByte(text, ')'); strings.HasPrefix(text, "(") && end > 0 && end < 20 {
			next.Data = text[end+1:]
		}
	}
}

func (p *cookedParser) addFile(f attachment) {
	if p.inQuote == 0 && f.URL != "" {
		p.out.Files = append(p.out.Files, f)
	}
}

func (p *cookedParser) image(n *html.Node, full, name string) string {
	if hasClass(n, "emoji") {
		code := attr(n, "title")
		if code == "" {
			code = attr(n, "alt")
		}
		if char, ok := discourse.EmojiChar(code); ok {
			return char
		}
		return html.EscapeString(code)
	}
	if hasClass(n, "avatar") || hasClass(n, "site-icon") {
		return ""
	}
	if full == "" {
		full = attr(n, "src")
	}
	if full == "" {
		return ""
	}
	if name == "" {
		name = attr(n, "alt")
	}
	if p.inQuote > 0 {
		return link(p.Resolve(full), "[image]")
	}
	width, _ := strconv.Atoi(attr(n, "width"))
	height, _ := strconv.Atoi(attr(n, "height"))
	p.addFile(attachment{URL: p.Resolve(full), Name: name, Width: width, Height: height, Kind: "image"})
	return ""
}

func (p *cookedParser) media(n *html.Node) {
	src := attr(n, "src")
	if source := find(n, tagIs(atom.Source)); src == "" && source != nil {
		src = attr(source, "src")
	}
	if src != "" {
		p.addFile(attachment{URL: p.Resolve(src), Kind: n.Data})
	}
}

func (p *cookedParser) div(n *html.Node) string {
	switch {
	case hasClass(n, "meta"), hasClass(n, "cooked-selection-barrier"):
		return ""
	case hasClass(n, "poll"):
		if name := attr(n, "data-poll-name"); name != "" && p.inQuote == 0 {
			p.out.Polls = append(p.out.Polls, name)
			return ""
		}
	case hasClass(n, "video-placeholder-container"):
		p.addFile(attachment{URL: p.Resolve(attr(n, "data-video-src")), Kind: "video"})
		return ""
	case hasClass(n, "math"):
		text := html.EscapeString(textOf(n))
		return `<div data-mx-maths="` + text + `"><code>` + text + "</code></div>"
	case attr(n, "data-video-id") != "":
		// A video site's embedded player.
		if a := find(n, tagIs(atom.A)); a != nil {
			title := attr(n, "data-video-title")
			target := p.Resolve(attr(a, "href"))
			if title == "" {
				title = target
			}
			p.addCard(linkCard{URL: target, Title: title, Site: attr(n, "data-provider-name")})
			return wrap("p", link(target, html.EscapeString(title)))
		}
	}
	content := p.children(n)
	if content == "" || strings.HasPrefix(content, "<") {
		return content
	}
	return wrap("p", content)
}

func (p *cookedParser) addCard(card linkCard) {
	if p.inQuote == 0 && card.URL != "" {
		p.out.Cards = append(p.out.Cards, card)
	}
}

func (p *cookedParser) aside(n *html.Node) string {
	if hasClass(n, "onebox") {
		return p.onebox(n)
	}
	quote := find(n, tagIs(atom.Blockquote))
	if !hasClass(n, "quote") || quote == nil {
		return p.children(n)
	}
	username := attr(n, "data-username")
	p.inQuote++
	content := p.children(quote)
	p.inQuote--
	head := ""
	if username != "" {
		if mxid, name, ok := p.Mention(username); ok {
			head = pill(mxid, name)
		} else if name := attr(n, "data-display-name"); name != "" {
			head = "<strong>" + html.EscapeString(name) + "</strong>"
		} else {
			head = "<strong>" + html.EscapeString(username) + "</strong>"
		}
		head = "<p>" + head + ":</p>"
	}
	return wrap("blockquote", head+content)
}

func (p *cookedParser) onebox(n *html.Node) string {
	card := linkCard{URL: attr(n, "data-onebox-src")}
	if source := find(n, tagIs(atom.Header)); source != nil {
		card.Site = textOf(source)
		if a := find(source, tagIs(atom.A)); a != nil && card.URL == "" {
			card.URL = attr(a, "href")
		}
	}
	body := find(n, func(c *html.Node) bool { return hasClass(c, "onebox-body") })
	if body == nil {
		body = n
	}
	if title := find(body, tagIs(atom.H3, atom.H4)); title != nil {
		card.Title = textOf(title)
		if a := find(title, tagIs(atom.A)); a != nil && card.URL == "" {
			card.URL = attr(a, "href")
		}
	}
	if text := find(body, tagIs(atom.P)); text != nil {
		card.Description = textOf(text)
	}
	if img := find(body, func(c *html.Node) bool {
		return c.DataAtom == atom.Img && !hasClass(c, "avatar") && !hasClass(c, "site-icon") && !hasClass(c, "emoji")
	}); img != nil {
		card.ImageURL = p.Resolve(attr(img, "src"))
	}
	if card.URL == "" {
		return p.children(body)
	}
	card.URL = p.Resolve(card.URL)
	if card.Title == "" {
		card.Title = card.URL
	}
	p.addCard(card)
	return wrap("p", link(card.URL, html.EscapeString(card.Title)))
}

// fileName is the name to give an attachment, from its label or its address.
func (a *attachment) fileName() string {
	if a.Name != "" {
		return a.Name
	}
	if u, err := url.Parse(a.URL); err == nil {
		return u.Path[strings.LastIndexByte(u.Path, '/')+1:]
	}
	return a.Kind
}
