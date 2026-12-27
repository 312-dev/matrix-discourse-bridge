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
	"regexp"
	"strings"

	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/format"
	"maunium.net/go/mautrix/id"
)

var (
	// markdownSpecials are the characters that would turn text into Markdown
	// or BBCode the sender did not write.
	markdownSpecials = regexp.MustCompile("[\\\\`*_~\\[\\]<>|]")
	// lineSpecials only mean something at the start of a line.
	lineSpecials = regexp.MustCompile(`(?m)^(\s*\d*)([#+=.)-])(\s|$)`)
	bareAddress  = regexp.MustCompile(`https?://[^\s<>]+`)
)

// escapeMarkdown leaves addresses alone: a backslash in one ends the link that
// the forum makes of it.
func escapeMarkdown(text string) string {
	var sb strings.Builder
	last := 0
	for _, at := range bareAddress.FindAllStringIndex(text, -1) {
		sb.WriteString(markdownSpecials.ReplaceAllString(text[last:at[0]], `\$0`))
		sb.WriteString(text[at[0]:at[1]])
		last = at[1]
	}
	sb.WriteString(markdownSpecials.ReplaceAllString(text[last:], `\$0`))
	return sb.String()
}

// toMarkdown turns a Matrix message into what Discourse reads: Markdown with a
// little BBCode. username finds the forum name for a mentioned Matrix user.
//
// A message without formatting is passed on untouched, so that people who know
// Discourse can type its Markdown, polls and @mentions directly.
func toMarkdown(ctx context.Context, content *event.MessageEventContent, username func(id.UserID) string) string {
	if content.Format != event.FormatHTML || content.FormattedBody == "" {
		return strings.TrimSpace(content.Body)
	}
	surround := func(mark string) format.TextConverter {
		return func(text string, _ format.Context) string {
			trimmed := strings.TrimSpace(text)
			if trimmed == "" {
				return text
			}
			return strings.Replace(text, trimmed, mark+trimmed+mark, 1)
		}
	}
	parser := &format.HTMLParser{
		TabsToSpaces:           4,
		Newline:                "\n",
		HorizontalLine:         "\n---\n",
		BoldConverter:          surround("**"),
		ItalicConverter:        surround("*"),
		StrikethroughConverter: surround("~~"),
		UnderlineConverter:     func(text string, _ format.Context) string { return "[u]" + text + "[/u]" },
		MonospaceConverter:     func(text string, _ format.Context) string { return format.SafeMarkdownCode(text) },
		MonospaceBlockConverter: func(code, language string, _ format.Context) string {
			fence := "```"
			for strings.Contains(code, fence) {
				fence += "`"
			}
			return fence + language + "\n" + strings.TrimSuffix(code, "\n") + "\n" + fence
		},
		SpoilerConverter:   func(text, _ string, _ format.Context) string { return "[spoiler]" + text + "[/spoiler]" },
		MathConverter:      func(text string, _ format.Context) string { return "$" + text + "$" },
		MathBlockConverter: func(text string, _ format.Context) string { return "\n$$\n" + text + "\n$$\n" },
		LinkConverter: func(text, href string, _ format.Context) string {
			if text == href {
				return href
			}
			return "[" + text + "](" + href + ")"
		},
		TextConverter: func(text string, ctx format.Context) string {
			if ctx.TagStack.Has("pre") || ctx.TagStack.Has("code") {
				return text
			}
			return lineSpecials.ReplaceAllString(escapeMarkdown(text), `$1\$2$3`)
		},
		PillConverter: func(displayname, mxid, _ string, _ format.Context) string {
			if strings.HasPrefix(mxid, "@") {
				if name := username(id.UserID(mxid)); name != "" {
					return "@" + name
				}
			}
			return displayname
		},
	}
	return strings.TrimSpace(parser.Parse(content.FormattedBody, format.NewContext(ctx)))
}

// pollMarkup writes a poll the way Discourse's composer does.
func pollMarkup(poll *event.PollStart) string {
	var sb strings.Builder
	kind, extra := "regular", ""
	if poll.MaxSelections > 1 {
		kind = "multiple"
		extra = " min=1 max=" + itoa(int64(min(poll.MaxSelections, len(poll.Answers))))
	}
	results := "always"
	if strings.HasSuffix(poll.Kind, "undisclosed") {
		results = "on_close"
	}
	sb.WriteString("[poll type=" + kind + " results=" + results + extra + " chartType=bar]\n")
	if question := oneLine(poll.Question.Text); question != "" {
		sb.WriteString("# " + escapeMarkdown(question) + "\n")
	}
	for _, answer := range poll.Answers {
		sb.WriteString("* " + escapeMarkdown(oneLine(answer.Text)) + "\n")
	}
	sb.WriteString("[/poll]")
	return sb.String()
}

func oneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
