package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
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
	Direct        string         `json:"direct"`  // who makes proposals in the conversation, without a plan
	Project       string         `json:"project"` // another project where the code really is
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
{"understanding":"2 to 4 sentences, how you understand the idea now","conflicts":["where your understanding differs from your colleague's"],"questions":[{"text":"question?","options":[{"label":"short option","desc":"what it means"}],"multi":false}],"research":"","direct":"","project":"","clear":false}`

// compound commands cannot be judged and the user would have to approve them by hand
const simpleCommands = "When you run something in the terminal, run simple commands one at a time, without loops and complex constructs."

// updates keep the user informed in the lower part of the screen
const updates = "While you work, keep the user posted: before each bigger step and whenever you learn something important, write one or two plain sentences saying what you found and what you do next. No code in these updates."

const leadRules = `Ask thoroughly: 3 to 5 questions per round, each with 2 to 4 options (the user can always write their own answer). Ask about what changes the result: purpose, who will use it, what it must and must not do, look, data, technology, edge cases, how to tell it is done. Do not ask what you can find in the project or what was already said. Put the recommended option first. Always ask in the first two rounds. Fill "research" with a question for deeper research only when an important decision depends on it, otherwise leave it empty, your colleague already does the ordinary searching. When the code the idea is about is in another project of the user and not in this folder, put the name of that project into "project" right away and the app offers to switch there, otherwise leave it empty. When the user for now only wants to see proposals, drafts or pictures to choose from, no plan is needed: put the one team member who should make them (usually sonnet) into "direct", with no questions, and they do it with the user in the conversation. Leave it empty for everything else. Later set "clear" to true, but only when another answer would no longer change the plan. Write simply and without jargon. Do not change anything, only read.`

const helperShape = updates + ` End with a single JSON object:
{"understanding":"2 to 4 sentences, how you understand the idea now","findings":["specific finding, with the name of the site if it is from the web"],"questions":["what else your colleague should ask the user"]}
Never copy long redirect addresses from search results, name the site instead.`

// cheap keeps research from reading a whole project before anybody knows what
// matters in it.
const cheap = "Keep it cheap, every file you open is paid for again in each later step. Find out where the idea belongs and open only the parts it touches: search with grep, read excerpts of a few dozen lines instead of whole files and finish within about 15 steps. Do not go through the rest of the project."

// redirects are addresses of search results. They are hundreds of random
// characters long, models break them or get stuck copying them.
var redirects = regexp.MustCompile(`https?://vertexaisearch\.cloud\.google\.com/[\w\-/?=&%]*`)

// showMe finds ideas that may only want proposals. The research waits then,
// because it is probably not needed.
var showMe = regexp.MustCompile(`(?i)n[áa]vrh|proposal|mock-?up|draft|varianty|skin`)

// direct is the member who makes proposals without a plan, or an empty name.
func (e *Engine) direct(r leadReply) agent.Worker {
	if w, ok := agent.ParseWorker(r.Direct); ok && e.on(w) {
		return w
	}
	return ""
}

type helperOut struct {
	who agent.Worker
	r   helperReply
	err error
}

type planner struct {
	e           *Engine
	lead, help  agent.Worker
	leadDir     string
	helpDir     string
	leadSession string
	idea        string
	transcript  strings.Builder
	last        helperReply
	round       int            // finished rounds of questions
	ready       bool           // nothing more to ask, the plan can be written
	direct      agent.Worker   // makes proposals instead of a plan
	stayed      bool           // the user was asked about switching the project
	wg          sync.WaitGroup // research still running
}

// savedPlanning is an interview that did not get to a plan yet.
type savedPlanning struct {
	Idea    string      `json:"idea"`
	Answers string      `json:"answers"`
	Found   helperReply `json:"found"`
	Round   int         `json:"round"`
	Ready   bool        `json:"ready"`
}

func (e *Engine) planningPath() string { return e.P.StatePath("planning.json") }

func (p *planner) save() {
	b, err := json.Marshal(savedPlanning{p.idea, p.transcript.String(), p.last, p.round, p.ready})
	if err == nil {
		err = os.WriteFile(p.e.planningPath(), b, 0o600)
	}
	if err != nil {
		p.e.bad("qrt", "the answers could not be stored: %v", err)
	}
}

// Unfinished returns the idea of an interrupted planning, or an empty text.
func (e *Engine) Unfinished() string { return e.unfinishedPlanning().Idea }

func (e *Engine) unfinishedPlanning() savedPlanning {
	var s savedPlanning
	if b, err := os.ReadFile(e.planningPath()); err == nil && json.Unmarshal(b, &s) != nil {
		return savedPlanning{}
	}
	return s
}

// Plan talks the idea through and writes the plan. Without an idea it goes on
// with the planning that was interrupted.
func (e *Engine) Plan(idea string) error {
	if idea == "" && e.Unfinished() == "" {
		return errors.New("write your idea after /plan")
	}
	return e.start(func(ctx context.Context) error {
		defer e.logSpending()
		old := e.unfinishedPlanning()
		if idea != "" && old.Idea != "" {
			a, err := e.choose(ctx, "qrt", "An earlier planning is not finished", fmt.Sprintf("%s\n\n%d rounds of questions are answered.", clip(old.Idea, 600), old.Round),
				Option{"Start the new one", "the earlier answers are dropped"}, Option{"Continue the earlier one", "your new idea is not used"})
			if err != nil {
				return err
			}
			switch a {
			case "Continue the earlier one":
				idea = ""
			case "Start the new one":
				old = savedPlanning{}
			default:
				return nil
			}
		}
		if idea == "" {
			return e.plan(ctx, old.Idea, old)
		}
		return e.plan(ctx, idea, savedPlanning{})
	})
}

func (e *Engine) plan(ctx context.Context, idea string, old savedPlanning) (err error) {
	e.hear(idea)
	lead := e.available(e.config().Lead)
	p := &planner{e: e, lead: lead, idea: idea, last: old.Found, round: old.Round, ready: old.Ready}
	p.transcript.WriteString(old.Answers)
	if dir := e.meant(idea); dir != "" {
		if gone, err := p.elsewhere(ctx, dir); err != nil || gone {
			if gone { // it goes on there
				os.Remove(e.planningPath())
			}
			return err
		}
	}
	if ok, err := e.visible(ctx); err != nil || !ok {
		return err
	}
	p.save()
	defer func() {
		if err != nil && e.Unfinished() != "" {
			e.log("qrt", "", "the answers are kept, /plan without an idea continues from here")
		}
	}()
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
	if old.Idea == "" {
		e.log("You", "team", "%s", idea)
	} else {
		e.log("qrt", "team", "continuing the planning of: %s", idea)
	}
	// background research must end before its folder disappears
	ictx, cancel := context.WithCancel(ctx)
	defer p.wg.Wait()
	defer cancel()
	action := ""
	if !p.ready {
		if action, err = p.interview(ictx); err != nil {
			return err
		}
	}
	if action == "cancel" {
		os.Remove(e.planningPath())
		return nil
	}
	if action == "direct" {
		cancel()
		p.wg.Wait()
		os.Remove(e.planningPath())
		e.log("qrt", p.direct.Label(), "no plan is needed for proposals, you make them right here with the user")
		text := idea
		if p.transcript.Len() > 0 {
			text += "\n\nWhat the user answered so far:\n" + p.transcript.String()
		}
		left := maxMessages
		_, err := e.converse(ctx, talker{who: p.direct}, "", text+"\n\n(The user wants to see proposals and choose. Make them now and send them as pictures, change nothing in the project yet.)", &left)
		return err
	}
	p.ready = true
	p.save()
	pl, err := p.write(ctx)
	if err != nil {
		return err
	}
	if err := e.P.SavePlan(pl); err != nil {
		return err
	}
	os.Remove(e.planningPath())
	list := ""
	for _, t := range pl.Tasks {
		list += fmt.Sprintf("\n- %s %s (%s)", t.ID, t.Title, t.Agent.Label())
	}
	list += e.order(pl)
	e.log(p.lead.Label(), "You", "the plan \"%s\" has %s:%s", pl.Title, tasks(len(pl.Tasks)), list)
	if action == "execute" {
		return e.execute(ctx)
	}
	a, cerr := e.choose(ctx, string(p.lead), "The plan is ready", pl.Markdown(),
		Option{"Run it", "the agents start working"},
		Option{"Keep it for later", "change it with /edit plan and run it with /execute"})
	if cerr != nil || a != "Run it" {
		return cerr
	}
	return e.execute(ctx)
}

// visible offers to commit first, because the models plan in a copy of the last
// commit and would not see newer work.
func (e *Engine) visible(ctx context.Context) (bool, error) {
	d, err := e.P.Dirty(ctx)
	if err != nil || len(d) == 0 {
		return err == nil, err
	}
	a, err := e.choose(ctx, "qrt", "The project has uncommitted changes", "The models plan from the last commit and will not see these files as they are now:\n"+strings.Join(d, "\n"),
		Option{"Commit and continue", "commits all the files above, only on this computer"}, Option{"Plan without them", "the models see the older state"})
	if err != nil {
		return false, err
	}
	switch a {
	case "Commit and continue":
		return true, e.P.CommitAll(ctx, "State before planning")
	case "Plan without them":
		return true, nil
	}
	return false, nil
}

// togetherText tells whoever writes the plan how many agents may work at once.
func (e *Engine) togetherText() string {
	c := e.config()
	s := fmt.Sprintf("At most %d of opus and sonnet and %d of neon and helium work at once", c.Limit(agent.Claude), c.Limit(agent.Gemini))
	if c.Auto() {
		s += ", opus and sonnet only one of each"
	}
	return s + "."
}

// order shows which tasks run together, empty when there is a single task.
func (e *Engine) order(pl project.Plan) string {
	if len(pl.Tasks) < 2 {
		return ""
	}
	var out []string
	cfg := e.config()
	fits := func(step []project.Task, t project.Task) bool {
		n := 0
		for _, x := range step {
			if x.Agent == t.Agent && e.single(t.Agent) {
				return false
			}
			if x.Agent.Kind() == t.Agent.Kind() {
				n++
			}
		}
		return n < cfg.Limit(t.Agent.Kind())
	}
	for _, s := range pl.Steps(fits) {
		var ids []string
		for _, t := range s {
			ids = append(ids, t.ID)
		}
		x := strings.Join(ids, " + ")
		if len(ids) > 1 {
			x += " together"
		}
		out = append(out, x)
	}
	return "\nOrder: " + strings.Join(out, ", then ")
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
	first := p.transcript.Len() == 0 // later prompts have everything in them
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		// Every research starts a new conversation. While the user answers, the
		// app of the model forgets the old one and all of it would be paid again.
		r, _, err := runJSON(ctx, p.e, turn{who: who, web: true, explore: true, task: "Research for " + p.lead.Label(), dir: p.helpDir, to: p.lead.Label(), recall: first,
			with:   p.lead.Label() + " leads the planning and asks the user questions. You report to " + p.lead.Label() + ", who compares your view with their own.",
			prompt: prompt}, validHelper)
		out <- helperOut{who, r, err}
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
	if h.err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		p.e.bad(h.who.Label(), "research failed: %s", firstLine(h.err.Error()))
		return nil
	}
	h.r.Understanding = redirects.ReplaceAllString(h.r.Understanding, "web search")
	for i, f := range h.r.Findings {
		h.r.Findings[i] = redirects.ReplaceAllString(f, "web search")
	}
	// findings add up, the latest understanding wins
	note := h.r.Understanding
	for _, f := range h.r.Findings {
		note += "\n- " + f
	}
	h.r.Findings = append(p.last.Findings, h.r.Findings...)
	p.last = h.r
	p.save()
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
	var bg <-chan helperOut
	study := func() {
		bg = p.research(ctx, p.help, "We are planning this idea with the user:\n"+p.idea+
			"\n\nYour colleague is asking the user questions. Meanwhile, go through the project in the current folder and search the web: similar solutions, suitable libraries, current versions, limits and risks. "+cheap+" The details come later with the user's answers. Do not change anything. "+p.e.commands()+"\n"+helperShape)
	}
	later := false
	if p.last.Understanding == "" {
		if later = showMe.MatchString(p.idea); !later {
			study()
		}
	}
	prompt := "You help the user clarify an idea that will then become a plan for a team of AI agents.\n\nIdea:\n" +
		p.idea + "\n\nThe project is in the current folder, take a quick look around. "
	if p.round > 0 {
		prompt += fmt.Sprintf("\n\nThe planning was interrupted after round %d and goes on now. Do not ask again what is answered here:\n%s\nWhat your colleague found:\n%s\n", p.round, p.transcript.String(), p.last.text())
	}
	prompt += leadRules + " " + e.commands() + "\n" + leadShape
	for round := p.round + 1; ; round++ {
		e.emit(PhaseMsg{fmt.Sprintf("planning · round %d", round)})
		r, s, err := runJSON(ctx, e, turn{who: p.lead, task: "Questions for you", dir: p.leadDir, recall: true, with: p.partners(), session: p.leadSession, prompt: prompt},
			func(r leadReply) error {
				if err := validLead(r); err != nil {
					return err
				}
				if len(r.Questions) == 0 && e.direct(r) == "" && e.sibling(r.Project) == "" && !(r.Clear && round > minRounds) {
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
		if dir := e.sibling(r.Project); dir != "" && !p.stayed {
			if gone, err := p.elsewhere(ctx, dir); err != nil || gone {
				return "cancel", err
			}
		}
		if p.direct = e.direct(r); p.direct != "" && len(r.Questions) == 0 {
			return "direct", nil
		}
		if later {
			later = false
			study()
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
		p.round = round
		p.save()
		e.log("You", "team", "answered %d of %d questions:%s", n, len(r.Questions), short)
		if err := p.take(ctx, bg); err != nil {
			return "", err
		}
		if rep.Action != "" {
			return rep.Action, nil
		}
		// the helper says how it understands things now and the lead compares both views
		h := p.research(ctx, p.help, "We are planning this idea with the user:\n"+p.idea+"\n\nAll answers so far, the newest are last:\n"+p.transcript.String()+
			"\nWhat you already found, do not verify or repeat it:\n"+p.last.text()+
			"\nWork out what the user wants again, with the newest answers. Search only for what newly follows from them, often that is nothing and you answer from what is known. Do not open general documents such as the readme again, the findings and notes have what matters. "+cheap+" Do not change anything. "+p.e.commands()+"\n"+helperShape)
		if err := p.take(ctx, h); err != nil {
			return "", err
		}
		// deeper research runs only when the lead asked for it
		if bg = nil; r.Research != "" {
			bg = p.research(ctx, e.pick(p.lead, agent.Neon, agent.Helium, agent.Sonnet, agent.Opus), "We are planning this idea with the user:\n"+p.idea+"\n\nAnswers so far:\n"+p.transcript.String()+
				"\nLook deeply into this, on the web and in the project: "+r.Research+"\nOpen what the question needs and nothing else, search with grep instead of reading whole files. Do not change anything. "+p.e.commands()+"\n"+helperShape)
		}
		prompt = "The user's answers:\n" + qa.String()
		if p.help != "" {
			prompt += "\nYour colleague " + p.help.Label() + " reports:\n" + p.last.text() +
				"\nFirst settle your own understanding, then compare it with your colleague's. Put every difference that changes the result into conflicts and ask about it. "
		}
		prompt += "\n" + leadRules + " " + e.commands() + "\n" + leadShape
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
- The main goal is to save the limit. You plan and approve, give Opus only the most complex tasks, where the others would probably fail, often none. One exception: when two big independent tasks would otherwise both go to sonnet and wait for each other, and nobody else on the team fits, give the harder one to opus so that they run at once. Two tasks for the same Claude model always run one after another. Do not use the exception when the Claude limit is more than three quarters used, only one agent works then anyway.
- The user wants neon to write the biggest code: give it every larger coding task if it is on the team. Medium code goes to sonnet: a well-defined feature or fix in a few files, and finishing or connecting what neon started. Searching, web research and small edits go to helium. Without sonnet medium code goes to neon. Sonnet checks helium, neon checks sonnet, Opus approves what neon writes.
- You decide who works when and what runs at the same time: tasks that do not depend on each other and do not share files start together on their own. %s Another model then reviews every task.
- Every task has the overhead of starting an agent and a review. So make larger complete tasks, add small things to a related task and give a small project a single task. Run work in parallel when the parts are big enough to be worth their own agent and review, by different members, never split small work only to run it at once.
- Do not plan a final verification and do not write rules about commits, the app takes care of both.
- No task should be so big that one model must keep more than about ten files or 1500 changed lines in mind. Split it where the parts make sense alone.
- Name the exact places (file and function) you already know in the body of a task, so that nobody has to look for them again.
- Put the biggest work first. A small task may run beside it, but nothing waits for a small task it does not really need. A task depends on another one only when its work cannot even be written without the finished files of the other.
- Often one part only needs to know what the other will provide: names, states, numbers, fields, a file format. Then do not make it wait. Decide this agreement yourself, look up in the code what already exists, and write it word for word into the body of both tasks under "Agreement:", with who provides and who uses it. Keep it to a few lines with only what both sides must match, do not design or compute the rest in the plan. Both start at once, each builds and tests against the agreement, and the final check verifies that they fit. For example the logic of a new screen and its texts and look can be made at the same time.
- Tasks that do not depend on each other must not change the same files, so write every file a task will change into files, also tests and documents. When two parts would touch the same file, give all changes of that file to one of them.
- Every task must make sense on its own, the agent sees only the summary and its own task.
- When the user wants to see proposals, the task ends by sending the pictures into the conversation with @image lines, and the user chooses before anything in the project changes.
- Do not add anything beyond the request. Write what stayed unclear into the summary as an assumption.
- Available roles:
%s
%s`, p.idea, p.transcript.String(), p.last.text(), e.teamText(), e.limitText(), e.togetherText(), roles.String(), shape)
	first, s, err := runJSON(ctx, e, turn{who: p.lead, task: "Writing the plan", dir: p.leadDir, session: p.leadSession, prompt: prompt}, check)
	pl := first.Plan
	if err != nil {
		return pl, err
	}
	if e.alone() {
		return pl, nil
	}
	speed := ""
	if s := strings.TrimSpace(e.order(pl)); s != "" {
		speed = "\nHow the app will run it. " + s + ". " + e.togetherText() + " When a bigger task waits for another one only because of names, states or a format that can be agreed on now, or because two parallel tasks belong to the same member, say which dependency to drop, what the agreement in both tasks should say, or who should take the task. Leave real dependencies and small plans as they are, splitting costs tokens.\n"
	}
	critic := e.reviewer(p.lead)
	c, _, err := runJSON(ctx, e, turn{who: critic, explore: true, task: "Reviewing the plan of " + p.lead.Label(), dir: p.helpDir, to: p.lead.Label(),
		with: p.lead.Label() + " wrote the plan and gets your comments.",
		prompt: "Check your colleague's plan against what the user wanted. Look only for real problems: missing things, extra things, wrong dependencies, tasks changing the same files, unrealistic steps. The plan comes from research that is already paid for, so do not repeat it: judge the plan by its text and look into the project only where a mistake would break it. For that, " + narrowCheck + " Do not change anything.\n\n" +
			"Idea:\n" + p.idea + "\n\nThe user's answers:\n" + p.transcript.String() + "\nPlan:\n" + pl.Markdown() + speed +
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
