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

package teams

import (
	"strings"

	"github.com/sartorproj/sartor/internal/integration"
	"github.com/sartorproj/sartor/internal/messages/compose"
)

type envelope struct {
	Type        string       `json:"type"`
	Attachments []attachment `json:"attachments"`
}

type attachment struct {
	ContentType string  `json:"contentType"`
	ContentURL  *string `json:"contentUrl"`
	Content     card    `json:"content"`
}

type card struct {
	Schema  string            `json:"$schema"`
	Type    string            `json:"type"`
	Version string            `json:"version"`
	Teams   map[string]string `json:"msteams"`
	Body    []item            `json:"body"`
	Actions []action          `json:"actions,omitempty"`
}

type item struct {
	Type    string `json:"type"`
	Style   string `json:"style,omitempty"`
	Spacing string `json:"spacing,omitempty"`
	Items   []item `json:"items,omitempty"`
	Inlines []run  `json:"inlines,omitempty"`
}

type run struct {
	Type   string `json:"type"`
	Text   string `json:"text"`
	Size   string `json:"size,omitempty"`
	Weight string `json:"weight,omitempty"`
}

type action struct {
	Type  string `json:"type"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

const (
	bolder = "Bolder"
	medium = "Medium"
)

// text is a line without markup. The simpler TextBlock and FactSet would read theirs as
// Markdown.
func text(spacing string, runs ...run) item {
	for i := range runs {
		runs[i].Type = "TextRun"
	}
	return item{Type: "RichTextBlock", Spacing: spacing, Inlines: runs}
}

func style(m integration.Message) string {
	switch {
	case m.State == integration.Resolved:
		return "good"
	case m.Severity == integration.Critical:
		return "attention"
	case m.Severity == integration.Warning, m.Severity == integration.UnknownSeverity:
		return "warning"
	}
	return "emphasis"
}

func render(m integration.Message, note string) any {
	body := []item{{
		Type: "Container", Style: style(m), Items: []item{text("", run{Text: compose.Heading(m), Size: medium, Weight: bolder})},
	}}
	if m.Text != "" {
		for i, line := range strings.Split(m.Text, "\n") {
			spacing := "None"
			if i == 0 {
				spacing = medium
			}
			// A line without anything could be refused.
			body = append(body, text(spacing, run{Text: line + " "}))
		}
	}
	for i, f := range m.Facts {
		spacing := "Small"
		if i == 0 {
			spacing = medium
		}
		body = append(body, text(spacing, run{Text: f.Label + ": ", Weight: bolder}, run{Text: f.Value + " "}))
	}
	for i, c := range m.Changes {
		if i == 0 {
			body = append(body, text(medium, run{Text: "Changed before:", Weight: bolder}))
		}
		body = append(body, text("Small", run{Text: compose.Change(c)}))
	}
	if note != "" {
		body = append(body, text(medium, run{Text: note}))
	}
	out := card{
		Schema: "http://adaptivecards.io/schemas/adaptive-card.json", Type: "AdaptiveCard", Version: "1.4",
		Teams: map[string]string{"width": "Full"}, Body: body,
	}
	for _, l := range m.Links {
		out.Actions = append(out.Actions, action{Type: "Action.OpenUrl", Title: l.Text, URL: l.URL})
	}
	return envelope{Type: "message", Attachments: []attachment{{ContentType: "application/vnd.microsoft.card.adaptive", Content: out}}}
}
