package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

const reviewRounds = 3

var errSkip = errors.New("task skipped")

// Execute carries out the project plan.
func (e *Engine) Execute() error {
	return e.start(func(ctx context.Context) error {
		defer e.logSpending()
		return e.execute(ctx)
	})
}

func (e *Engine) logSpending() {
	if s := e.spending(); s != "" {
		e.log("qrt", "", "%s", s)
	}
}

func (e *Engine) execute(ctx context.Context) error {
	pl, err := e.P.LoadPlan()
	if err != nil {
		return err
	}
	e.mu.Lock()
	if e.speech == "" { // started without talking first, the plan is in the user's language
		e.speech = sample(pl.Title + ". " + pl.Summary)
	}
	e.mu.Unlock()
	if ok, err := e.rightPlace(ctx, pl); err != nil || !ok {
		return err
	}
	if ok, err := e.cleanTree(ctx); err != nil || !ok {
		return err
	}
	e.mu.Lock()
	e.planName, e.tasks, e.proofs = pl.Title, map[string]TaskView{}, nil
	e.mu.Unlock()
	branch := e.P.Branch(ctx)
	status := map[string]string{} // "", "running", "done", "failed"
	doneN := 0
	for _, t := range pl.Tasks {
		if t.Done {
			status[t.ID] = "done"
			doneN++
		}
	}
	if doneN == len(pl.Tasks) {
		return errors.New("all tasks in the plan are already done")
	}
	phase := func() { e.emit(PhaseMsg{fmt.Sprintf("working · %d/%d tasks", doneN, len(pl.Tasks))}) }
	phase()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		id  string
		err error
	}
	results := make(chan result)
	running := map[string]project.Task{}
	failed := 0
	for {
		for again := true; again; {
			again = false
			for _, t := range pl.Tasks {
				if status[t.ID] != "" {
					continue
				}
				ready := true
				for _, d := range t.Deps {
					if status[d] == "failed" {
						status[t.ID] = "failed"
						e.setTask(t.ID, "failed", t.Agent)
						failed++
						e.bad("qrt", "%s skipped, it was waiting for the unfinished %s", t.ID, d)
						again = true
					}
					ready = ready && status[d] == "done"
				}
				if !ready || status[t.ID] != "" {
					continue
				}
				planned := t.Agent
				t.Agent = e.available(t.Agent)
				if !e.free(t.Agent, running) || overlaps(t, running) {
					continue
				}
				if t.Agent != planned {
					why := "is near its limit"
					if !e.on(planned) {
						why = "is off the team"
					}
					e.log("qrt", t.Agent.Label(), "takes over %s from %s, which %s", t.ID, planned.Label(), why)
				}
				status[t.ID] = "running"
				e.setTask(t.ID, "working", t.Agent)
				running[t.ID] = t
				go func() { results <- result{t.ID, e.task(ctx, pl, t, branch)} }()
			}
		}
		e.emit(QueueMsg{e.queued(pl, status, running)})
		if len(running) == 0 {
			break
		}
		r := <-results
		t := running[r.id]
		delete(running, r.id)
		if r.err != nil {
			status[r.id] = "failed"
			e.setTask(r.id, "failed", t.Agent)
			failed++
			if ctx.Err() == nil && !errors.Is(r.err, errSkip) {
				e.bad("qrt", "%s failed: %s", r.id, firstLine(r.err.Error()))
			}
			if ctx.Err() != nil {
				cancel()
				for len(running) > 0 {
					r := <-results
					delete(running, r.id)
				}
				return ctx.Err()
			}
			continue
		}
		status[r.id] = "done"
		e.setTask(r.id, "done", t.Agent)
		doneN++
		if err := e.P.MarkDone(r.id); err != nil {
			e.bad("qrt", "could not save the status of %s to the plan: %v", r.id, err)
		}
		phase()
	}
	if failed > 0 {
		return fmt.Errorf("not finished: %s, run /execute again after fixing it", tasks(failed))
	}
	again, err := e.finalCheck(ctx, pl)
	if err != nil || !again {
		return err
	}
	return e.execute(ctx)
}

// QueueMsg says what each model will do next and why it does not do it yet.
type QueueMsg struct{ Next map[agent.Worker]string }

func (e *Engine) queued(pl project.Plan, status map[string]string, running map[string]project.Task) map[agent.Worker]string {
	out := map[agent.Worker]string{}
	for _, t := range pl.Tasks {
		w := e.available(t.Agent)
		if status[t.ID] != "" || out[w] != "" {
			continue
		}
		var wait []string
		for _, d := range t.Deps {
			if status[d] != "done" {
				wait = append(wait, d)
			}
		}
		why := "waits for a free place, " + e.busyOf(w.Kind(), running)
		if len(wait) > 0 {
			why = "waits for " + strings.Join(wait, " and ")
		} else {
			for id, r := range running {
				if overlaps(t, map[string]project.Task{id: r}) {
					why = "waits for " + id + ", it changes the same files"
				}
			}
		}
		out[w] = fmt.Sprintf("Next: %s %s, %s", t.ID, t.Title, why)
	}
	return out
}

func (e *Engine) busyOf(k agent.Kind, running map[string]project.Task) string {
	var out []string
	for _, r := range running {
		if r.Agent.Kind() == k {
			out = append(out, r.Agent.Label())
		}
	}
	return strings.Join(out, " and ") + " works now"
}

func overlaps(t project.Task, running map[string]project.Task) bool {
	for _, r := range running {
		if t.Overlaps(r) {
			return true
		}
	}
	return false
}

// cleanTree makes sure the project has no unfinished changes.
func (e *Engine) cleanTree(ctx context.Context) (bool, error) {
	d, err := e.P.Dirty(ctx)
	if err != nil || len(d) == 0 {
		return err == nil, err
	}
	a, err := e.choose(ctx, "qrt", "The project has uncommitted changes", strings.Join(d, "\n"),
		Option{"Commit and continue", "commits all the files above"}, Option{"Cancel", "nothing will run"})
	if err != nil || a != "Commit and continue" {
		return false, err
	}
	return true, e.P.CommitAll(ctx, "State before running the plan")
}

// verifyHow keeps a fix of three lines from ending with minutes of testing.
const verifyHow = "Verify the result in proportion to the change. After a small fix, such as a few lines, a text or a condition, run only the quickest check that covers it, once. Run tests of the parts you changed or that use them, not of a part your change cannot affect, and do not build your own browser test for a small fix when reading the code or an existing test is enough. Bigger or risky changes get the full tests. Say what you did not verify."

type review struct {
	OK      *bool    `json:"ok"`
	Issues  []string `json:"issues"`
	Blocked string   `json:"blocked"` // why nobody can do the task here
}

const (
	optRetry  = "Try again"
	optOther  = "Hand it over"
	optSkip   = "Skip the task"
	optAccept = "Accept anyway"
	optMore   = "Keep fixing"
	optDone   = "It is already done"
)

// attempt repeats a step until it works or the user decides otherwise.
func (e *Engine) attempt(ctx context.Context, t *turn) (agent.Result, error) {
	for {
		res, err := e.run(ctx, *t)
		if err == nil || ctx.Err() != nil {
			return res, err
		}
		opts := []Option{{optRetry, "continues where it stopped"}}
		other := e.substitute(t.who)
		if other != "" {
			opts = append(opts, Option{optOther, other.Label() + " takes over the unfinished work"})
		}
		opts = append(opts, Option{optSkip, "and the tasks that depend on it"})
		a, aerr := e.choose(ctx, string(t.who), t.who.Label()+" failed · "+t.task, agent.Clean(err.Error()), opts...)
		if aerr != nil {
			return res, aerr
		}
		switch a {
		case optRetry:
			if res.Session != "" {
				t.session = res.Session
			}
		case optOther:
			t.who, t.session = other, ""
		default:
			return res, errSkip
		}
	}
}

// unfinished finds the branch with work on a task that did not get done. With
// a branch it stores a new one, with "-" it forgets the old one. Task names
// repeat in every plan, so the name of the plan belongs to it.
func (e *Engine) unfinished(plan, task, branch string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	path := e.P.StatePath("unfinished.json")
	m := map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		json.Unmarshal(b, &m)
	}
	key := plan + " / " + task
	if branch == "" {
		return m[key]
	}
	if m[key] = branch; branch == "-" {
		delete(m, key)
	}
	if b, err := json.Marshal(m); err == nil {
		os.WriteFile(path, b, 0o600)
	}
	return branch
}

func (e *Engine) task(ctx context.Context, pl project.Plan, t project.Task, branch string) (err error) {
	w, err := e.P.NewWorktree(ctx, "task-"+t.ID)
	if err != nil {
		return err
	}
	committed, landed := false, false
	from := e.unfinished(pl.Title, t.ID, "") // work from last time
	if from != "" && !w.Take(ctx, from) {
		e.log("qrt", "", "%s starts from the beginning, the work in branch %s does not fit the project any more", t.ID, from)
		from = ""
	}
	defer func() {
		if landed && from != "" {
			e.P.DropBranch(from)
			e.unfinished(pl.Title, t.ID, "-")
		}
	}()
	defer func() {
		if err != nil && !committed {
			// unfinished work is stored too, also after /stop
			committed, _ = w.Commit(context.Background(), t.ID+": work in progress")
		}
		if err != nil && committed {
			if b, kerr := w.Keep(t.ID); kerr == nil {
				e.unfinished(pl.Title, t.ID, b)
				if from != "" { // the new branch has all of it
					e.P.DropBranch(from)
				}
				e.log("qrt", "", "unfinished %s is kept in branch %s, /execute continues from it", t.ID, b)
			}
		}
		w.Remove()
	}()
	brief := fmt.Sprintf("Plan: %s\n%s\n\nTask %s: %s\n%s", pl.Title, pl.Summary, t.ID, t.Title, t.Body)
	if len(t.Files) > 0 {
		brief += "\nFiles: " + strings.Join(t.Files, ", ")
	}
	msg := t.ID + ": " + t.Title
	work := turn{who: t.Agent, web: true, brief: brief, id: t.ID, with: e.crew(t), role: t.Role, task: t.ID + " " + t.Title, dir: w.Dir, files: t.Files, edit: true,
		prompt: brief + "\n\nDo only this task, in the current folder. If there is a CLAUDE.md or AGENTS.md, follow it. Colleagues do the other tasks, do not change their files. Do not change the .qrt folder and do not commit, the app takes care of git. Clean up temporary files. " + verifyHow + " " + blockedHow + " " + e.commands() + " " + updates + " At the end write 1 to 3 sentences: what is done and what is not."}
	if from != "" {
		work.prompt += startedNote
		msg := msg + " (continues from the unfinished work)"
		e.log("qrt", t.Agent.Label(), "%s", msg)
	} else {
		e.log("qrt", t.Agent.Label(), "%s", msg)
	}
	rounds, before, began, away := 0, "", time.Now(), e.elsewhere(t.Files)
	var last *look // the previous review
	for {
		res, err := e.attempt(ctx, &work)
		if err != nil {
			return err
		}
		if res, err = e.consult(ctx, &work, res); err != nil {
			return err
		}
		why, said := blocked(res.Text)
		res.Text = said
		e.say(work.who.Label(), "", t.ID+": "+res.Text)
		work.session = res.Session
		changed, err := w.Commit(ctx, msg)
		if err != nil {
			return err
		}
		committed = changed
		// Without any change there is nothing to review and nothing a stronger
		// model could fix, so the user decides.
		if away && fresh(t.Files, began) {
			changed = true // the results are outside the project, git does not see them
		}
		if why == "" && !changed && len(t.Files) > 0 {
			why = work.who.Label() + " changed no files. " + res.Text
		}
		if why != "" {
			if again, err := e.obstacle(ctx, &work, t, why); err != nil {
				return err
			} else if again {
				continue
			}
			break
		}
		rounds++
		e.setTask(t.ID, "in review", work.who)
		rv, err := e.review(ctx, w, work.who, brief, res.Text, t, last)
		if err != nil {
			return err
		}
		if why = rv.Blocked; why == "" && !changed && len(rv.Issues) > 0 {
			why = work.who.Label() + " changed no files and the review did not pass:\n- " + strings.Join(rv.Issues, "\n- ")
		}
		if why != "" {
			if again, err := e.obstacle(ctx, &work, t, why); err != nil {
				return err
			} else if again {
				continue
			}
			break
		}
		if len(rv.Issues) == 0 {
			break
		}
		last = &look{w.Tip(), rv.Issues}
		e.setTask(t.ID, "working", work.who)
		now := w.Tree(ctx)
		stale := !away && now == before && e.stronger(work.who) == work.who // the fix fixed nothing and nobody stronger is left
		before = now
		if rounds%reviewRounds == 0 || stale {
			opts := []Option{{optMore, "3 more rounds at most"}, {optAccept, "the task counts as done"}, {optSkip, "and the tasks that depend on it"}}
			if rounds >= maxReviews {
				opts = opts[1:]
			}
			a, err := e.halt(ctx, e.reviewer(work.who), t.ID, fmt.Sprintf("%s did not pass %d reviews. What is still wrong:\n- %s", t.ID, rounds, strings.Join(rv.Issues, "\n- ")), opts...)
			if err != nil {
				return err
			}
			if a == optAccept {
				break
			}
			if a != optMore {
				return errSkip
			}
		}
		work.prompt = e.reviewer(work.who).Label() + " found problems in review. Fix the justified ones and briefly say why you are not fixing the rest. " + updates + "\nProblems:\n- " +
			strings.Join(rv.Issues, "\n- ")
		// after the second failure a stronger model takes over
		if s := e.stronger(work.who); rounds%reviewRounds == 2 && s != work.who {
			if s = e.available(s); s != work.who {
				e.log(work.who.Label(), s.Label(), "%s is too hard for me, handing it over", t.ID)
				work.who, work.session = s, ""
			}
		}
	}
	if !committed {
		e.log("qrt", "", "%s done without file changes", t.ID)
		return nil
	}
	if err := e.land(ctx, w, &work, msg, branch); err != nil {
		return err
	}
	landed = true
	e.log("qrt", "", "%s is done and in the project", t.ID)
	return nil
}

// elsewhere says that all files of a task are outside the project, such as
// drafts and pictures.
func (e *Engine) elsewhere(files []string) bool {
	for _, f := range files {
		if !filepath.IsAbs(f) {
			return false
		}
		if rel, err := filepath.Rel(e.P.Dir, f); err == nil && filepath.IsLocal(rel) {
			return false
		}
	}
	return len(files) > 0
}

// fresh says whether anything in the files or folders changed since then.
func fresh(files []string, since time.Time) bool {
	found := false
	for _, f := range files {
		filepath.WalkDir(f, func(_ string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if i, err := d.Info(); err == nil && !d.IsDir() && !i.ModTime().Before(since.Truncate(time.Second)) {
				found = true
				return filepath.SkipAll
			}
			return nil
		})
	}
	return found
}

// obstacle lets the user decide about a task that cannot be done. It returns
// true when the same model should try again and false when the task counts as done.
func (e *Engine) obstacle(ctx context.Context, work *turn, t project.Task, why string) (bool, error) {
	a, err := e.halt(ctx, work.who, t.ID, why, Option{optRetry, "once you removed the obstacle"},
		Option{optSkip, "and the tasks that depend on it"}, Option{optDone, "only when it really is, nothing was changed now"})
	if err != nil {
		return false, err
	}
	switch a {
	case optRetry:
		e.setTask(t.ID, "working", work.who)
		work.prompt = "The user looked at the obstacle and wants you to try the task again. " + blockedHow
		return true, nil
	case optDone:
		return false, nil
	}
	return false, errSkip
}

// approving tells the lead how to look at Neon's work: approve it, do not redo it.
func approving(k, by agent.Worker) string {
	if k == agent.Opus && by == agent.Neon {
		return " You approve Neon's work: report only what really needs fixing, small polish you would like is optional and does not stop the approval."
	}
	return ""
}

// crew tells who takes part in a task and how to reach them.
func (e *Engine) crew(t project.Task) string {
	if e.alone() {
		return "nobody, you are the only one on the team."
	}
	s := e.reviewer(t.Agent).Label() + " will review your work. "
	if lead := e.config().Lead; lead != t.Agent {
		s += lead.Label() + " leads and wrote the plan. "
	}
	s += "Colleagues may be working on other tasks of the plan in their own copies. When your task has an agreement with another one, keep to it exactly: the other part may not be in your copy yet, that is not an obstacle, test your side against the agreement. If it cannot work as written, ask the lead instead of changing it on your own.\nWhen the task is unclear, or tests keep failing after your first fix, ask instead of guessing. Write to colleagues only when you need an answer to go on, never to announce something: every message is paid for. The lead knows the plan best. " + mailHow
	return s
}

// look is what a review found and in which commit.
type look struct {
	tip    string
	issues []string
}

const verdictHow = "\n\nReport only real problems: bugs, unmet requirements, broken things. Not taste and not things outside the task. When nobody can do the task here at all, for example the code is not in this folder, put the reason into blocked and leave issues empty, otherwise leave blocked empty. End with a single JSON object: {\"ok\":true,\"blocked\":\"\",\"issues\":[\"file:line, what is wrong and how to fix it\"]}"

// again asks about a repaired task. The first review already went through all
// of it, so only the reported problems and the new changes are looked at.
func (e *Engine) again(ctx context.Context, w *project.Worktree, t project.Task, report string, last *look) string {
	diff, err := w.Since(ctx, last.tip)
	switch {
	case err != nil || len(diff) > 24000:
		diff = "The new changes are long, open only the parts about the problems: git diff " + last.tip + " HEAD -- <file>"
	case diff == "":
		diff = "(nothing, your colleague's answer says why)"
	}
	return "Review your colleague's corrections of task " + t.ID + ": " + t.Title + ". The whole task has already been reviewed, these problems were found:\n- " + strings.Join(last.issues, "\n- ") +
		"\n\nYour colleague answers:\n" + report + "\n\nEverything that changed since that review:\n" + diff + "\n\n" + e.passed(w.Tree(ctx)) +
		"\n\nCheck only whether these problems are solved, or rightly refused, and whether these new changes broke something. Do not go through the rest of the task again and do not look for new problems in it. Do not change files. " + e.commands() + verdictHow
}

func (e *Engine) review(ctx context.Context, w *project.Worktree, by agent.Worker, brief, report string, t project.Task, last *look) (review, error) {
	diff, err := w.Diff(ctx)
	if err != nil {
		return review{}, err
	}
	if len(diff) > 60000 {
		diff = "The changes are too long, go through them with: git diff " + w.Base + " HEAD"
	}
	if diff == "" {
		diff = "(no file changes)"
	}
	k := e.reviewer(by)
	if k == e.config().Lead && by == agent.Neon {
		// the lead approves from the summary and Neon's report and opens
		// only what looks risky, a whole diff would spend the Claude limit
		diff = w.Sizes(ctx) + "\nThis is only the summary. Open just the few places that look risky with git diff " + w.Base + " HEAD -- <file>."
	}
	e.log(by.Label(), k.Label(), "please review %s", t.ID)
	limit := checkLimit(k, last != nil)
	job := turn{who: k, id: t.ID, task: "Review of " + t.ID + " by " + by.Label(), dir: w.Dir, files: t.Files, to: by.Label(), limit: limit,
		with: by.Label() + " did this task and gets your comments." + approving(k, by),
		prompt: "Review your colleague's work. Do not change files, you may run tests and checks. Stay with the changes below and the code they touch, do not read the rest of the project. " + limitNote(limit) + " " + e.commands() + " " + updates + "\n\n" + brief +
			"\n\nYour colleague reports:\n" + report + "\n\n" + e.passed(w.Tree(ctx)) + "\n\nChanges:\n" + diff + verdictHow}
	if last != nil {
		job.small, job.prompt = true, e.again(ctx, w, t, report, last)
	}
	r, _, err := runJSON(ctx, e, job,
		func(r review) error {
			if r.OK == nil {
				return errors.New("missing ok")
			}
			if !*r.OK && len(r.Issues) == 0 && r.Blocked == "" {
				return errors.New("ok is false but issues is empty")
			}
			return nil
		})
	if rerr := w.Reset(context.Background()); rerr != nil && err == nil {
		err = rerr
	}
	if ctx.Err() != nil {
		return review{}, ctx.Err()
	}
	if err != nil {
		a, aerr := e.choose(ctx, string(k), "The review of "+t.ID+" failed", agent.Clean(err.Error()),
			Option{optRetry, ""}, Option{optAccept, "without a review by another model"}, Option{optSkip, "and the tasks that depend on it"})
		switch {
		case aerr != nil:
			return review{}, aerr
		case a == optRetry:
			return e.review(ctx, w, by, brief, report, t, last)
		case a == optAccept:
			return review{}, nil
		}
		return review{}, errSkip
	}
	if r.Blocked != "" {
		return r, nil // the user is asked
	}
	if len(r.Issues) == 0 {
		e.log(k.Label(), by.Label(), "%s looks good", t.ID)
	} else {
		e.log(k.Label(), by.Label(), "%s needs changes:\n- %s", t.ID, strings.Join(r.Issues, "\n- "))
	}
	return r, nil
}

// land moves a finished task into the project, always one at a time.
func (e *Engine) land(ctx context.Context, w *project.Worktree, work *turn, msg, branch string) error {
	e.mergeMu.Lock()
	defer e.mergeMu.Unlock()
	conflicts, err := w.Update(ctx)
	if err != nil {
		return err
	}
	if len(conflicts) > 0 {
		e.log("qrt", work.who.Label(), "please resolve the conflict in %s", strings.Join(conflicts, ", "))
		work.prompt = "The same files changed in the project meanwhile and there is a conflict. Resolve it so that both your work and your colleague's stay, and remove all conflict markers. Do not commit. Files:\n- " + strings.Join(conflicts, "\n- ")
		if _, err := e.attempt(ctx, work); err != nil {
			return err
		}
		if err := w.Resolved(ctx, conflicts); err != nil {
			return err
		}
	}
	changed, err := w.Commit(ctx, msg)
	if err != nil || !changed {
		return err
	}
	if e.config().Permissions == project.PermAsk {
		ok, err := e.approve(ctx, w, work.who, msg)
		if err != nil {
			return err
		}
		if !ok {
			return errSkip
		}
	}
	for {
		err := error(nil)
		if b := e.P.Branch(ctx); b != branch {
			err = fmt.Errorf("the project is now on branch %s, the plan started on %s", b, branch)
		} else {
			err = w.Land(ctx)
		}
		if err == nil || ctx.Err() != nil {
			return err
		}
		a, aerr := e.choose(ctx, "qrt", "Finished work cannot move into the project", agent.Clean(err.Error()),
			Option{optRetry, "once you remove the obstacle"}, Option{optSkip, "the work stays in a branch"})
		if aerr != nil {
			return aerr
		}
		if a != optRetry {
			return errSkip
		}
	}
}

type verdict struct {
	OK     *bool          `json:"ok"`
	Report string         `json:"report"`
	Fixes  []project.Task `json:"fixes"`
}

// finalCheck lets the lead verify that the finished parts work together.
// It returns true when fixes were added to the plan and should run right away.
func (e *Engine) finalCheck(ctx context.Context, pl project.Plan) (bool, error) {
	if len(pl.Tasks) < 2 {
		e.log("qrt", "You", "the plan is done")
		return false, nil
	}
	if !slices.ContainsFunc(pl.Tasks, func(t project.Task) bool { return !e.elsewhere(t.Files) }) {
		e.log("qrt", "You", "the plan is done, nothing in the project changed. Look at the result and write what you like.")
		return false, nil
	}
	e.emit(PhaseMsg{"final check"})
	w, err := e.P.NewWorktree(ctx, "final")
	if err != nil {
		return false, err
	}
	defer w.Remove()
	lead := e.available(e.config().Lead)
	limit := checkLimit(lead, false)
	done := pl.Title + "\n" + pl.Summary + "\n\nFinished tasks:"
	for _, t := range pl.Tasks {
		done += fmt.Sprintf("\n- %s (%s): %s", t.ID, t.Agent, t.Title)
		if len(t.Files) > 0 {
			done += " · " + strings.Join(t.Files, ", ")
		}
	}
	v, _, err := runJSON(ctx, e, turn{who: lead, id: "final", task: "Final check for you", dir: w.Dir, recall: true, limit: limit,
		with: "The whole team worked on this plan. You report to the user.",
		prompt: "All tasks of the plan are done, reviewed one by one and joined in the current folder. Every task was checked in detail, do not do that again. Look only at what no single review could see: whether the parts fit together, for example that one uses what the other really provides, and whether the goal is met as a whole. Do not change anything. " + limitNote(limit) + " " + e.commands() + " " + updates + "\n\n" + e.passed(w.Tree(ctx)) + "\n\n" + done +
			"\n\n" + e.teamText() + `
End with a single JSON object:
{"ok":true,"report":"first sentence: whether it works; then briefly how to run the result and what does not work, if anything","fixes":[{"id":"F1","title":"short name","agent":"neon","role":"","deps":[],"files":["path"],"body":"what exactly to fix and the quickest check that proves it"}]}
Put only fixes of real problems into fixes, otherwise leave it empty. Join small fixes into a single task, each task costs its own agent and review. Fix ids must differ from the finished tasks.`},
		func(v verdict) error {
			if v.OK == nil || v.Report == "" {
				return errors.New("missing ok or report")
			}
			if len(v.Fixes) == 0 {
				return nil
			}
			for _, t := range v.Fixes {
				if !e.on(t.Agent) {
					return fmt.Errorf("%s is not on the team", t.Agent)
				}
			}
			return project.Plan{Tasks: append(append([]project.Task{}, pl.Tasks...), v.Fixes...)}.Validate()
		})
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, fmt.Errorf("the tasks are done, but the final check failed: %w", err)
	}
	e.log(lead.Label(), "You", "%s", v.Report)
	if len(v.Fixes) == 0 {
		_, err = e.choose(ctx, string(lead), "The plan is done", v.Report, Option{"Close", ""})
		return false, err
	}
	body := v.Report + "\n\nSuggested fixes:"
	for _, t := range v.Fixes {
		body += fmt.Sprintf("\n- %s (%s)", t.Title, t.Agent.Label())
	}
	a, err := e.choose(ctx, string(lead), "The final check found problems", body,
		Option{"Fix them", "the fixes join the plan and run right away"}, Option{"Leave it", "the project stays as it is"})
	if err != nil || a != "Fix them" {
		return false, err
	}
	cur, err := e.P.LoadPlan()
	if err != nil {
		return false, err
	}
	cur.Tasks = append(cur.Tasks, v.Fixes...)
	if err := cur.Validate(); err != nil {
		return false, err
	}
	return true, e.P.SavePlan(cur)
}
