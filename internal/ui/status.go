package ui

import (
	"fmt"
	"strings"

	"qrt/internal/agent"
)

func short(n int) string {
	switch {
	case n == 0:
		return "–"
	case n < 1000:
		return fmt.Sprint(n)
	case n < 1000000:
		return fmt.Sprintf("%dk", (n+500)/1000)
	}
	return fmt.Sprintf("%.1fM", float64(n)/1e6)
}

// statusView is the overview of the plan and the spending, at exactly a.w × h.
func (a *App) statusView(h int) []string {
	o := a.e.Overview()
	var ls []string
	add := func(s string) { ls = append(ls, s) }
	title := "PLAN"
	if o.Title == "" {
		add("")
		add(dim.Render("There is no plan yet, start one with /plan and your idea."))
	} else {
		title += fmt.Sprintf(" · %s · %d of %d done", o.Title, o.Done, len(o.Tasks))
		add("")
		name := max(16, a.w-52)
		for _, t := range o.Tasks {
			mark, st, note := dim.Render("○"), dim, t.Status
			switch t.Status {
			case "done":
				mark, st = green.Render("✓"), green
			case "working", "in review":
				mark, st = blue.Render("●"), blue
			case "failed":
				mark, st = bad.Render("✗"), bad
			default:
				if len(t.WaitsFor) > 0 {
					note = "after " + strings.Join(t.WaitsFor, ", ")
				} else {
					note = "ready to start"
				}
			}
			add(mark + " " + fit(fg.Render(t.ID+" "+t.Title), name) + " " + fit(workerStyle(t.Who).Render(t.Who.Label()), 8) +
				fit(dim.Render(fmt.Sprintf("%7s", short(t.Tokens))), 9) + "  " + st.Render(note))
		}
	}
	if now := a.e.Now(); len(now) > 0 {
		add("")
		for _, s := range now {
			for i, l := range strings.Split(s, "\n") {
				if i > 0 {
					l = "  " + dim.Render(agent.Clean(l))
				} else {
					l = blue.Render("● ") + fg.Render(agent.Clean(l))
				}
				add(l)
			}
		}
	}
	add("")
	add(dim.Render(fit("tokens", 10) + fmt.Sprintf("%10s%10s%10s   %s", "this plan", "today", "7 days", "taken from")))
	for _, w := range agent.Workers {
		add(fit(workerStyle(w).Render(w.Label()), 10) + fg.Render(fmt.Sprintf("%10s%10s%10s", short(o.Plan[w]), short(o.Today[w]), short(o.Week[w]))) + dim.Render("   "+w.Kind().Label()+" limit"))
	}
	add("")
	add(dim.Render("Today and 7 days count all projects. The limits are at the top right."))

	body := h - 1
	a.statusAt = min(max(a.statusAt, 0), max(0, len(ls)-body))
	out := []string{rule(fg.Render(title), a.w)}
	for _, l := range ls[a.statusAt:min(len(ls), a.statusAt+body)] {
		out = append(out, fit(" "+l, a.w))
	}
	for len(out) < h {
		out = append(out, strings.Repeat(" ", a.w))
	}
	return out
}
