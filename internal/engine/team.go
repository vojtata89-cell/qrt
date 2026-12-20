package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"qrt/internal/agent"
	"qrt/internal/project"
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

const mailHow = `To write to a colleague, end your answer with a line that starts with their name:
@helium: your message
You can write to several, each on its own line, or to everyone with @all:. Put these lines at the very end. The app delivers them, you get the replies and continue. It really works: whoever is on the team gets the message and answers.`

// place says where the model is and what the user sees.
func (e *Engine) place(me agent.Worker) string {
	return fmt.Sprintf("You are %s, a member of a team of AI models inside qrt, a terminal app that joins Claude Code (Opus, Sonnet) and the Antigravity CLI (Neon, Helium). "+
		"The user sees one screen: at the top a column for each model with its steps, below them shared updates where everything you write appears under your name, next to the messages of the user and the other models. "+
		"You do not run in a separate window, all of you work with the same user on the same project.", me.Label())
}

// where introduces a model that gets a step of planning or a task.
func (e *Engine) where(t turn) string {
	var b strings.Builder
	b.WriteString("\n\nWhere you are: " + e.place(t.who) + "\n")
	fmt.Fprintf(&b, "The project is %s in %s.", e.P.Name(), e.P.Dir)
	if t.dir != e.P.Dir {
		b.WriteString(" The current folder is a separate working copy of it.")
	}
	b.WriteString(e.emptyNote())
	if t.with != "" {
		b.WriteString("\nWho you work with now: " + t.with)
	}
	if t.recall {
		e.mu.Lock()
		if d := e.digest(e.talk); d != "" {
			b.WriteString("\nWhat was said in the shared conversation so far:\n" + d)
		}
		e.mu.Unlock()
	}
	return b.String()
}

// emptyNote warns that the code may be elsewhere, so that nobody concludes
// there is nothing to work on.
func (e *Engine) emptyNote() string {
	ents, _ := os.ReadDir(e.P.Dir)
	for _, x := range ents {
		if x.Name() != ".git" && x.Name() != ".qrt" {
			return ""
		}
	}
	s := " This project is still empty."
	parent := filepath.Dir(e.P.Dir)
	if home, _ := os.UserHomeDir(); parent == home {
		return s
	}
	var others []string
	ents, _ = os.ReadDir(parent)
	for _, x := range ents {
		if x.IsDir() && x.Name() != e.P.Name() && !strings.HasPrefix(x.Name(), ".") && len(others) < 30 {
			others = append(others, x.Name())
		}
	}
	if len(others) > 0 {
		s += " Other projects of the user in " + parent + ": " + strings.Join(others, ", ") +
			". When the user talks about one of them, its code is there: read it there and recommend /open with its name, because /plan and /execute work only in the open project."
	}
	return s
}

// narrowCheck keeps a check from turning into reading the whole project.
const narrowCheck = "open only the places you are pointed to, a few dozen lines around them, and search with grep instead of reading whole files. Do not go through the rest of the project, do not read the conversation file, and do not look for more work. About ten steps are enough. When something cannot be verified that way, say it is unverified. Send the verdict only back to whoever asked for the check, do not forward it to others."

// checking says who checks whose work and how much.
func checking(cfg project.Config, me agent.Worker) string {
	s := "- A check verifies only what the work is about: " + narrowCheck + " It answers with a short verdict: what is wrong and how it should be, the rest is fine in one sentence.\n"
	pair := map[agent.Worker]agent.Worker{agent.Sonnet: agent.Helium, agent.Helium: agent.Sonnet}
	switch other, ok := pair[me]; {
	case ok && cfg.On(other) && me != cfg.Lead:
		s += "- You and " + other.Label() + " are about as good and work together on searching and smaller code. When you finish such work, let " + other.Label() +
			" check it before you hand it over: write to them what was asked and list at most 8 claims or changes that matter most or that you are least sure of, each with file and line. Do not ask for a check of everything and do not ask them to forward the result. Put the corrections in and say who checked it. Skip this for plain facts, such as the result of a test run, and when " + other.Label() + " asked you for the work.\n"
		if cfg.On(agent.Neon) {
			s += "- Bigger code is not for you two, hand it to Neon.\n"
		}
	case me == agent.Neon && me != cfg.Lead:
		s += "- You write the biggest code and check the important things others send you. " + cfg.Lead.Label() + " approves what you write and may adjust it a little, so tell them briefly what you changed, where, and how you verified it. Do not wait for anyone else's check.\n"
	}
	if me == cfg.Lead {
		s += "- You plan and decide, and give the work away: the biggest code to Neon, searching and smaller code to Sonnet and Helium, who check each other. Do not write it yourself unless the others would fail.\n" +
			"- When Neon brings work, approve it or adjust it a little: look at the changes and the riskiest places, not at the whole project again. Send back only what really needs fixing.\n" +
			"- Work of Sonnet and Helium comes checked by the other one, build on it. Look yourself only at what they mark as doubtful and briefly at what is about to be published.\n"
	}
	return s
}

// about tells a model in a conversation where it is and who is around.
func (e *Engine) about(me agent.Worker) string {
	cfg := e.config()
	var b strings.Builder
	b.WriteString(e.place(me) + "\n\n")
	fmt.Fprintf(&b, "The open project is %s, the current folder %s.%s\n\nThe team now:\n", e.P.Name(), e.P.Dir, e.emptyNote())
	for _, w := range agent.Workers {
		state := w.Duty()
		if w == cfg.Lead {
			state += "; leads the team, /plan and /execute"
		}
		if w == me {
			state += " (this is you)"
		}
		if !cfg.On(w) {
			state = "off the team, cannot be reached"
		}
		fmt.Fprintf(&b, "- %s (model %s): %s\n", w.Label(), cfg.Shown(w), state)
	}
	b.WriteString("\nEvery message says who it is from: the user, or a colleague by name. The shared conversation, which you get with it, also has what was said without you, in planning and in work on tasks.\n")
	if !e.alone() {
		lead := cfg.Lead.Label()
		b.WriteString("\n" + mailHow + "\n\nHow the team works:\n")
		if me == cfg.Lead {
			b.WriteString("- You lead. For bigger or unclear work decide the approach and who does which part, then give the parts to colleagues by message and check what they return. Do yourself only what the others would probably not manage.\n")
		} else {
			fmt.Fprintf(&b, "- %s leads. Before bigger or unclear work, ask %s for the approach first instead of starting alone. When tests fail and your first fix does not help, go to %s as well.\n", lead, lead, lead)
		}
		b.WriteString(checking(cfg, me))
		b.WriteString(`- When the user wants you to consult others or work together, really write to them, in this answer. Do not only promise it and do not decide for them.
- Tell a colleague everything they need: what the user wants, where the code is, what is done and what exactly you want back. They may change files in the project, only one of you works at a time.
- Answer simple questions and do small things alone, every message uses up the user's limit. Never claim that you talked to someone when you did not.
`)
	}
	b.WriteString("\nOnly the user can type app commands, you can only recommend them. When the user asks how to change something in qrt, such as the team, models, lead or permissions, " +
		"answer from this list and do not search the project for it:\n" + e.Help +
		"\nThe plan, if there is one, is in .qrt/plan.md. Work that needs several people for longer is better done with /plan and /execute.")
	return b.String()
}
