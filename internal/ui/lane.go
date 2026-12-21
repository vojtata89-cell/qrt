package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"

	"qrt/internal/agent"
	"qrt/internal/engine"
)

type itemKind int

const (
	itTask itemKind = iota
	itStep
	itEnd
)

// item is one entry of a column: a task, a step or the end of a task.
type item struct {
	kind    itemKind
	id      string
	title   string
	sub     string
	outcome string
	done    bool
	ok      bool
	began   time.Time
	took    time.Duration
	width   int // the width lines were made for
	lines   []string
}

// few wraps text to at most n lines.
func few(s string, w, n int) []string {
	ls := wrap(s, w)
	if len(ls) > n {
		ls = ls[:n]
		ls[n-1] = ansi.Truncate(ls[n-1], w-1, "") + "…"
	}
	return ls
}

func (it *item) render(w int) []string {
	if it.width == w && it.lines != nil {
		return it.lines
	}
	var out []string
	switch it.kind {
	case itTask:
		out = append(out, "")
		for i, l := range few(it.title, w-2, 2) {
			mark := "▸ "
			if i > 0 {
				mark = "  "
			}
			out = append(out, blue.Render(mark+l))
		}
	case itEnd:
		st := dim
		if !it.ok {
			st = bad
		}
		for _, l := range few(it.title, w, 2) {
			out = append(out, st.Render(l))
		}
	default:
		mark, text := blue.Render("●"), fg
		if it.done {
			mark, text = dim.Render("✓"), dim
			if !it.ok {
				mark = bad.Render("✗")
			}
		}
		for i, l := range few(it.title, w-2, 2) {
			if i > 0 {
				mark = " "
			}
			out = append(out, mark+" "+text.Render(l))
		}
		if it.sub != "" {
			for _, l := range few(it.sub, w-2, 2) {
				out = append(out, "  "+dim.Render(l))
			}
		}
		res := it.outcome
		if it.took >= 2*time.Second {
			if res != "" {
				res += " · "
			}
			res += clock(it.took)
		}
		if res != "" {
			st := green
			if !it.ok {
				st = bad
			} else if it.outcome == "" {
				st = dim
			}
			out = append(out, cut("  "+st.Render(res), w))
		}
	}
	it.width, it.lines = w, out
	return out
}

// lane is the column of one model.
type lane struct {
	engine.LaneMsg
	items  []*item
	tokens int
	wrote  int
	steps  int
	began  time.Time
	heard  time.Time // the last sign of life
	quiet  time.Time // since when there is nothing to see
	next   string    // the next task and why it waits
	scroll int       // how many lines the view is above the end
}

const maxItems = 400

func (l *lane) add(it *item) {
	l.items = append(l.items, it)
	if len(l.items) > maxItems {
		l.items = l.items[len(l.items)-maxItems:]
	}
}

func (l *lane) active() bool { return l.Status == engine.Working || l.Status == engine.Waiting }

func (l *lane) status(m engine.LaneMsg) {
	was := l.active()
	l.LaneMsg = m
	if l.active() && !was {
		l.tokens, l.wrote, l.steps, l.began, l.heard, l.quiet = 0, 0, 0, time.Now(), time.Now(), time.Now()
		t := m.Task
		if t == "" {
			t = "Chat"
		}
		l.add(&item{kind: itTask, title: t})
	}
	if !l.active() && was {
		for _, it := range l.items {
			if it.kind == itStep && !it.done {
				it.done, it.ok, it.lines = true, m.Status == engine.Done, nil
			}
		}
		n := ""
		if l.steps == 1 {
			n = "1 step · "
		} else if l.steps > 1 {
			n = fmt.Sprintf("%d steps · ", l.steps)
		}
		word := "Finished"
		if m.Status == engine.Failed {
			word = "Stopped"
		}
		l.add(&item{kind: itEnd, ok: m.Status == engine.Done, title: fmt.Sprintf("%s · %s%s", word, n, clock(time.Since(l.began)))})
	}
}

func (l *lane) event(ev agent.Event) {
	l.heard = time.Now()
	if ev.Type == agent.EvToolStart || ev.Type == agent.EvToolEnd {
		l.quiet = time.Now()
	}
	switch ev.Type {
	case agent.EvToolStart:
		l.steps++
		l.add(&item{kind: itStep, id: ev.ToolID, title: ev.Detail, sub: ev.Sub, began: time.Now()})
	case agent.EvToolEnd:
		for i := len(l.items) - 1; i >= 0; i-- {
			if it := l.items[i]; it.kind == itStep && it.id == ev.ToolID && !it.done {
				it.done, it.ok, it.outcome, it.took, it.lines = true, ev.OK, ev.Detail, time.Since(it.began), nil
				break
			}
		}
	case agent.EvTokens:
		l.tokens, l.wrote = ev.Tokens, ev.Wrote
	}
}

// doing is the line about what happens right now when no step is running.
func (l *lane) doing() string {
	if l.Status == engine.Waiting {
		return warn.Render("● Waiting for your answer")
	}
	if l.Status != engine.Working {
		return ""
	}
	for i := len(l.items) - 1; i >= 0 && l.items[i].kind == itStep; i-- {
		if !l.items[i].done {
			return ""
		}
	}
	if q := time.Since(l.heard); q > 10*time.Minute {
		return warn.Render(fmt.Sprintf("● Quiet for %d minutes", int(q.Minutes())))
	}
	s := blue.Render("● ") + fg.Render("Thinking")
	if q := time.Since(l.quiet); q >= 2*time.Second {
		s += dim.Render(" · " + clock(q))
	}
	return s
}

// view draws the column at exactly w × h.
func (l *lane) view(w, h int, focused bool, now time.Time) []string {
	name := workerStyle(l.Who).Render(strings.ToUpper(l.Who.Label()))
	if n := l.ID[strings.LastIndexByte(l.ID, '-')+1:]; n != "1" {
		name += fg.Render(" " + n)
	}
	if focused {
		name = blue.Render("› ") + name
	}
	st := dim.Render(string(l.Status))
	switch l.Status {
	case engine.Working:
		st = blue.Render(clock(now.Sub(l.began)))
	case engine.Waiting:
		st = warn.Render(string(l.Status))
	case engine.Failed:
		st = bad.Render(string(l.Status))
	}
	out := []string{rule(name+dim.Render(" · ")+st, w)}
	info := l.Model
	if l.Role != "" {
		info = l.Role + " · " + info
	}
	if l.tokens > 0 {
		info = fmt.Sprintf("read %s · wrote %s · %s", short(l.tokens-l.wrote), short(l.wrote), info)
	}
	out = append(out, fit(" "+dim.Render(info), w))

	body := h - len(out)
	if body <= 0 {
		return out[:max(0, h)]
	}
	// from the end, only as many lines as needed
	var rev []string
	if d := l.doing(); d != "" {
		rev = append(rev, d)
	} else if !l.active() && l.next != "" {
		ls := few(l.next, w-2, 4)
		for i := len(ls) - 1; i >= 0; i-- {
			rev = append(rev, blue.Render(ls[i]))
		}
	}
	for i := len(l.items) - 1; i >= 0 && len(rev) < body+l.scroll; i-- {
		ls := l.items[i].render(w - 2)
		for j := len(ls) - 1; j >= 0; j-- {
			rev = append(rev, ls[j])
		}
	}
	l.scroll = min(l.scroll, max(0, len(rev)-body))
	rev = rev[l.scroll:]
	rev = rev[:min(len(rev), body)]
	if len(rev) == 0 {
		out = append(out, "", "")
		for i, s := range few(l.Who.Duty(), w-2, 3) {
			if i < body {
				out = append(out, " "+dim.Render(s))
			}
		}
		out = out[:min(len(out), h)]
		for i := 2; i < len(out); i++ {
			out[i] = fit(out[i], w)
		}
	}
	for i := len(rev) - 1; i >= 0; i-- {
		out = append(out, fit(" "+rev[i], w))
	}
	for len(out) < h {
		out = append(out, strings.Repeat(" ", w))
	}
	if l.scroll > 0 {
		out[h-1] = fit(dim.Render(fmt.Sprintf(" ↓ %d more lines", l.scroll)), w)
	}
	return out
}
