package ui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"qrt/internal/engine"
)

// dialog is an open question. d.reply is unused for dialogs of the screen itself,
// those call done instead.
type dialog struct {
	d       *engine.Dialog
	done    func(engine.Reply) tea.Cmd
	q       int
	cursor  int
	marks   []map[int]bool
	custom  []string
	typing  bool
	input   textinput.Model
	scroll  int
	confirm bool // esc was already pressed once
}

func newDialog(d *engine.Dialog, done func(engine.Reply) tea.Cmd) *dialog {
	in := newInput()
	in.Prompt = ""
	x := &dialog{d: d, done: done, input: in, custom: make([]string, len(d.Questions))}
	for range d.Questions {
		x.marks = append(x.marks, map[int]bool{})
	}
	x.enter()
	return x
}

func (x *dialog) question() engine.Question { return x.d.Questions[x.q] }

// rows is the number of choices including the custom answer.
func (x *dialog) rows() int {
	n := len(x.question().Options)
	if x.question().Custom {
		n++
	}
	return n
}

func (x *dialog) onCustom() bool {
	return x.question().Custom && x.cursor == len(x.question().Options)
}

func (x *dialog) enter() {
	x.cursor = 0
	for i := range x.question().Options {
		if x.marks[x.q][i] {
			x.cursor = i
			break
		}
	}
	if x.custom[x.q] != "" && len(x.marks[x.q]) == 0 {
		x.cursor = len(x.question().Options)
	}
	x.input.SetValue(x.custom[x.q])
	x.sync()
}

func (x *dialog) sync() {
	x.typing = x.onCustom()
	if x.typing {
		x.input.Focus()
	} else {
		x.input.Blur()
	}
}

func (x *dialog) reply(action string) engine.Reply {
	r := engine.Reply{Action: action}
	for i, q := range x.d.Questions {
		var a []string
		for j, o := range q.Options {
			if x.marks[i][j] {
				a = append(a, o.Label)
			}
		}
		if c := strings.TrimSpace(x.custom[i]); c != "" {
			a = append(a, c)
		}
		r.Answers = append(r.Answers, a)
	}
	return r
}

// key handles a key press. It returns the answer once the dialog is finished.
func (x *dialog) key(k tea.KeyPressMsg) (*engine.Reply, tea.Cmd) {
	s := k.String()
	if s != "esc" {
		x.confirm = false
	}
	finish := func(a string) (*engine.Reply, tea.Cmd) {
		x.custom[x.q] = x.input.Value()
		r := x.reply(a)
		return &r, nil
	}
	switch s {
	case "esc":
		if x.d.Planning && !x.confirm {
			x.confirm = true
			return nil, nil
		}
		return &engine.Reply{Action: "cancel"}, nil
	case "ctrl+p":
		if x.d.Planning {
			return finish("plan")
		}
	case "ctrl+e":
		if x.d.Planning {
			return finish("execute")
		}
	case "pgdown":
		x.scroll += 8
		return nil, nil
	case "pgup":
		x.scroll = max(0, x.scroll-8)
		return nil, nil
	case "up", "shift+tab":
		x.cursor = (x.cursor + x.rows() - 1) % x.rows()
		x.sync()
		return nil, nil
	case "down", "tab":
		x.cursor = (x.cursor + 1) % x.rows()
		x.sync()
		return nil, nil
	case "left", "right":
		if !x.typing || x.input.Value() == "" {
			n := x.q + 1
			if s == "left" {
				n = x.q - 1
			}
			if n >= 0 && n < len(x.d.Questions) {
				x.custom[x.q] = x.input.Value()
				x.q = n
				x.enter()
			}
			return nil, nil
		}
	case "space":
		if !x.typing && x.question().Multi {
			x.toggle(x.cursor)
			return nil, nil
		}
	case "enter":
		x.custom[x.q] = x.input.Value()
		m := x.marks[x.q]
		if x.typing {
			if c := strings.TrimSpace(x.custom[x.q]); c == "/execute" || c == "/plan" {
				x.custom[x.q] = ""
				r := x.reply(c[1:])
				return &r, nil
			}
			if !x.question().Multi && strings.TrimSpace(x.custom[x.q]) != "" {
				clear(m)
			}
		} else if x.question().Multi {
			if len(m) == 0 {
				m[x.cursor] = true
			}
		} else {
			clear(m)
			m[x.cursor] = true
			x.custom[x.q] = ""
			x.input.SetValue("")
		}
		if x.q < len(x.d.Questions)-1 {
			x.q++
			x.enter()
			return nil, nil
		}
		r := x.reply("")
		return &r, nil
	}
	if x.typing {
		var cmd tea.Cmd
		x.input, cmd = x.input.Update(k)
		return nil, cmd
	}
	if len(s) == 1 && s[0] >= '1' && s[0] <= '9' {
		if n := int(s[0] - '1'); n < x.rows() {
			x.cursor = n
			x.sync()
		}
	}
	return nil, nil
}

func (x *dialog) toggle(i int) {
	if x.marks[x.q][i] {
		delete(x.marks[x.q], i)
	} else {
		x.marks[x.q][i] = true
	}
}

func (x *dialog) title() string {
	t := x.d.Title
	if n := len(x.d.Questions); n > 1 {
		t += fmt.Sprintf(" · question %d of %d", x.q+1, n)
	}
	return t
}

func (x *dialog) help() string {
	if x.confirm {
		return "esc again throws the whole planning away, any other key continues"
	}
	h := "↑↓ choose · enter confirm"
	if x.question().Multi {
		h = "↑↓ choose · space mark · enter confirm"
	}
	if len(x.d.Questions) > 1 {
		h += " · ←→ questions"
	}
	if x.d.Planning {
		return h + " · ctrl+p enough, write the plan · ctrl+e and run it · esc cancel"
	}
	return h + " · esc cancel"
}

// view draws the dialog in at most maxH lines.
func (x *dialog) view(w, maxH int) []string {
	q := x.question()
	in := w - 2
	var opts []string
	selAt := 0
	add := func(i int, label, desc string) {
		mark := "  "
		if x.marks[x.q][i] {
			mark = "✓ "
		}
		l := mark + label
		if i == x.cursor {
			selAt = len(opts)
			t := picked.Render("› " + l)
			if desc != "" {
				t += dim.Render("  " + desc)
			}
			if width(t) <= in {
				opts = append(opts, t)
				return
			}
			// a long selected option is shown in full
			for _, s := range wrap(l, in-2) {
				opts = append(opts, picked.Render("› "+s))
			}
			if desc != "" {
				for _, s := range wrap(desc, in-4) {
					opts = append(opts, "    "+dim.Render(s))
				}
			}
			return
		}
		t := "  " + fg.Render(l)
		if desc != "" {
			t += dim.Render("  " + desc)
		}
		opts = append(opts, cut(t, in))
	}
	for i, o := range q.Options {
		add(i, o.Label, o.Desc)
	}
	if q.Custom {
		if x.onCustom() {
			selAt = len(opts)
			x.input.SetWidth(max(5, in-22))
			opts = append(opts, picked.Render("› your answer:")+" "+x.input.View())
		} else {
			t := "    your own answer"
			if c := x.custom[x.q]; c != "" {
				t += ": " + c
			}
			opts = append(opts, dim.Render(cut(t, in)))
		}
	}

	var head []string
	if q.Text != "" {
		for _, l := range wrap(q.Text, in) {
			head = append(head, bold.Render(l))
		}
	}
	var body []string
	if x.d.Body != "" {
		for _, l := range strings.Split(x.d.Body, "\n") {
			st := dim
			if strings.HasPrefix(l, "+") && !strings.HasPrefix(l, "+++") {
				st = blue
			} else if strings.HasPrefix(l, "-") && !strings.HasPrefix(l, "---") && !strings.HasPrefix(l, "- ") {
				st = bad
			}
			for _, s := range wrap(l, in) {
				body = append(body, st.Render(s))
			}
		}
	}

	avail := maxH - 2 // title and help
	if len(head) > avail/2 {
		head = head[:max(0, avail/2)]
	}
	optH := min(len(opts), max(1, avail-len(head)))
	if len(body) > 0 {
		// the body gets at least three lines, the options scroll then
		optH = min(optH, max(2, avail-len(head)-3))
	}
	from := 0
	if selAt >= optH {
		from = selAt - optH + 1
	}
	opts = opts[from:min(len(opts), from+optH)]

	bodyH := min(len(body), max(0, avail-len(head)-len(opts)))
	x.scroll = min(x.scroll, max(0, len(body)-bodyH))
	more := ""
	if len(body) > bodyH {
		more = fmt.Sprintf(" · pgup/pgdn text %d–%d of %d", x.scroll+1, x.scroll+bodyH, len(body))
	}
	out := []string{rule(warn.Render(x.title())+dim.Render(more), w)}
	for _, group := range [][]string{body[x.scroll : x.scroll+bodyH], head, opts} {
		for _, l := range group {
			out = append(out, fit(" "+l, w))
		}
	}
	return append(out, fit(" "+dim.Render(x.help()), w))
}
