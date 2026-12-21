package ui

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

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
	high     int
	lines    []string
	pics     []engine.Picture
	spots    []spot // where the pictures are in lines
}

// feed is the conversation shared by all models.
type feed struct {
	entries []*entry
	scroll  int
	total   int // height at the last drawing
	width   int
	mark    *entry // chosen for copying with the keyboard
	high    int    // the biggest height of a picture
	hits    []spot // pictures on the screen, lines counted from the first message line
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
func (f *feed) write(lane string, who agent.Worker, to, text string) {
	var cur *entry
	for i := len(f.entries) - 1; i >= 0; i-- {
		if f.entries[i].lane == lane {
			cur = f.entries[i]
			break
		}
	}
	if cur != nil && text == "\n" && strings.TrimSpace(cur.text) != "" {
		f.finish(cur)
		cur = nil
	}
	if cur == nil {
		cur = &entry{from: who.Label(), to: to, lane: lane}
		f.add(cur)
	}
	if text != "\n" || cur.text != "" {
		cur.text += text
		cur.lines = nil
	}
}

// close ends the message a column was writing.
func (f *feed) close(lane string) {
	for _, e := range slices.Clone(f.entries) {
		if e.lane == lane {
			f.finish(e)
		}
	}
}

// finish ends a message. Lines for colleagues become messages of their own,
// so it is clear who writes to whom.
func (f *feed) finish(e *entry) {
	e.lane, e.lines = "", nil
	e.text = engine.ImageRE.ReplaceAllString(engine.NoteRE.ReplaceAllString(engine.PlanRE.ReplaceAllString(e.text, ""), ""), "")
	at := engine.MailRE.FindAllStringSubmatchIndex(e.text, -1)
	if len(at) == 0 {
		return
	}
	var mail []*entry
	for i, m := range at {
		end := len(e.text)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		to := strings.ToLower(e.text[m[2]:m[3]])
		if w, ok := agent.ParseWorker(to); ok {
			to = w.Label()
		}
		if text := strings.TrimSpace(e.text[m[1]:end]); text != "" {
			mail = append(mail, &entry{at: e.at, from: e.from, to: to, text: text})
		}
	}
	e.text = e.text[:at[0][0]]
	f.entries = slices.Insert(f.entries, slices.Index(f.entries, e)+1, mail...)
}

// restore shows the stored conversation from last time.
func (f *feed) restore(talk []engine.Said) {
	for _, s := range talk[max(0, len(talk)-100):] {
		to := s.To
		if to == "You" {
			to = ""
		}
		f.entries = append(f.entries, &entry{at: s.At, from: s.From, to: to, text: agent.Clean(engine.ImageFileRE.ReplaceAllString(s.Text, "")), bad: s.Bad})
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

const (
	whoWidth = 17
	feedText = whoWidth + 9 // where the text of messages begins
)

var (
	listRE = regexp.MustCompile(`^ *([-*]|\d+\.) `)
	boldRE = regexp.MustCompile(`\*\*([^*\n]+)\*\*`)
	codeRE = regexp.MustCompile("`([^`\n]+)`")
)

// Marks of bold text and code that take no space while text is wrapped. They
// cannot occur in messages, those are cleaned of control characters.
const marks = "\x01\x02\x03\x04"

func markInline(s string) string {
	return codeRE.ReplaceAllString(boldRE.ReplaceAllString(s, "\x01$1\x02"), "\x03$1\x04")
}

// styleInline colours a wrapped line, the style may continue from the last one.
func styleInline(s string, cur *rune, base lipgloss.Style) string {
	var b strings.Builder
	put := func(t string) {
		st := base
		if *cur == 1 {
			st = bold
		} else if *cur == 3 {
			st = blue
		}
		if t != "" {
			b.WriteString(st.Render(t))
		}
	}
	for {
		i := strings.IndexAny(s, marks)
		if i < 0 {
			put(s)
			return b.String()
		}
		put(s[:i])
		if *cur = rune(s[i]); *cur == 2 || *cur == 4 {
			*cur = 0
		}
		s = s[i+1:]
	}
}

func (e *entry) render(w, high int) []string {
	if e.lines != nil && e.width == w && (e.high == high || len(e.pics) == 0) {
		return e.lines
	}
	text := strings.TrimSpace(fileLink.ReplaceAllString(e.text, "$1"))
	e.width, e.high, e.lines, e.spots = w, high, []string{}, nil
	if len(e.pics) > 0 && graphics {
		text = "pictures · click one to enlarge it, /images opens all of them"
	}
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
	code := false
	for _, para := range strings.Split(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(para), "```") {
			code = !code
			continue
		}
		hang, base, cur := "", st, rune(0)
		switch trimmed := strings.TrimLeft(para, "#"); {
		case code:
			hang, base = "  ", blue
			para = hang + para
		case trimmed != para && strings.HasPrefix(trimmed, " "):
			para, base = strings.TrimSpace(strings.ReplaceAll(trimmed, "**", "")), bold
		default:
			hang = strings.Repeat(" ", min(len(listRE.FindString(para)), 8))
			para = markInline(para)
		}
		for i, l := range wrap(para, w-width(head)-1-len(hang)) {
			if i > 0 {
				l = hang + l
			}
			e.lines = append(e.lines, fit(head+styleInline(l, &cur, base), w))
			head = pad
		}
	}
	e.drawPictures(w, len(pad), high)
	return e.lines
}

func (f *feed) view(w, h int) []string {
	var all []string
	body := h - 1
	from, to := -1, 0 // lines of the marked message
	f.hits = f.hits[:0]
	for _, e := range f.entries {
		ls := e.render(w, f.high)
		for _, s := range e.spots {
			s.y += len(all)
			f.hits = append(f.hits, s)
		}
		if e == f.mark {
			from, to = len(all), len(all)+len(ls)
			for _, l := range ls {
				if isPicture(l) {
					all = append(all, l)
					continue
				}
				all = append(all, picked.Render(ansi.Strip(l)))
			}
			continue
		}
		all = append(all, ls...)
	}
	// new messages do not move the text someone is reading
	if f.scroll > 0 && f.width == w {
		f.scroll += max(0, len(all)-f.total)
	}
	if from >= 0 { // the beginning of the marked message must be visible
		f.scroll = max(0, len(all)-max(to, min(from+body, len(all))))
		if to-from > body {
			f.scroll = len(all) - from - body
		}
	}
	f.total, f.width = len(all), w
	f.scroll = min(max(f.scroll, 0), max(0, len(all)-body))
	title := fg.Render("UPDATES")
	if f.scroll > 0 {
		title += warn.Render(fmt.Sprintf(" · ↓ %d newer lines", f.scroll))
	}
	end := len(all) - f.scroll
	for i := range f.hits {
		f.hits[i].y -= max(0, end-body)
	}
	out := append([]string{rule(title, w)}, all[max(0, end-body):end]...)
	for len(out) < h {
		out = append(out, strings.Repeat(" ", w))
	}
	return out
}
