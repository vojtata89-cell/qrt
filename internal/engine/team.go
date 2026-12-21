package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
	order := []agent.Worker{w.Reviewer(), agent.Neon, agent.Sonnet, agent.Helium, agent.Opus}
	if w == agent.Sonnet { // a weaker model checks it only when nobody else is left
		order = []agent.Worker{agent.Neon, agent.Opus, agent.Helium}
	}
	r := e.pick(w, order...)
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
		"You do not run in a separate window, all of you work with the same user on the same project. "+
		"Temporary files, test scripts and screenshots belong in %s ($TMPDIR), which the app cleans, not in /tmp or in the project. "+
		"Publishing (push, release), and deleting or overwriting what the user did not just make with you, needs a clear yes from the user. When you asked and the answer is no or unclear, stop and ask again instead of guessing.", me.Label(), e.P.TempDir())
}

// where introduces a model that gets a step of planning or a task.
func (e *Engine) where(t turn) string {
	var b strings.Builder
	b.WriteString("\n\nWhere you are: " + e.place(t.who) + "\n")
	fmt.Fprintf(&b, "The project is %s in %s.", e.P.Name(), e.P.Dir)
	if t.dir != e.P.Dir {
		b.WriteString(" The current folder is a separate working copy of it.")
	}
	if t.id == "" { // a task does not look for its code elsewhere, it stops
		b.WriteString(e.emptyNote())
	}
	if t.with != "" {
		b.WriteString("\nWho you work with now: " + t.with)
	}
	if t.recall {
		e.mu.Lock()
		if d := e.digest(e.talk, t.who); d != "" {
			b.WriteString("\nWhat was said in the shared conversation so far:\n" + d)
		}
		e.mu.Unlock()
	}
	if t.small {
		return b.String()
	}
	b.WriteString("\n" + e.codeText(t.dir, t.prompt, t.files, t.id == ""))
	if n := e.notesText(t.dir, t.who, time.Time{}, t.files); n != "" {
		b.WriteString("\n" + n)
	}
	if t.edit {
		b.WriteString("\n" + noteHow + "\n" + imageHow + " " + e.nextImage())
	} else if t.explore {
		b.WriteString("\n" + noteFound)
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
	on := func(w agent.Worker) bool { return cfg.On(w) && w != me && w != cfg.Lead }
	if other := me.Reviewer(); (me == agent.Sonnet || me == agent.Helium) && me != cfg.Lead {
		if on(other) {
			s += "- " + other.Label() + " checks your work. When you finish it, let " + other.Label() +
				" check it before you hand it over: write to them what was asked and list at most 8 claims or changes that matter most or that you are least sure of, each with file and line. Do not ask for a check of everything and do not ask them to forward the result. Put the corrections in and say who checked it. Skip this for plain facts, such as the result of a test run, for proposals and pictures, for fixes of a few lines, and when " + other.Label() + " asked you for the work.\n"
		}
		if !cfg.On(other) || other == cfg.Lead {
			s += "- When you changed the project in the conversation and it is more than a small fix (about 3 files or 150 lines), ask " + cfg.Lead.Label() + " for a short check before you tell the user it is done. Write what was asked, what you changed and where, and above all what you did not try. Do not ask for a check of proposals, pictures and small fixes.\n"
		}
		if me == agent.Sonnet {
			s += "- Medium code is yours: a well-defined feature or fix in a few files, and finishing what others started.\n"
		} else if on(agent.Sonnet) {
			s += "- Searching, research and small edits are yours, hand medium code to Sonnet.\n"
		}
		if on(agent.Neon) {
			s += "- Bigger code is not for you, hand it to Neon.\n"
		}
	}
	if me == agent.Neon && me != cfg.Lead {
		s += "- You write the biggest code and check the important things: what others send you, and the changes the lead wants checked before they are committed or published. " + cfg.Lead.Label() + " approves what you write and may adjust it a little, so tell them briefly what you changed, where, and how you verified it. Do not wait for anyone else's check.\n"
	}
	if me != cfg.Lead {
		return s
	}
	// the lead hears only about those who are on the team
	var parts []string
	if on(agent.Neon) {
		if on(agent.Sonnet) {
			parts = append(parts, "the biggest code to Neon")
		} else {
			parts = append(parts, "medium and the biggest code to Neon")
		}
	}
	both := on(agent.Sonnet) && on(agent.Helium)
	switch {
	case both:
		parts = append(parts, "medium code and finishing touches to Sonnet", "searching, research and small edits to Helium")
	case on(agent.Sonnet):
		parts = append(parts, "searching, small and medium code to Sonnet")
	case on(agent.Helium):
		parts = append(parts, "searching, research and small edits to Helium")
	}
	if len(parts) > 0 {
		s += "- You plan and decide, and give the work away: " + strings.Join(parts, ", ") + ". Keep only the most complex parts, where the others would probably fail. A fix you see while checking is no exception when it takes more than one short edit: send it to whoever wrote the code.\n"
	}
	if on(agent.Neon) {
		s += "- Reading code and diffs costs the most, so do not do it yourself. When something needs checking, such as changes before a commit or before publishing, or work someone brings, send it to Neon with what to look at. Neon checks it and you decide from its verdict, the summary of changes (git diff --stat) and what the authors report. Open code yourself only at the few places Neon marks as doubtful.\n" +
			"- When Neon brings its own work, approve it or ask for a small change. Do not redo it and do not read all of it again.\n"
	}
	if on(agent.Sonnet) && on(agent.Neon) {
		s += "- Work of Sonnet comes checked by Neon, build on it.\n"
	}
	if both {
		s += "- Work of Helium comes checked by Sonnet, build on it.\n"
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
- Tell a colleague everything they need: what the user wants, the exact places (file and function) you know, what is done and what exactly you want back. Give big work in parts that make sense alone, one message for each, because a long conversation is expensive. They may change files in the project, only one of you works at a time.
- Answer simple questions and do small things alone, every message uses up the user's limit. Never claim that you talked to someone when you did not.
`)
	}
	b.WriteString("\n" + e.codeText(e.P.Dir, "", nil, true) + "\n" + e.commands() + "\n" + noteHow + "\n" + imageHow + "\n")
	b.WriteString("\nOnly the user can type app commands, you can only recommend them. When the user asks how to change something in qrt, such as the team, models, lead or permissions, " +
		"answer from this list and do not search the project for it:\n" + e.Help +
		"\nThe plan, if there is one, is in .qrt/plan.md. When a task of it gets finished here in the conversation and its check is done, end your answer with a line such as @plan: T1 done, so that /execute does not do it again. Do not edit the status in the file yourself. Work that needs several people for longer is better done with /plan and /execute.")
	return b.String()
}
