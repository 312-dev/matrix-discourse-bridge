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
	"strings"
	"testing"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"
)

func testParser() *cookedParser {
	return &cookedParser{
		Resolve: func(s string) string {
			if strings.HasPrefix(s, "/") {
				return "https://forum.example" + s
			}
			return s
		},
		Mention: func(username string) (id.UserID, string, bool) {
			if username == "bob" {
				return "@discourse_bob:hs", "Bob", true
			}
			return "", "", false
		},
	}
}

func TestCookedText(t *testing.T) {
	const bob = `<a href="https://matrix.to/#/@discourse_bob:hs">Bob</a>`
	for name, tc := range map[string]struct{ in, out string }{
		"one paragraph": {`<p>Hello <strong>you</strong></p>`, `Hello <strong>you</strong>`},
		"paragraphs":    {"<p>One</p>\n<p>Two</p>", `<p>One</p><p>Two</p>`},
		"mention":       {`<p>Hi <a class="mention" href="/u/bob">@bob</a></p>`, `Hi ` + bob},
		"stranger":      {`<p><a class="mention" href="/u/eve">@eve</a></p>`, `<a href="https://forum.example/u/eve">@eve</a>`},
		"emoji":         {`<p>Yes <img src="/x.png" title=":heart:" class="emoji" alt=":heart:"></p>`, "Yes \u2764\ufe0f"},
		"own emoji":     {`<p><img title=":logo:" class="emoji"></p>`, `:logo:`},
		"quote": {`<aside class="quote no-group" data-username="bob" data-post="1" data-topic="9"><div class="title"><div class="quote-controls"></div>
<img class="avatar" src="/a.png"> bob:</div><blockquote>
<p>Old words</p>
</blockquote></aside><p>New words</p>`, `<blockquote><p>` + bob + `:</p><p>Old words</p></blockquote><p>New words</p>`},
		"code":       {"<pre data-code-wrap=\"go\"><code class=\"lang-go\">a &lt; b\n  c\n</code></pre>", "<pre><code class=\"language-go\">a &lt; b\n  c\n</code></pre>"},
		"spoiler":    {`<p><span class="spoiler">secret</span></p>`, `<span data-mx-spoiler>secret</span>`},
		"script":     {`<p>a<script>alert(1)</script></p>`, `a`},
		"bad link":   {`<p><a href="#x">jump</a></p>`, `jump`},
		"heading":    {`<h2><a name="a" class="anchor" href="#a"></a>Title</h2>`, `<h2>Title</h2>`},
		"list":       {"<ul>\n<li>a</li>\n<li>b</li>\n</ul>", `<ul><li>a</li><li>b</li></ul>`},
		"empty cell": {`<div class="md-table"><table><tbody><tr><td></td><td>x</td></tr></tbody></table></div>`, `<table><tbody><tr><td></td><td>x</td></tr></tbody></table>`},
		"hashtag":    {`<p><a class="hashtag-cooked" href="/c/plans/5"><span class="hashtag-icon-placeholder"></span><span>Plans</span></a></p>`, `<a href="https://forum.example/c/plans/5">#Plans</a>`},
		"injection":  {`<p>&lt;img src=x onerror=alert(1)&gt;</p>`, `&lt;img src=x onerror=alert(1)&gt;`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := testParser().Parse(tc.in).HTML; got != tc.out {
				t.Errorf("\n got %s\nwant %s", got, tc.out)
			}
		})
	}
}

func TestCookedFiles(t *testing.T) {
	got := testParser().Parse(`<p>Look</p>
<p><div class="lightbox-wrapper"><a class="lightbox" href="/uploads/full.jpg" title="cat"><img src="/uploads/small.jpg" alt="cat" width="690" height="400"><div class="meta"><span class="informations">1920×1080 120 KB</span></div></a></div></p>
<p><a class="attachment" href="/uploads/a.pdf">report.pdf</a> (12.3 KB)</p>
<div class="video-placeholder-container" data-video-src="/uploads/v.mp4"></div>
<div class="poll" data-poll-name="lunch"><ul><li>Soup</li></ul></div>`)
	if got.HTML != "Look" {
		t.Errorf("text is %q", got.HTML)
	}
	if len(got.Files) != 3 || got.Files[0].URL != "https://forum.example/uploads/full.jpg" || got.Files[0].fileName() != "cat" ||
		got.Files[1].fileName() != "report.pdf" || got.Files[2].Kind != "video" || got.Files[2].fileName() != "v.mp4" {
		t.Errorf("files are %+v", got.Files)
	}
	if len(got.Polls) != 1 || got.Polls[0] != "lunch" {
		t.Errorf("polls are %v", got.Polls)
	}
	quoted := testParser().Parse(`<aside class="quote" data-username="eve"><blockquote><p><img src="/a.jpg"> <a class="mention">@bob</a></p></blockquote></aside>`)
	if len(quoted.Files) != 0 || len(quoted.Mentions) != 0 || !strings.Contains(quoted.HTML, "[image]") {
		t.Errorf("a quote must not send its picture or ping again: %+v", quoted)
	}
}

func TestCookedOnebox(t *testing.T) {
	got := testParser().Parse(`<aside class="onebox allowlistedgeneric" data-onebox-src="https://example.com/story">
<header class="source"><img src="/f.ico" class="site-icon"><a href="https://example.com/story">Example</a></header>
<article class="onebox-body"><img src="/thumb.jpg" class="thumbnail"><h3><a href="https://example.com/story">A story</a></h3><p>About things</p></article>
<div class="onebox-metadata"></div></aside>`)
	want := linkCard{URL: "https://example.com/story", Title: "A story", Description: "About things", Site: "Example", ImageURL: "https://forum.example/thumb.jpg"}
	if len(got.Cards) != 1 || got.Cards[0] != want {
		t.Errorf("card is %+v", got.Cards)
	}
	if got.HTML != `<a href="https://example.com/story">A story</a>` || len(got.Files) != 0 {
		t.Errorf("text is %q, files %v", got.HTML, got.Files)
	}
}

func TestMarkdown(t *testing.T) {
	username := func(mxid id.UserID) string {
		if mxid == "@discourse_bob:hs" {
			return "bob"
		}
		return ""
	}
	for in, want := range map[string]string{
		`<strong>Hi</strong> <a href="https://matrix.to/#/@discourse_bob:hs">Bob</a>`: `**Hi** @bob`,
		`2 * 3 * 4 and snake_case_name`:                                               `2 \* 3 \* 4 and snake\_case\_name`,
		`<a href="https://x.example/a_b">text</a>`:                                    `[text](https://x.example/a_b)`,
		`<a href="https://x.example/a_b">https://x.example/a_b</a>`:                   `https://x.example/a_b`,
		`<span data-mx-spoiler>boo</span>`:                                            `[spoiler]boo[/spoiler]`,
		`<b>See</b> https://x.example/a_b or a_b`:                                     `**See** https://x.example/a_b or a\_b`,
		`<code>a_b*c</code>`:                                                          "`a_b*c`",
		"<pre><code class=\"language-go\">x := a_b\n</code></pre>":                    "```go\nx := a_b\n```",
		`<p># not a heading</p>`:                                                      `\# not a heading`,
		`<p>1. not a list</p>`:                                                        `1\. not a list`,
		`<em>a</em><br><del>b</del>`:                                                  "*a*\n~~b~~",
	} {
		content := &event.MessageEventContent{Body: "x", Format: event.FormatHTML, FormattedBody: in}
		if got := toMarkdown(t.Context(), content, username); got != want {
			t.Errorf("%s\n got %q\nwant %q", in, got, want)
		}
	}
	if got := toMarkdown(t.Context(), &event.MessageEventContent{Body: "*as typed* @bob"}, username); got != "*as typed* @bob" {
		t.Errorf("plain text changed to %q", got)
	}
}

// An app offers the plain text of a post for editing and sends back what its
// Markdown gives.
func TestEditKeepsPost(t *testing.T) {
	const post = "Hi there. **[why you started]**\n\n" +
		"* **[Ideas](https://x.example/ideas)**: suggest a feature.\n" +
		"* [Support](https://x.example/support?a=1&b=2): ask a question.\n\n" +
		"See https://x.example/a_b too."
	cooked := testParser().Parse(string(format.RenderMarkdown(post, true, false).FormattedBody))
	if got := cooked.Body(); got != post {
		t.Errorf("offered for editing\n got %q\nwant %q", got, post)
	}
	edited := format.RenderMarkdown(cooked.Body(), true, false)
	raw := toMarkdown(t.Context(), &edited, func(id.UserID) string { return "" })
	for _, want := range []string{"**[Ideas](https://x.example/ideas)**", "[Support](https://x.example/support?a=1&b=2)", "https://x.example/a_b"} {
		if !strings.Contains(raw, want) {
			t.Errorf("the edited post lost %s: %q", want, raw)
		}
	}
}

func TestIDs(t *testing.T) {
	for _, forum := range []string{"meta.discourse.org", "localhost:8090", "example.com/my_forum"} {
		if f, n, ok := parseUserID(makeUserID(forum, -1)); !ok || f != forum || n != -1 {
			t.Errorf("user on %s came back as %s %d", forum, f, n)
		}
		if k, f, n := parsePortalID(makePortalID(kindTopic, forum, "12")); k != kindTopic || f != forum || n != "12" {
			t.Errorf("topic on %s came back as %s %s %s", forum, k, f, n)
		}
	}
	if topic, number, ok := parsePostID(makePostID(9, 4)); !ok || topic != 9 || number != 4 {
		t.Error("post ID does not survive")
	}
	if _, ok := parseChatMessageID(makePostID(9, 4)); ok {
		t.Error("a post is not a chat message")
	}
}
