package engine

import (
	"fmt"
	"slices"
	"strings"

	"qrt/internal/agent"
)

// strength orders the members from the lightest to the strongest.
var strength = []agent.Worker{agent.Helium, agent.Sonnet, agent.Neon, agent.Opus}

func (e *Engine) on(w agent.Worker) bool { return e.config().On(w) }

func (e *Engine) alone() bool { return len(e.config().Members()) == 1 }

// pick returns the first of the wanted members that is on the team and not
// excluded. Without one it returns an empty name.
func (e *Engine) pick(not agent.Worker, wanted ...agent.Worker) agent.Worker {
	for _, w := range wanted {
		if w != not && e.on(w) {
			return w
		}
	}
	return ""
}

// substitute returns who can stand in for a member, preferably from the other app.
func (e *Engine) substitute(w agent.Worker) agent.Worker {
	s := w.Substitute()
	var other, same []agent.Worker
	for _, x := range []agent.Worker{agent.Neon, agent.Sonnet, agent.Opus, agent.Helium} {
		if x.Kind() != w.Kind() {
			other = append(other, x)
		} else {
			same = append(same, x)
		}
	}
	return e.pick(w, append(append([]agent.Worker{s}, other...), same...)...)
}

// available returns a stand-in when the member is off the team, or when its
// app is near its limit and the other one is not.
func (e *Engine) available(w agent.Worker) agent.Worker {
	s := e.substitute(w)
	if s == "" {
		return w
	}
	if !e.on(w) {
		return s
	}
	if s.Kind() != w.Kind() && e.spent(w.Kind()) >= nearLimit && e.spent(s.Kind()) < nearLimit {
		return s
	}
	return w
}

// reviewer returns who checks the member's work: another model if there is one.
func (e *Engine) reviewer(w agent.Worker) agent.Worker {
	r := e.pick(w, w.Reviewer(), agent.Neon, agent.Sonnet, agent.Helium, agent.Opus)
	if r == "" {
		return w
	}
	if s := e.available(r); s != w {
		return s
	}
	return r
}

// stronger returns who takes over after failures, or the same member when
// nobody on the team is stronger.
func (e *Engine) stronger(w agent.Worker) agent.Worker {
	if s := w.Stronger(); e.on(s) {
		return s
	}
	for _, s := range strength[slices.Index(strength, w)+1:] {
		if e.on(s) {
			return s
		}
	}
	return w
}

// teamText introduces the team to whoever assigns the tasks.
func (e *Engine) teamText() string {
	var out []string
	for _, w := range e.config().Members() {
		out = append(out, string(w)+": "+w.Duty())
	}
	return "Team members for the agent field, use no others: " + strings.Join(out, "; ") + "."
}

// about tells a model in a conversation where it is and who is around.
func (e *Engine) about(me agent.Worker) string {
	cfg := e.config()
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s, a member of a team of AI models inside qrt, a terminal app that joins Claude Code and the Antigravity CLI. "+
		"You talk with the user in the shared conversation of the project in the current folder. The team now:\n", me.Label())
	for _, w := range agent.Workers {
		state := w.Duty()
		if w == cfg.Lead {
			state += "; leads /plan and /execute"
		}
		if !cfg.On(w) {
			state = "off the team, cannot be reached"
		}
		fmt.Fprintf(&b, "- %s (model %s): %s\n", w.Label(), cfg.Shown(w), state)
	}
	if !e.alone() {
		b.WriteString(`
You can talk to your colleagues. To send a message, end your answer with a line that starts with the colleague's name like this:
@helium: your message
You can write to several colleagues, each on its own line, always at the very end. The app delivers the messages and gives you the replies, then you continue. A colleague sees the project and the recent conversation. Write to them when the user asks for it or when they are clearly better suited, for example Helium for web search. Every message uses up the user's limit, so do not write without a reason, and never pretend you talked to someone.
`)
	}
	b.WriteString("\nOnly the user can type app commands, you can only recommend them. When the user asks how to change something in qrt, such as the team, models, lead or permissions, " +
		"answer from this list and do not search the project for it:\n" + e.Help +
		"\nThe plan, if there is one, is in .qrt/plan.md. Bigger work is better done with /plan and /execute.")
	return b.String()
}
