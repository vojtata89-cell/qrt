package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"qrt/internal/agent"
	"qrt/internal/project"
)

const (
	minRounds = 2
	maxRounds = 8
)

type planQuestion struct {
	Text    string `json:"text"`
	Options []struct {
		Label string `json:"label"`
		Desc  string `json:"desc"`
	} `json:"options"`
	Multi bool `json:"multi"`
}

type leadReply struct {
	Understanding string         `json:"understanding"`
	Conflicts     []string       `json:"conflicts"`
	Questions     []planQuestion `json:"questions"`
	Research      string         `json:"research"` // what Neon should look into deeply
	Clear         bool           `json:"clear"`
}

type helperReply struct {
	Understanding string   `json:"understanding"`
	Findings      []string `json:"findings"`
	Questions     []string `json:"questions"`
}

func (r helperReply) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Their understanding: %s\n", r.Understanding)
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "Finding: %s\n", f)
	}
	for _, q := range r.Questions {
		fmt.Fprintf(&b, "Suggests asking: %s\n", q)
	}
	return b.String()
}

// critique is a second look at the plan.
type critique struct {
	OK     *bool    `json:"ok"`
	Issues []string `json:"issues"`
}

// planReply is the plan as the agent returns it.
type planReply struct{ project.Plan }

func validLead(r leadReply) error {
	if r.Understanding == "" {
		return errors.New("missing understanding")
	}
	for _, q := range r.Questions {
		if q.Text == "" {
			return errors.New("a question has no text")
		}
	}
	return nil
}

func validHelper(r helperReply) error {
	if r.Understanding == "" {
		return errors.New("missing understanding")
	}
	return nil
}

const leadShape = `End with a single JSON object:
{"understanding":"2 to 4 sentences, how you understand the idea now","conflicts":["where your understanding differs from your colleague's"],"questions":[{"text":"question?","options":[{"label":"short option","desc":"what it means"}],"multi":false}],"research":"","clear":false}`

// compound commands cannot be judged and the user would have to approve them by hand
const simpleCommands = "When you run something in the terminal, run simple commands one at a time, without loops and complex constructs."

// updates keep the user informed in the lower part of the screen
const updates = "While you work, keep the user posted: before each bigger step and whenever you learn something important, write one or two plain sentences saying what you found and what you do next. No code in these updates."

const leadRules = `Ask thoroughly: 3 to 5 questions per round, each with 2 to 4 options (the user can always write their own answer). Ask about what changes the result: purpose, who will use it, what it must and must not do, look, data, technology, edge cases, how to tell it is done. Do not ask what you can find in the project or what was already said. Put the recommended option first. Always ask in the first two rounds. Fill "research" with a question for deeper research only when an important decision depends on it, otherwise leave it empty, your colleague already does the ordinary searching. Later set "clear" to true, but only when another answer would no longer change the plan. Write simply and without jargon. Do not change anything, only read. ` + simpleCommands

const helperShape = updates + ` End with a single JSON object:
{"understanding":"2 to 4 sentences, how you understand the idea now","findings":["specific finding, with a link if it is from the web"],"questions":["what else your colleague should ask the user"]}`

type helperOut struct {
	who     agent.Worker
	r       helperReply
	session string
	err     error
}

type planner struct {
	e           *Engine
	lead, help  agent.Worker
	leadDir     string
	helpDir     string
	leadSession string
	helpSession map[agent.Worker]string
	idea        string
	transcript  strings.Builder
	last        helperReply
	wg          sync.WaitGroup // research still running
}

// Plan talks the idea through and writes the plan.
func (e *Engine) Plan(idea string) error {
	return e.start(func(ctx context.Context) error {
		defer e.logSpending()
		return e.plan(ctx, idea)
	})
}

func (e *Engine) plan(ctx context.Context, idea string) error {
	e.hear(idea)
	lead := e.available(e.config().Lead)
	if d, err := e.P.Dirty(ctx); err != nil {
		return err
	} else if len(d) > 0 {
		e.log("qrt", "", "while planning, agents see the last commit, not uncommitted changes")
	}
	p := &planner{e: e, lead: lead, idea: idea, helpSession: map[agent.Worker]string{}}
	p.help = e.pick(lead, agent.Helium, agent.Sonnet, agent.Neon, agent.Opus) // empty when the lead is alone
	for _, x := range []struct {
		name string
		dir  *string
	}{{"plan-lead", &p.leadDir}, {"plan-help", &p.helpDir}} {
		w, err := e.P.NewWorktree(ctx, x.name)
		if err != nil {
			return err
		}
		defer w.Remove()
		*x.dir = w.Dir
	}
	e.log("You", "team", "%s", idea)
	// background research must end before its folder disappears
	ictx, cancel := context.WithCancel(ctx)
	defer p.wg.Wait()
	defer cancel()
	action, err := p.interview(ictx)
	if err != nil || action == "cancel" {
		return err
	}
	pl, err := p.write(ctx)
	if err != nil {
		return err
	}
	if err := e.P.SavePlan(pl); err != nil {
		return err
	}
	list := ""
	for _, t := range pl.Tasks {
		list += fmt.Sprintf("\n- %s %s (%s)", t.ID, t.Title, t.Agent.Label())
	}
	e.log(p.lead.Label(), "You", "the plan \"%s\" has %s:%s", pl.Title, tasks(len(pl.Tasks)), list)
	if action == "execute" {
		return e.execute(ctx)
	}
	a, err := e.choose(ctx, string(p.lead), "The plan is ready", pl.Markdown(),
		Option{"Run it", "the agents start working"},
		Option{"Keep it for later", "change it with /edit plan and run it with /execute"})
	if err != nil || a != "Run it" {
		return err
	}
	return e.execute(ctx)
}

func tasks(n int) string {
	if n == 1 {
		return "1 task"
	}
	return fmt.Sprintf("%d tasks", n)
}

func (p *planner) research(ctx context.Context, who agent.Worker, prompt string) <-chan helperOut {
	if who == "" {
		return nil
	}
	out := make(chan helperOut, 1)
	session := p.helpSession[who]
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		r, s, err := runJSON(ctx, p.e, turn{who: who, web: true, task: "Research for " + p.lead.Label(), dir: p.helpDir, to: p.lead.Label(), recall: true,
			with:    p.lead.Label() + " leads the planning and asks the user questions. You report to " + p.lead.Label() + ", who compares your view with their own.",
			session: session, prompt: prompt}, validHelper)
		out <- helperOut{who, r, s, err}
	}()
	return out
}

// take picks up a research result. If research fails, planning goes on without it.
func (p *planner) take(ctx context.Context, c <-chan helperOut) error {
	if c == nil {
		return nil
	}
	var h helperOut
	select {
	case h = <-c:
	case <-ctx.Done():
		return ctx.Err()
	}
	if h.session != "" {
		p.helpSession[h.who] = h.session
	}
	if h.err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p.e.bad(h.who.Label(), "research failed: %s", firstLine(h.err.Error()))
		return nil
	}
	// findings add up, the latest understanding wins
	note := h.r.Understanding
	for _, f := range h.r.Findings {
		note += "\n- " + f
	}
	h.r.Findings = append(p.last.Findings, h.r.Findings...)
	p.last = h.r
	p.e.log(h.who.Label(), p.lead.Label(), "%s", note)
	return nil
}

func (p *planner) partners() string {
	s := "You lead the planning. The user answers your questions in a dialog of the app."
	if p.help != "" {
		s += " " + p.help.Label() + " searches the web and the project for you in the background and reports to you."
	}
	return s
}

func (p *planner) interview(ctx context.Context) (string, error) {
	e := p.e
	bg := p.research(ctx, p.help, "We are planning this idea with the user:\n"+p.idea+
		"\n\nYour colleague is asking the user questions. Meanwhile, go through the project in the current folder and search the web: similar solutions, suitable libraries, current versions, limits and risks. Do not change anything. "+simpleCommands+"\n"+helperShape)
	prompt := "You help the user clarify an idea that will then become a plan for a team of AI agents.\n\nIdea:\n" +
		p.idea + "\n\nThe project is in the current folder, take a quick look around. " + leadRules + "\n" + leadShape
	for round := 1; ; round++ {
		e.emit(PhaseMsg{fmt.Sprintf("planning · round %d", round)})
		r, s, err := runJSON(ctx, e, turn{who: p.lead, task: "Questions for you", dir: p.leadDir, recall: true, with: p.partners(), session: p.leadSession, prompt: prompt},
			func(r leadReply) error {
				if err := validLead(r); err != nil {
					return err
				}
				if len(r.Questions) == 0 && !(r.Clear && round > minRounds) {
					return errors.New("questions are missing, keep asking for now")
				}
				return nil
			})
		if s != "" {
			p.leadSession = s
		}
		if err != nil {
			return "", err
		}
		if len(r.Questions) == 0 || round > maxRounds {
			e.log(p.lead.Label(), "", "everything is clear, writing the plan")
			return "plan", p.take(ctx, bg)
		}
		asked := "Planning, round " + fmt.Sprint(round) + ". My understanding: " + r.Understanding
		for _, c := range r.Conflicts {
			asked += "\nWe disagree: " + c
		}
		for _, q := range r.Questions {
			asked += "\n- " + q.Text
		}
		e.say(p.lead.Label(), "You", asked) // the dialog shows it
		d := &Dialog{From: string(p.lead), Title: fmt.Sprintf("Questions · round %d", round), Planning: true,
			Body: "My understanding so far: " + agent.Clean(r.Understanding)}
		for _, c := range r.Conflicts {
			d.Body += "\nThe agents disagree: " + agent.Clean(c)
		}
		for _, q := range r.Questions {
			dq := Question{Text: agent.Clean(q.Text), Multi: q.Multi, Custom: true}
			for _, o := range q.Options {
				dq.Options = append(dq.Options, Option{agent.Clean(o.Label), agent.Clean(o.Desc)})
			}
			d.Questions = append(d.Questions, dq)
		}
		rep, err := e.ask(ctx, d)
		if err != nil || rep.Action == "cancel" {
			if err == nil {
				e.log("You", "team", "ended the planning without a plan")
			}
			return "cancel", err
		}
		var qa strings.Builder
		n, short := 0, ""
		for i, q := range r.Questions {
			a := "(no answer)"
			if i < len(rep.Answers) && len(rep.Answers[i]) > 0 {
				a = strings.Join(rep.Answers[i], "; ")
				n++
			}
			fmt.Fprintf(&qa, "Question: %s\nAnswer: %s\n", q.Text, a)
			short += fmt.Sprintf("\n- %s %s", agent.Clean(q.Text), agent.Clean(a))
		}
		p.transcript.WriteString(qa.String())
		e.log("You", "team", "answered %d of %d questions:%s", n, len(r.Questions), short)
		if err := p.take(ctx, bg); err != nil {
			return "", err
		}
		if rep.Action != "" {
			return rep.Action, nil
		}
		// the helper says how it understands things now and the lead compares both views
		h := p.research(ctx, p.help, "The user answered:\n"+qa.String()+
			"\nWork out what the user wants again, with these answers. Search only for what newly follows from them.\n"+helperShape)
		if err := p.take(ctx, h); err != nil {
			return "", err
		}
		// deeper research runs only when the lead asked for it
		if bg = nil; r.Research != "" {
			bg = p.research(ctx, e.pick(p.lead, agent.Neon, agent.Helium, agent.Sonnet, agent.Opus), "We are planning this idea with the user:\n"+p.idea+"\n\nAnswers so far:\n"+p.transcript.String()+
				"\nLook deeply into this, on the web and in the project: "+r.Research+"\nDo not change anything. "+simpleCommands+"\n"+helperShape)
		}
		prompt = "The user's answers:\n" + qa.String()
		if p.help != "" {
			prompt += "\nYour colleague " + p.help.Label() + " reports:\n" + p.last.text() +
				"\nFirst settle your own understanding, then compare it with your colleague's. Put every difference that changes the result into conflicts and ask about it. "
		}
		prompt += "\n" + leadRules + "\n" + leadShape
	}
}

// write lets the lead write the plan, another model criticize it and the lead fix it.
func (p *planner) write(ctx context.Context) (project.Plan, error) {
	e := p.e
	e.emit(PhaseMsg{"writing the plan"})
	cfg := e.config()
	var roles strings.Builder
	valid := map[string]bool{"": true}
	for _, r := range e.P.ActiveRoles(cfg.Roles) {
		valid[r.Name] = true
		fmt.Fprintf(&roles, "- %s", r.Name)
		if k, ok := r.Agent(); ok {
			fmt.Fprintf(&roles, " (agent %s)", k)
		}
		fmt.Fprintf(&roles, ": %s\n", firstLine(r.Body))
	}
	if roles.Len() == 0 {
		roles.WriteString("none, leave the role field empty\n")
	}
	check := func(pl planReply) error {
		for _, t := range pl.Tasks {
			if !e.on(t.Agent) {
				return fmt.Errorf("%s is not on the team", t.Agent)
			}
			if !valid[t.Role] {
				return fmt.Errorf("role %s does not exist", t.Role)
			}
		}
		return pl.Validate()
	}
	shape := `End with a single JSON object:
{"title":"name","summary":"goal, important decisions and how to tell it is done, in markdown without headings","tasks":[{"id":"T1","title":"short name","agent":"neon","role":"","deps":[],"files":["path"],"body":"what exactly to do and how to verify it"}]}`
	prompt := fmt.Sprintf(`Write the plan of work.

Idea:
%s

What the user answered:
%s
What your colleague found:
%s
Rules:
- %s
- Remaining limits: %s. When two members can do a task equally well, give it to the one with more left.
- The main goal is to save the limit. You plan and approve, give Opus a task only where the others would probably fail, often none.
- The user wants neon to write the biggest code: give it every larger coding task if it is on the team. Searching and smaller code go to sonnet and helium, who are about as good and check each other. Opus approves what neon writes.
- At most %d of opus and sonnet and %d of neon and helium work at the same time. Another model then reviews every task.
- Every task has the overhead of starting an agent and a review. So make larger complete tasks, add small things to a related task and give a small project a single task. Still, let whatever can run in parallel.
- Do not plan a final verification, the app does it.
- Tasks that do not depend on each other must not change the same files. Put the shared base into the first task.
- Every task must make sense on its own, the agent sees only the summary and its own task.
- Do not add anything beyond the request. Write what stayed unclear into the summary as an assumption.
- Available roles:
%s
%s`, p.idea, p.transcript.String(), p.last.text(), e.teamText(), e.limitText(), cfg.Lanes[agent.Claude], cfg.Lanes[agent.Gemini], roles.String(), shape)
	first, s, err := runJSON(ctx, e, turn{who: p.lead, task: "Writing the plan", dir: p.leadDir, session: p.leadSession, prompt: prompt}, check)
	pl := first.Plan
	if err != nil {
		return pl, err
	}
	if e.alone() {
		return pl, nil
	}
	critic := e.reviewer(p.lead)
	c, _, err := runJSON(ctx, e, turn{who: critic, task: "Reviewing the plan of " + p.lead.Label(), dir: p.helpDir, to: p.lead.Label(),
		with: p.lead.Label() + " wrote the plan and gets your comments.",
		prompt: "Check your colleague's plan against what the user wanted. Look only for real problems: missing things, extra things, wrong dependencies, tasks changing the same files, unrealistic steps. Do not change anything.\n\n" +
			"Idea:\n" + p.idea + "\n\nThe user's answers:\n" + p.transcript.String() + "\nPlan:\n" + pl.Markdown() +
			"\nEnd with a single JSON object: {\"ok\":true,\"issues\":[\"specific problem and how to fix it\"]}"},
		func(c critique) error {
			if c.OK == nil {
				return errors.New("missing ok")
			}
			return nil
		})
	if err != nil {
		if ctx.Err() != nil {
			return pl, ctx.Err()
		}
		e.bad(critic.Label(), "the plan review failed: %s", firstLine(err.Error()))
		return pl, nil
	}
	if len(c.Issues) == 0 {
		e.log(critic.Label(), p.lead.Label(), "the plan looks good")
		return pl, nil
	}
	e.log(critic.Label(), p.lead.Label(), "the plan needs changes:\n- %s", strings.Join(c.Issues, "\n- "))
	fixed, _, err := runJSON(ctx, e, turn{who: p.lead, task: "Fixing the plan", dir: p.leadDir, session: s,
		prompt: "Your colleague has comments on the plan. Work in the ones that are justified:\n- " + strings.Join(c.Issues, "\n- ") + "\n\n" + shape}, check)
	if err != nil && ctx.Err() == nil {
		e.bad(p.lead.Label(), "fixing the plan failed, the first version stays")
		return pl, nil
	}
	return fixed.Plan, err
}
