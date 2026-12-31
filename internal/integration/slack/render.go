/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package slack

import (
	"strings"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages/compose"
)

// request is that of chat.postMessage and chat.update.
type request struct {
	Channel string `json:"channel"`
	TS      string `json:"ts,omitempty"`
	Thread  string `json:"thread_ts,omitempty"`
	// Text is for notifications and screen readers.
	Text        string  `json:"text"`
	Blocks      []block `json:"blocks"`
	Parse       string  `json:"parse"`
	Markdown    *bool   `json:"mrkdwn,omitempty"`
	UnfurlLinks *bool   `json:"unfurl_links,omitempty"`
	UnfurlMedia *bool   `json:"unfurl_media,omitempty"`
}

type block struct {
	Type     string    `json:"type"`
	Text     *text     `json:"text,omitempty"`
	Fields   []text    `json:"fields,omitempty"`
	Elements []element `json:"elements,omitempty"`
}

type text struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	Emoji bool   `json:"emoji"`
}

type element struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	URL      string    `json:"url,omitempty"`
	Elements []element `json:"elements,omitempty"`
}

const sectionType = "section"

var escaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// plain is a text without markup. There is no way to escape that of the other type, such
// as * and _.
func plain(s string) text { return text{Type: "plain_text", Text: escaper.Replace(s)} }

func section(lines ...string) block {
	t := plain(strings.Join(lines, "\n"))
	return block{Type: sectionType, Text: &t}
}

func render(to request, m integration.Message) ([]byte, error) {
	to.Parse = "none"
	if to.TS == "" {
		off := false
		to.Markdown, to.UnfurlLinks, to.UnfurlMedia = &off, &off, &off
	}
	return compose.Fit(m, maxBytes, func(m integration.Message, note string) any {
		out := to
		out.Text = escaper.Replace(split(compose.Plain(m, note), maxFallback)[0])
		heading := plain(compose.Heading(m))
		// A header has room for 150 characters, and an escaped one can have more.
		if len([]rune(heading.Text)) <= 150 {
			out.Blocks = []block{{Type: "header", Text: &heading}}
		} else {
			out.Blocks = []block{{Type: sectionType, Text: &heading}}
		}
		if m.Text != "" {
			// A section has room for 3000 characters.
			for _, part := range split(m.Text, 3000) {
				out.Blocks = append(out.Blocks, section(part))
			}
		}
		if len(m.Facts) > 0 {
			facts := block{Type: sectionType}
			for _, f := range m.Facts {
				facts.Fields = append(facts.Fields, plain(f.Label+"\n"+f.Value))
			}
			out.Blocks = append(out.Blocks, facts)
		}
		for i, c := range m.Changes {
			if i == 0 {
				out.Blocks = append(out.Blocks, section("Changed before:"))
			}
			out.Blocks = append(out.Blocks, section(compose.Change(c)))
		}
		if note != "" {
			out.Blocks = append(out.Blocks, section(note))
		}
		if len(m.Links) > 0 {
			links := element{Type: "rich_text_section"}
			for i, l := range m.Links {
				if i > 0 {
					links.Elements = append(links.Elements, element{Type: "text", Text: "  "})
				}
				links.Elements = append(links.Elements, element{Type: "link", Text: l.Text, URL: l.URL})
			}
			out.Blocks = append(out.Blocks, block{Type: "rich_text", Elements: []element{links}})
		}
		return out
	})
}

// split returns parts of s that have at most limit characters once they are escaped.
func split(s string, limit int) (parts []string) {
	start, length := 0, 0
	for i, r := range s {
		n := len([]rune(escaper.Replace(string(r))))
		if length+n > limit {
			parts = append(parts, s[start:i])
			start, length = i, 0
		}
		length += n
	}
	return append(parts, s[start:])
}
