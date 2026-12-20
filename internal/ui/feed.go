package ui

import (
	"fmt"
	"regexp"
	"strings"
	"time"

	"charm.land/lipgloss/v2"

	"qrt/internal/agent"
	"qrt/internal/engine"
)

// entry is one message in the lower part of the screen: an update or answer
// from a model, or a note about the work passing between them.
type entry struct {
	at       time.Time
	from, to string
	text     string
	lane     string // which column is still writing it
	bad      bool
	width    int
	lines    []string
}

// feed is the conversation shared by all models.
type feed struct {
	entries []*entry
	scroll  int
	total   int // height at the last drawing
	width   int
}

const maxEntries = 400

func (f *feed) add(e *entry) {
	e.at = time.Now()
	f.entries = append(f.entries, e)
	if len(f.entries) > maxEntries {
		f.entries = f.entries[len(f.entries)-maxEntries:]
	}
}

func (f *feed) log(m engine.LogMsg) {
	f.add(&entry{from: m.From, to: m.To, text: agent.Clean(m.Text), bad: m.Bad})
}

// write appends streamed text. "\n" alone starts a new message.
func (f *feed) write(lane string, who agent.Worker, text string) {
	var cur *entry
	for i := len(f.entries) - 1; i >= 0; i-- {
		if f.entries[i].lane == lane {
			cur = f.entries[i]
			break
		}
	}
	if cur != nil && text == "\n" && strings.TrimSpace(cur.text) != "" {
		cur.lane, cur = "", nil
	}
	if cur == nil {
		cur = &entry{from: who.Label(), lane: lane}
		f.add(cur)
	}
	if text != "\n" || cur.text != "" {
		cur.text += text
		cur.lines = nil
	}
}

// close ends the message a column was writing.
func (f *feed) close(lane string) {
	for _, e := range f.entries {
		if e.lane == lane {
			e.lane = ""
		}
	}
}

// Gemini writes files as long links, the name is enough
var fileLink = regexp.MustCompile(`\[([^\]\n]+)\]\(file://[^)\n]*\)`)

func nameStyle(s string) lipgloss.Style {
	if w, ok := agent.ParseWorker(s); ok && strings.EqualFold(w.Label(), s) {
		return workerStyle(w)
	}
	if s == "You" {
		return bold
	}
	return dim
}

const whoWidth = 17

func (e *entry) render(w int) []string {
	if e.lines != nil && e.width == w {
		return e.lines
	}
	text := strings.TrimSpace(strings.ReplaceAll(fileLink.ReplaceAllString(e.text, "$1"), "**", ""))
	e.width, e.lines = w, []string{}
	if text == "" {
		return e.lines
	}
	who := nameStyle(e.from).Render(e.from)
	if e.to != "" {
		who += dim.Render(" → ") + nameStyle(e.to).Render(e.to)
	}
	st := fg
	if e.bad {
		st = bad
	} else if e.from == "qrt" {
		st = dim
	}
	head := " " + dim.Render(e.at.Format("15:04")) + "  " + fit(who, whoWidth) + " "
	pad := strings.Repeat(" ", width(head))
	for _, para := range strings.Split(text, "\n") {
		hang := ""
		if strings.HasPrefix(para, "- ") {
			hang = "  "
		}
		for i, l := range wrap(para, w-width(head)-1-len(hang)) {
			if i > 0 {
				l = hang + l
			}
			e.lines = append(e.lines, fit(head+st.Render(l), w))
			head = pad
		}
	}
	return e.lines
}

func (f *feed) view(w, h int) []string {
	var all []string
	for _, e := range f.entries {
		all = append(all, e.render(w)...)
	}
	body := h - 1
	// new messages do not move the text someone is reading
	if f.scroll > 0 && f.width == w {
		f.scroll += max(0, len(all)-f.total)
	}
	f.total, f.width = len(all), w
	f.scroll = min(max(f.scroll, 0), max(0, len(all)-body))
	title := fg.Render("UPDATES")
	if f.scroll > 0 {
		title += warn.Render(fmt.Sprintf(" · ↓ %d newer lines", f.scroll))
	}
	end := len(all) - f.scroll
	out := append([]string{rule(title, w)}, all[max(0, end-body):end]...)
	for len(out) < h {
		out = append(out, strings.Repeat(" ", w))
	}
	return out
}
