package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

type fake struct {
	mu    sync.Mutex
	f     func(ctx context.Context, r agent.Request, perm agent.OnPerm) (string, error)
	calls []agent.Request
	// stream sends events before the answer, length is how long the session is
	stream func(ctx context.Context, r agent.Request, ev agent.OnEvent)
	length int
	polite bool // reports a regular end when it is stopped, like agy
	now    int
	peak   int
}

func (f *fake) Run(ctx context.Context, r agent.Request, ev agent.OnEvent, perm agent.OnPerm) (agent.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, r)
	f.now++
	f.peak = max(f.peak, f.now)
	f.mu.Unlock()
	defer func() { f.mu.Lock(); f.now--; f.mu.Unlock() }()
	if f.stream != nil {
		f.stream(ctx, r, ev)
		if ctx.Err() != nil && f.polite {
			return agent.Result{Session: "cut"}, nil
		}
		if ctx.Err() != nil {
			return agent.Result{Session: "cut", Tokens: 500}, ctx.Err()
		}
	}
	s, err := f.f(ctx, r, perm)
	if err != nil {
		return agent.Result{Text: s}, err
	}
	return agent.Result{Text: s, Session: "s", Tokens: 1000, Wrote: 100, Context: f.length}, nil
}
func (f *fake) Limits(context.Context) (agent.Limits, error) { return agent.Limits{}, nil }
func (f *fake) Models(context.Context) ([]string, error)     { return nil, nil }

type rig struct {
	t      *testing.T
	p      *project.Project
	e      *Engine
	c, g   *fake
	done   chan error
	mu     sync.Mutex
	logs   []string
	titles []string
	answer func(*Dialog) Reply
	gone   []SwitchMsg
}

func pick(label string) Reply { return Reply{Answers: [][]string{{label}}} }

func setup(t *testing.T) *rig {
	d := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(d, "cfg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(d, "cache"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(d, "gitconfig"))
	os.WriteFile(filepath.Join(d, "gitconfig"), []byte("[user]\nname=T\nemail=t@t\n[init]\ndefaultBranch=main\n"), 0o600)
	p, err := project.Create(filepath.Join(d, "proj"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	r := &rig{t: t, p: p, c: &fake{}, g: &fake{}, done: make(chan error, 1)}
	r.e = New(p, map[agent.Kind]agent.Agent{agent.Claude: r.c, agent.Gemini: r.g}, func(m any) {
		switch m := m.(type) {
		case LogMsg:
			r.mu.Lock()
			r.logs = append(r.logs, m.From+">"+m.To+": "+m.Text)
			r.mu.Unlock()
		case DialogMsg:
			r.mu.Lock()
			r.titles = append(r.titles, m.D.Title)
			f := r.answer
			r.mu.Unlock()
			if f != nil {
				go m.D.Answer(f(m.D))
			}
		case SwitchMsg:
			r.mu.Lock()
			r.gone = append(r.gone, m)
			r.mu.Unlock()
		case JobDoneMsg:
			r.done <- m.Err
		}
	})
	// the settings must still point to the test folder when the last job ends
	t.Cleanup(func() {
		for r.e.Busy() {
			<-r.e.Stop()
		}
	})
	return r
}

func (r *rig) wait() error {
	r.t.Helper()
	select {
	case err := <-r.done:
		return err
	case <-time.After(20 * time.Second):
		r.t.Fatal("the job did not end")
		return nil
	}
}

func (r *rig) plan(ts ...project.Task) {
	if err := r.p.SavePlan(project.Plan{Title: "P", Summary: "s", Tasks: ts}); err != nil {
		r.t.Fatal(err)
	}
}

func (r *rig) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(r.p.Dir, name))
	return string(b)
}

func put(dir, name, s string) { os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644) }

// worker writes a file for its task and approves reviews.
func worker(ctx context.Context, r agent.Request, _ agent.OnPerm) (string, error) {
	if !r.Edit {
		return `{"ok":true,"issues":[],"report":"it works"}`, nil
	}
	for _, id := range []string{"T1", "T2", "T3"} {
		if strings.Contains(r.Prompt, "Task "+id) {
			put(r.Dir, id+".txt", id)
		}
	}
	time.Sleep(150 * time.Millisecond)
	return "done", nil
}

func TestExecuteParallel(t *testing.T) {
	r := setup(t)
	r.c.f, r.g.f = worker, worker
	r.p.Config.Lanes = map[agent.Kind]int{agent.Claude: 2, agent.Gemini: 1}
	r.e.Reload()
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet}, project.Task{ID: "T2", Title: "b", Agent: agent.Sonnet},
		project.Task{ID: "T3", Title: "c", Agent: agent.Helium, Deps: []string{"T1", "T2"}})
	r.answer = func(*Dialog) Reply { return pick("Close") }
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err, r.logs)
	}
	if r.read("T1.txt") != "T1" || r.read("T2.txt") != "T2" || r.read("T3.txt") != "T3" {
		t.Fatal("files are missing", r.logs)
	}
	if r.c.peak != 2 {
		t.Fatalf("%d ran at once", r.c.peak)
	}
	pl, _ := r.p.LoadPlan()
	for _, x := range pl.Tasks {
		if !x.Done {
			t.Fatal(x.ID, "is not done")
		}
	}
	if d, _ := r.p.Dirty(context.Background()); len(d) > 0 {
		t.Fatal(d)
	}
	if l, _ := project.Git(context.Background(), r.p.Dir, "worktree", "list"); strings.Count(l, "\n") != 1 {
		t.Fatal(l)
	}
	if r.e.Execute(); r.wait() == nil {
		t.Fatal("a finished plan ran again")
	}
}

// Without numbers from the user Opus runs beside Sonnet, but never two of the
// same Claude model, and an app near its limit gets one agent.
func TestSwarmOnItsOwn(t *testing.T) {
	run := func(r *rig, ts ...project.Task) int {
		r.c.f, r.g.f = worker, worker
		r.plan(ts...)
		r.answer = func(*Dialog) Reply { return pick("Close") }
		r.e.Execute()
		if err := r.wait(); err != nil {
			t.Fatal(err, r.logs)
		}
		return r.c.peak
	}
	a, b := project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet}, project.Task{ID: "T2", Title: "b", Agent: agent.Opus}
	if n := run(setup(t), a, b); n != 2 {
		t.Errorf("Opus and Sonnet: %d ran at once", n)
	}
	same := b
	same.Agent = agent.Sonnet
	if n := run(setup(t), a, same); n != 1 {
		t.Errorf("two times Sonnet: %d ran at once", n)
	}
	r := setup(t)
	r.e.SetLimits(agent.Claude, agent.Limits{FiveHour: agent.Window{Known: true, Used: 0.8}})
	if n := run(r, a, b); n != 1 {
		t.Errorf("near the limit: %d ran at once", n)
	}
	r = setup(t)
	a.Files, b.Files = []string{"x"}, []string{"x"}
	if n := run(r, a, b); n != 1 {
		t.Errorf("the same file: %d ran at once", n)
	}
}

func TestOrder(t *testing.T) {
	r := setup(t)
	task := func(id string, w agent.Worker, file string, deps ...string) project.Task {
		return project.Task{ID: id, Title: id, Agent: w, Files: []string{file}, Deps: deps}
	}
	for want, ts := range map[string][]project.Task{
		"T1 + T2 together, then T3, then T4": {task("T1", agent.Opus, "a"), task("T2", agent.Sonnet, "b"), task("T3", agent.Neon, "a"), task("T4", agent.Neon, "d", "T3")},
		// two of the same Claude model never run at once
		"T1 + T3 together, then T2": {task("T1", agent.Sonnet, "a"), task("T2", agent.Sonnet, "b"), task("T3", agent.Helium, "c")},
		// and there are two places for Gemini
		"T1 + T2 together, then T3": {task("T1", agent.Neon, "a"), task("T2", agent.Helium, "b"), task("T3", agent.Neon, "c")},
	} {
		if s := r.e.order(project.Plan{Tasks: ts}); s != "\nOrder: "+want {
			t.Errorf("%q, want %q", s, want)
		}
	}
}

// Whoever checks the plan sees what waits for what, and the worker knows that
// the other side of an agreement may be missing for now.
func TestPlanWithoutWaiting(t *testing.T) {
	r := setup(t)
	var critic, fix, work string
	r.c.f = func(ctx context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		plan := `{"title":"x","summary":"s","tasks":[{"id":"T1","title":"a","agent":"neon","files":["a"],"body":"b"},{"id":"T2","title":"c","agent":"sonnet","deps":["T1"],"files":["b"],"body":"b"}]}`
		if strings.Contains(q.Prompt, "has comments on the plan") {
			fix = q.Prompt
			return strings.Replace(plan, `"deps":["T1"],`, "", 1), nil
		}
		if q.Edit {
			work = q.Prompt
			return worker(ctx, q, p)
		}
		return plan, nil
	}
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		critic = q.Prompt
		return `{"ok":false,"issues":["T2 needs only the names, agree on them"]}`, nil
	}
	r.answer = func(*Dialog) Reply { return pick("Keep it for later") }
	r.e.start(func(ctx context.Context) error {
		return r.e.plan(ctx, "idea", savedPlanning{Idea: "idea", Ready: true})
	})
	if err := r.wait(); err != nil {
		t.Fatal(err, r.logs)
	}
	if !strings.Contains(critic, "Order: T1, then T2.") || !strings.Contains(fix, "agree on them") {
		t.Errorf("%q", critic)
	}
	if s := strings.Join(r.logs, "\n"); !strings.Contains(s, "Order: T1 + T2 together") {
		t.Error(s)
	}
	if s := r.e.crew(project.Task{Agent: agent.Sonnet}); !strings.Contains(s, "keep to it exactly") {
		t.Error(s, work)
	}
}

func TestReviewLoopAndSkip(t *testing.T) {
	r := setup(t)
	// without Opus nobody is stronger than Neon, so Neon keeps the task
	r.p.Config.Off = []agent.Worker{agent.Opus}
	r.e.Reload()
	n := 0
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		n++
		put(q.Dir, "a.txt", strings.Repeat("x", n))
		return "ok", nil
	}
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		put(q.Dir, "mess.txt", "a reviewer must not write")
		return "Here: {\"ok\":false,\"issues\":[\"still wrong\"]}", nil
	}
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon}, project.Task{ID: "T2", Title: "b", Agent: agent.Neon, Deps: []string{"T1"}})
	r.answer = func(d *Dialog) Reply { return pick(optSkip) }
	r.e.Execute()
	if r.wait() == nil || n != 3 {
		t.Fatalf("%d rounds, %v", n, r.logs)
	}
	if r.read("a.txt") != "" {
		t.Fatal("unapproved work is in the project")
	}
	s, err := project.Git(context.Background(), r.p.Dir, "ls-tree", "--name-only", "qrt/T1-1")
	if err != nil || strings.TrimSpace(s) != "a.txt" {
		t.Fatal(s, err)
	}
}

func TestErrorHandover(t *testing.T) {
	r := setup(t)
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if q.Edit {
			return "", errors.New("limit reached")
		}
		return `{"ok":true}`, nil
	}
	r.g.f = worker
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet})
	r.answer = func(*Dialog) Reply { return pick(optOther) }
	r.e.Execute()
	if err := r.wait(); err != nil || r.read("T1.txt") != "T1" {
		t.Fatal(err, r.logs)
	}
}

func TestAskModeRejects(t *testing.T) {
	r := setup(t)
	r.c.f, r.g.f = worker, worker
	r.p.Config.Permissions = project.PermAsk
	r.e.Reload()
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Helium})
	r.answer = func(d *Dialog) Reply {
		if !strings.Contains(d.Body, "+T1") {
			t.Errorf("the dialog does not show the changes: %q", d.Body)
		}
		return pick("Reject")
	}
	r.e.Execute()
	if r.wait() == nil || r.read("T1.txt") != "" {
		t.Fatal("a rejected change went through")
	}
	// a chat with Gemini lands only after approval
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if q.Dir == r.p.Dir {
			t.Error("Gemini runs directly in the project")
		}
		put(q.Dir, "chat.txt", "ahoj")
		return "ok", nil
	}
	r.answer = func(*Dialog) Reply { return pick("Accept") }
	r.e.Chat([]agent.Worker{agent.Neon}, "", "do it")
	if err := r.wait(); err != nil || r.read("chat.txt") != "ahoj" {
		t.Fatal(err)
	}
}

func TestPermissions(t *testing.T) {
	r := setup(t)
	asked := 0
	r.answer = func(*Dialog) Reply { asked++; return pick(optAlways) }
	check := func(edit bool, p agent.PermRequest) bool {
		return r.e.permit(context.Background(), turn{who: agent.Sonnet, edit: edit}, p, func(int) {})
	}
	cmd := agent.PermRequest{Kind: agent.PermCommand, Detail: "npm test"}
	if !check(true, cmd) || !check(true, cmd) || asked != 1 {
		t.Fatal("always allow does not hold", asked)
	}
	if check(true, agent.PermRequest{Kind: agent.PermCommand, Detail: "npm test -- --other"}); asked != 2 {
		t.Fatal("one exact command allowed a longer one", asked)
	}
	asked = 1
	if check(false, agent.PermRequest{Kind: agent.PermEdit}) || asked != 1 {
		t.Fatal("a review could write")
	}
	if !check(false, agent.PermRequest{Kind: agent.PermRead}) || asked != 1 {
		t.Fatal("reading asked")
	}
	r.answer = func(*Dialog) Reply { return Reply{Action: "cancel"} }
	if check(true, agent.PermRequest{Kind: agent.PermCommand, Detail: "rm x"}) {
		t.Fatal("esc allowed a command")
	}
}

func TestPlanFlow(t *testing.T) {
	r := setup(t)
	lead := 0
	r.c.f = func(_ context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		switch {
		case strings.HasPrefix(q.Prompt, "Write the plan"), strings.HasPrefix(q.Prompt, "Your colleague has comments"):
			if !strings.Contains(q.Prompt, "blue") && strings.HasPrefix(q.Prompt, "Write") {
				t.Error("the plan does not know the answers")
			}
			return `{"title":"Thing","summary":"s","tasks":[{"id":"T1","title":"a","agent":"helium","body":"b"}]}`, nil
		case q.Edit || strings.HasPrefix(q.Prompt, "Review your"):
			return worker(nil, q, p)
		}
		lead++
		if lead == 1 {
			return "nonsense without json", nil
		}
		if lead <= 3 {
			return `{"understanding":"u","conflicts":["web or app"],"questions":[{"text":"colour?","options":[{"label":"blue"}]}]}`, nil
		}
		return `{"understanding":"u","questions":[],"clear":true}`, nil
	}
	r.g.f = func(ctx context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		if q.Edit {
			return worker(ctx, q, p)
		}
		if strings.HasPrefix(q.Prompt, "Review your colleague's work") {
			return `{"ok":true}`, nil
		}
		if strings.HasPrefix(q.Prompt, "Check your colleague's plan") {
			return `{"ok":false,"issues":["a test is missing"]}`, nil
		}
		return `{"understanding":"g","findings":["found it"],"questions":[]}`, nil
	}
	r.answer = func(d *Dialog) Reply {
		if d.Planning {
			if !strings.Contains(d.Body, "web or app") {
				t.Error("the dialog does not show the conflict")
			}
			return pick("blue")
		}
		return pick("Run it")
	}
	r.e.Plan("make a thing")
	if err := r.wait(); err != nil {
		t.Fatal(err, r.logs)
	}
	if r.read("T1.txt") != "T1" || lead != 4 {
		t.Fatal(lead, r.logs, r.titles)
	}
}

func TestStopDuringQuestions(t *testing.T) {
	r := setup(t)
	block := func(ctx context.Context, _ agent.Request, _ agent.OnPerm) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	r.g.f = block
	r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		return `{"understanding":"u","questions":[{"text":"q"}]}`, nil
	}
	r.answer = func(*Dialog) Reply { return Reply{Action: "cancel"} }
	r.e.Plan("x")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if r.g.now != 0 {
		t.Fatal("research is still running")
	}
	r.c.f = block
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "x")
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "y") // waits, and stopping drops it
	<-r.e.Stop()
	if !errors.Is(r.wait(), context.Canceled) || r.e.Busy() {
		t.Fatal("it did not stop")
	}
}

func TestStopKeepsWork(t *testing.T) {
	r := setup(t)
	started := make(chan bool)
	r.c.f = func(ctx context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		put(q.Dir, "half.txt", "half")
		close(started)
		<-ctx.Done()
		return "", ctx.Err()
	}
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet})
	r.e.Execute()
	<-started
	<-r.e.Stop()
	r.wait()
	if s, _ := project.Git(context.Background(), r.p.Dir, "show", "qrt/T1-1:half.txt"); s != "half" {
		t.Fatalf("%q %v", s, r.logs)
	}
}

func TestPause(t *testing.T) {
	r := setup(t)
	r.c.f, r.g.f = worker, worker
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet})
	r.e.Execute()
	if !r.e.Pause() {
		t.Fatal("cannot pause")
	}
	select {
	case <-r.done:
		t.Fatal("it finished despite the pause")
	case <-time.After(700 * time.Millisecond):
	}
	r.e.Resume()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
}

func TestConflictBetweenTasks(t *testing.T) {
	r := setup(t)
	gate := make(chan bool)
	edit := func(name string) func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		first := true
		return func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
			if !q.Edit {
				return `{"ok":true,"report":"it works"}`, nil
			}
			if strings.Contains(q.Prompt, "there is a conflict") {
				put(q.Dir, "a.txt", "oba\n")
				return "ok", nil
			}
			put(q.Dir, "a.txt", name+"\n")
			if first {
				first = false
				select {
				case gate <- true:
				case <-gate:
				}
			}
			return "ok", nil
		}
	}
	r.c.f, r.g.f = edit("claude"), edit("gemini")
	r.answer = func(*Dialog) Reply { return pick("Close") }
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet}, project.Task{ID: "T2", Title: "b", Agent: agent.Helium})
	r.e.Execute()
	if err := r.wait(); err != nil || r.read("a.txt") != "oba\n" {
		t.Fatal(err, r.read("a.txt"), r.logs)
	}
}

func TestDirtyTree(t *testing.T) {
	r := setup(t)
	r.c.f, r.g.f = worker, worker
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet})
	put(r.p.Dir, "mine.txt", "x")
	r.answer = func(*Dialog) Reply { return pick("Cancel") }
	r.e.Execute()
	r.wait()
	if len(r.c.calls) != 0 {
		t.Fatal("it ran even after cancelling")
	}
}

// After two failures a stronger model takes the task over with the full brief,
// and the final check can add fixes.
func TestEscalationAndFixes(t *testing.T) {
	r := setup(t)
	var mu sync.Mutex
	var who []string
	finals := 0
	f := func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case q.Edit:
			who = append(who, q.Model)
			if !strings.Contains(q.Prompt, "Task ") && q.Session == "" {
				t.Error("the new agent does not know the task: " + q.Prompt)
			}
			name := "a.txt"
			if strings.Contains(q.Prompt, "Task F1") {
				name = "fix.txt"
			}
			put(q.Dir, name, q.Model)
			return "ok", nil
		case strings.HasPrefix(q.Prompt, "All tasks"):
			if q.Model != agent.DefaultModels[agent.Opus] {
				t.Error("the final check is done by " + q.Model)
			}
			if finals++; finals == 1 {
				return `{"ok":false,"report":"something is missing","fixes":[{"id":"F1","title":"fix","agent":"neon","body":"b"}]}`, nil
			}
			return `{"ok":true,"report":"it works"}`, nil
		case strings.Contains(q.Prompt, "+gemini-helium-high"), strings.Contains(q.Prompt, "(nothing, your colleague"):
			return `{"ok":false,"issues":["wrong"]}`, nil
		}
		return `{"ok":true}`, nil
	}
	r.c.f, r.g.f = f, f
	r.answer = func(d *Dialog) Reply { return pick(d.Questions[0].Options[0].Label) }
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Helium}, project.Task{ID: "T2", Title: "b", Agent: agent.Helium, Done: true})
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err, r.logs)
	}
	want := "gemini-helium-high gemini-helium-high gemini-4-neon-high gemini-4-neon-high"
	if got := strings.Join(who, " "); got != want || r.read("a.txt") != "gemini-4-neon-high" || r.read("fix.txt") == "" {
		t.Fatalf("%s\n%v", got, r.logs)
	}
}

func TestLimitRouting(t *testing.T) {
	r := setup(t)
	full := agent.Limits{Week: agent.Window{Known: true, Used: 0.95, Reset: time.Now().Add(time.Hour)}}
	r.e.SetLimits(agent.Claude, full)
	if r.e.available(agent.Opus) != agent.Neon || r.e.available(agent.Sonnet) != agent.Helium || r.e.available(agent.Neon) != agent.Neon {
		t.Fatal("exhausted Claude was not replaced")
	}
	r.e.SetLimits(agent.Gemini, full)
	if r.e.available(agent.Opus) != agent.Opus {
		t.Fatal("replaced although both limits are used up")
	}
	full.Week.Reset = time.Now().Add(-time.Minute)
	r.e.SetLimits(agent.Claude, full)
	if r.e.available(agent.Neon) != agent.Sonnet {
		t.Fatal("a reset limit was not noticed")
	}
}

func TestBeforeJSON(t *testing.T) {
	for in, want := range map[string]string{
		"I checked `a.py`.\n{\"understanding\":\"x\"}": "I checked `a.py`.",
		"Done.\n```json\n{\"ok\":true}\n```":           "Done.",
		"{\n  \"ok\": true}":                           "",
		"The {name} field is empty.":                   "The {name} field is empty.",
	} {
		if got := beforeJSON(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

// Everyone answers in the user's language, also in tasks and reviews.
func TestUserLanguage(t *testing.T) {
	r := setup(t)
	r.c.f, r.g.f = worker, worker
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "ahoj, co umi tenhle projekt")
	r.wait()
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "ok")
	r.wait()
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Helium})
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	calls := append(r.c.calls, r.g.calls...)
	if len(calls) != 4 {
		t.Fatalf("%d calls", len(calls))
	}
	for _, c := range calls {
		if !strings.Contains(c.Prompt, `the user wrote: "ahoj, co umi tenhle projekt"`) {
			t.Errorf("the language is missing in %q", c.Prompt)
		}
	}
}

// Models in a conversation know the team, can write to each other and see
// what was said without them.
func TestConversation(t *testing.T) {
	r := setup(t)
	r.e.Help = "/team opus neon"
	var sonnet, helium []string
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		sonnet = append(sonnet, q.Prompt)
		if len(sonnet) == 1 {
			return "I will ask.\n\n@helium: are you there?\nsecond line\n**@sonnet:** to myself", nil
		}
		return "Helium is here.", nil
	}
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		helium = append(helium, q.Prompt)
		return "yes, hello @opus: nobody", nil
	}
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "try talking to helium please")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if len(sonnet) != 2 || len(helium) != 1 {
		t.Fatalf("sonnet %d, helium %d turns", len(sonnet), len(helium))
	}
	for _, x := range []string{"You are Sonnet", "/team opus neon", "@helium: your message", "The message for you:\ntry talking"} {
		if !strings.Contains(sonnet[0], x) {
			t.Errorf("the introduction misses %q", x)
		}
	}
	if !strings.Contains(helium[0], "Sonnet, your colleague, writes to you. This is not the user:\nare you there?\nsecond line") || !strings.Contains(helium[0], "the user to Sonnet] try talking") {
		t.Errorf("helium got %q", helium[0])
	}
	if !strings.Contains(sonnet[1], "Helium replied to you:\nyes, hello") || strings.Contains(sonnet[1], "You are Sonnet") {
		t.Errorf("sonnet got %q", sonnet[1])
	}
	r.e.Chat([]agent.Worker{agent.Sonnet, agent.Helium}, "", "hello to all of you")
	r.wait()
	if !strings.Contains(helium[1], "Sonnet to the user] Helium is here.") || strings.Contains(helium[1], "You are Helium") {
		t.Errorf("helium got %q", helium[1])
	}
	// after the team changes everyone is told again
	r.p.Config.Off = []agent.Worker{agent.Helium}
	r.e.Reload()
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "and now what is new")
	r.wait()
	if last := sonnet[len(sonnet)-1]; !strings.Contains(last, "off the team") {
		t.Errorf("sonnet got %q", last)
	}
	if _, mail := r.e.messages(agent.Sonnet, "@helium: hi", nil); len(mail) != 0 {
		t.Error("a message went to someone off the team")
	}
}

func TestMessagesEnd(t *testing.T) {
	r := setup(t)
	r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "@neon: again", nil }
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "ok", nil }
	r.e.Chat([]agent.Worker{agent.Opus}, "", "talk forever")
	if err := r.wait(); err != nil || len(r.g.calls) != maxMessages {
		t.Fatal(err, len(r.g.calls))
	}
}

func TestSmallTeams(t *testing.T) {
	r := setup(t)
	r.p.Config.Off = []agent.Worker{agent.Sonnet, agent.Helium}
	r.e.Reload()
	for _, w := range agent.Workers {
		for _, got := range []agent.Worker{r.e.available(w), r.e.reviewer(w), r.e.stronger(w)} {
			if got != agent.Opus && got != agent.Neon {
				t.Errorf("%s leads to %s", w, got)
			}
		}
	}
	if r.e.reviewer(agent.Opus) != agent.Neon || r.e.reviewer(agent.Neon) != agent.Opus || r.e.stronger(agent.Neon) != agent.Opus {
		t.Error("two members do not check each other")
	}
	// Opus alone does everything, also tasks planned for others
	r.p.Config.Off = []agent.Worker{agent.Sonnet, agent.Helium, agent.Neon}
	r.e.Reload()
	r.c.f = func(ctx context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		switch {
		case strings.HasPrefix(q.Prompt, "You help the user"), strings.HasPrefix(q.Prompt, "The user's answers"):
			if strings.Contains(q.Prompt, "reports:") {
				t.Error("a colleague reports although there is none")
			}
			return `{"understanding":"u","questions":[{"text":"q"}]}`, nil
		case strings.HasPrefix(q.Prompt, "Write the plan"):
			return `{"title":"x","summary":"s","tasks":[{"id":"T1","title":"a","agent":"opus","body":"b"}]}`, nil
		}
		return worker(ctx, q, p)
	}
	round := 0
	r.answer = func(d *Dialog) Reply {
		if d.Planning {
			if round++; round == 2 {
				return Reply{Action: "execute"}
			}
			return pick("a")
		}
		return pick(d.Questions[0].Options[0].Label)
	}
	r.e.Plan("make a thing alone")
	if err := r.wait(); err != nil || r.read("T1.txt") != "T1" || len(r.g.calls) != 0 {
		t.Fatal(err, len(r.g.calls), r.logs)
	}
	r.plan(project.Task{ID: "T2", Title: "b", Agent: agent.Helium})
	r.e.Execute()
	if err := r.wait(); err != nil || r.read("T2.txt") != "T2" || len(r.g.calls) != 0 {
		t.Fatal(err, r.logs)
	}
}

// What was said while planning is known in the chat, also after a restart.
func TestSharedMemory(t *testing.T) {
	r := setup(t)
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		return `{"understanding":"u","conflicts":["colour or not"],"questions":[{"text":"which colour?"}]}`, nil
	}
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		return `{"understanding":"g","findings":["the code is elsewhere"],"questions":[]}`, nil
	}
	n := 0
	r.answer = func(*Dialog) Reply {
		if n++; n == 2 {
			return Reply{Action: "cancel"}
		}
		return pick("deep blue")
	}
	r.e.Plan("paint the whole thing")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	var got []agent.Request
	talk := func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		got = append(got, q)
		return "ok", nil
	}
	r.c.f = talk
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "what did we discuss")
	r.wait()
	for _, x := range []string{"paint the whole thing", "which colour? deep blue", "colour or not", "Helium to Opus] g\n- the code is elsewhere", "ended the planning without a plan", "This project is still empty"} {
		if !strings.Contains(got[0].Prompt, x) {
			t.Errorf("the chat does not know %q", x)
		}
	}
	// a new run of the app: the session goes on and nothing is told twice
	agents := r.e.Agents
	r.e = New(r.p, agents, r.e.emit)
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "and now")
	r.wait()
	if got[1].Session != "s" || strings.Contains(got[1].Prompt, "You are Sonnet") || strings.Contains(got[1].Prompt, "deep blue") {
		t.Errorf("after a restart sonnet got %q in session %q", got[1].Prompt, got[1].Session)
	}
	// the session is gone: the model starts again from the stored conversation
	r.e = New(r.p, agents, r.e.emit)
	first := true
	r.c.f = func(ctx context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		if first {
			first = false
			return "", errors.New("no such session")
		}
		return talk(ctx, q, p)
	}
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "still there?")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if last := got[len(got)-1]; last.Session != "" || !strings.Contains(last.Prompt, "You are Sonnet") || !strings.Contains(last.Prompt, "deep blue") {
		t.Errorf("a lost session was not rebuilt: %q", last.Prompt)
	}
	r.e.ForgetChat()
	r.e = New(r.p, agents, r.e.emit)
	if len(r.e.Talk()) != 0 {
		t.Error("/clear left the conversation")
	}
}

// The one who is asked can ask someone else, and the answer comes back.
func TestChainOfMessages(t *testing.T) {
	r := setup(t)
	step := map[string]int{}
	var prompts []string
	f := func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		step[q.Model]++
		prompts = append(prompts, q.Model+"|"+q.Prompt)
		switch q.Model {
		case agent.DefaultModels[agent.Sonnet]:
			if step[q.Model] == 1 {
				return "I ask the lead.\n@opus: tests fail, what now?", nil
			}
			return "done as agreed", nil
		case agent.DefaultModels[agent.Opus]:
			if step[q.Model] == 1 {
				return "Let me check.\n@helium: look it up\n@sonnet: wait a moment", nil
			}
			return "use version 2", nil
		}
		return "version 2 fixes it @neon: no line start", nil
	}
	r.c.f, r.g.f = f, f
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "fix it with the others")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if step[agent.DefaultModels[agent.Sonnet]] != 2 || step[agent.DefaultModels[agent.Opus]] != 2 || step["gemini-helium-high"] != 1 || step["gemini-4-neon-high"] != 0 {
		t.Fatal(step)
	}
	all := strings.Join(prompts, "\n=====\n")
	for _, x := range []string{"Sonnet, your colleague, writes to you", "Opus, your colleague, writes to you", "Helium replied to you:\nversion 2 fixes it", "Opus replied to you:\nuse version 2", "You lead."} {
		if !strings.Contains(all, x) {
			t.Errorf("missing %q", x)
		}
	}
}

// During /execute a model can ask the lead and continues with the answer.
func TestAdviceInTask(t *testing.T) {
	r := setup(t)
	asked := false
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if strings.Contains(q.Prompt, "Neon, your colleague, writes to you") {
			asked = true
			if q.Edit || !strings.Contains(q.Prompt, "Task T1") || q.Dir == r.p.Dir {
				t.Errorf("wrong advice turn: %+v", q)
			}
			return "name it x.txt", nil
		}
		return `{"ok":true}`, nil
	}
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if strings.Contains(q.Prompt, "Opus replied to you:\nname it x.txt") {
			put(q.Dir, "x.txt", "x")
			return "finished", nil
		}
		if !strings.Contains(q.Prompt, "Opus will review your work") || !strings.Contains(q.Prompt, "You are Neon") {
			t.Errorf("neon does not know the crew: %q", q.Prompt)
		}
		return "Not clear.\n@opus: what name?", nil
	}
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon})
	r.e.Execute()
	if err := r.wait(); err != nil || !asked || r.read("x.txt") != "x" {
		t.Fatal(err, asked, r.logs)
	}
	talk := ""
	for _, s := range r.e.Talk() {
		talk += s.From + ">" + s.To + ":" + s.Text + "\n"
	}
	if !strings.Contains(talk, "Neon>Opus:what name?") || !strings.Contains(talk, "T1: finished") {
		t.Error(talk)
	}
}

// A message written while the models work reaches them at the next step.
func TestMessageWhileBusy(t *testing.T) {
	r := setup(t)
	var got []string
	hold := make(chan bool)
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		got = append(got, q.Prompt)
		if len(got) == 1 {
			<-hold
		}
		return "ok", nil
	}
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "start the work")
	for !r.e.Busy() {
		time.Sleep(time.Millisecond)
	}
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "use blue instead")
	close(hold)
	r.wait()
	if len(got) != 2 || !strings.Contains(got[1], "Meanwhile the user wrote to you:\nuse blue instead") {
		t.Fatalf("%q", got)
	}
}

func TestOverview(t *testing.T) {
	r := setup(t)
	r.c.f, r.g.f = worker, worker
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet}, project.Task{ID: "T2", Title: "b", Agent: agent.Helium, Deps: []string{"T1"}})
	if o := r.e.Overview(); o.Title != "P" || o.Tasks[0].Status != "waiting" || len(o.Tasks[1].WaitsFor) != 1 {
		t.Fatalf("%+v", o)
	}
	r.answer = func(*Dialog) Reply { return pick("Close") }
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	for _, e := range []*Engine{r.e, New(r.p, r.e.Agents, r.e.emit)} { // spending survives a restart
		o := e.Overview()
		if o.Done != 2 || o.Tasks[0].Tokens != 2000 || o.Plan[agent.Opus] != 1000 || o.Today[agent.Sonnet] == 0 || o.Week[agent.Helium] == 0 {
			t.Fatalf("%+v", o)
		}
	}
	b, _ := os.ReadFile(r.p.PlanPath())
	r.p.MarkDone("T1")
	if c, _ := os.ReadFile(r.p.PlanPath()); string(c) != string(b) {
		t.Error("a finished task was marked twice")
	}
}

// Bigger code belongs to Neon, unless it is off the team.
func TestNeonWritesBiggerCode(t *testing.T) {
	r := setup(t)
	if !strings.Contains(r.e.about(agent.Sonnet), "hand it to Neon") || !strings.Contains(r.e.about(agent.Neon), "You write the biggest code") || !strings.Contains(r.e.about(agent.Opus), "the biggest code to Neon") {
		t.Error("the team does not know who writes the bigger code")
	}
	r.p.Config.Off = []agent.Worker{agent.Neon}
	r.e.Reload()
	if strings.Contains(r.e.about(agent.Sonnet), "hand it to Neon") {
		t.Error("work goes to Neon, who is off the team")
	}
}

// The roles the user chose: Opus plans and approves Neon, Neon writes the
// biggest code, Sonnet medium code, Helium searches. Sonnet checks Helium, Neon checks Sonnet.
func TestTeamRoles(t *testing.T) {
	r := setup(t)
	for w, x := range map[agent.Worker]string{agent.Opus: "approve it or ask for a small change", agent.Helium: "let Sonnet check it",
		agent.Sonnet: "let Neon check it", agent.Neon: "approves what you write"} {
		if !strings.Contains(r.e.about(w), x) {
			t.Errorf("%s does not know its part", w)
		}
	}
	for w, want := range map[agent.Worker]agent.Worker{agent.Sonnet: agent.Neon, agent.Helium: agent.Sonnet, agent.Neon: agent.Opus, agent.Opus: agent.Neon} {
		if got := r.e.reviewer(w); got != want {
			t.Errorf("%s is checked by %s", w, got)
		}
	}
	if r.e.stronger(agent.Sonnet) != agent.Neon || r.e.stronger(agent.Helium) != agent.Neon || r.e.stronger(agent.Opus) != agent.Opus {
		t.Error("harder work does not go to Neon")
	}
	// Helium asks Sonnet for a check, at its own thinking level, kept small
	var sonnet agent.Request
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if sonnet.Model == "" {
			return "done\n@sonnet: check line 3", nil
		}
		return "thanks", nil
	}
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		sonnet = q
		return "fine", nil
	}
	r.e.Chat([]agent.Worker{agent.Helium}, "", "look it up")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sonnet.Prompt, "open only the places you are pointed to") || !strings.Contains(sonnet.Prompt, "do not forward it") {
		t.Errorf("%q", sonnet.Prompt)
	}
	r.p.Config.Off = []agent.Worker{agent.Sonnet}
	r.e.Reload()
	if strings.Contains(r.e.about(agent.Helium), "let Sonnet check") {
		t.Error("checks go to Sonnet, who is off the team")
	}
}

// A small fix must not end with minutes of testing, a big change still gets
// the full tests.
func TestVerifyInProportion(t *testing.T) {
	r := setup(t)
	var got string
	r.c.f = func(ctx context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		if q.Edit {
			got = q.Prompt
		}
		return worker(ctx, q, p)
	}
	r.g.f = worker
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet})
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "in proportion to the change") || !strings.Contains(got, "get the full tests") {
		t.Errorf("%q", got)
	}
}

// Without Neon the work of Sonnet goes to Opus, not to the weaker Helium.
func TestReviewersWithoutNeon(t *testing.T) {
	r := setup(t)
	r.p.Config.Off = []agent.Worker{agent.Neon}
	r.e.Reload()
	for w, want := range map[agent.Worker]agent.Worker{agent.Sonnet: agent.Opus, agent.Helium: agent.Sonnet, agent.Opus: agent.Sonnet} {
		if got := r.e.reviewer(w); got != want {
			t.Errorf("%s is checked by %s", w, got)
		}
	}
}

// The lead decides from Neon's check and does not read the code itself.
func TestLeadLeavesReadingToNeon(t *testing.T) {
	r := setup(t)
	if a := r.e.about(agent.Opus); !strings.Contains(a, "send it to Neon") || !strings.Contains(a, "do not do it yourself") {
		t.Error("the lead reads code itself")
	}
	if !strings.Contains(r.e.about(agent.Neon), "the changes the lead wants checked") {
		t.Error("Neon does not know it checks changes for the lead")
	}
	// in /execute the lead gets only the summary of Neon's changes
	var review string
	r.g.f = worker
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if strings.HasPrefix(q.Prompt, "Review") {
			review = q.Prompt
		}
		return `{"ok":true,"report":"works"}`, nil
	}
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon})
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(review, "1 file changed") || strings.Contains(review, "+T1") || !strings.Contains(review, "You approve Neon's work") {
		t.Errorf("%q", review)
	}
}

// Found by Neon: Opus must not hand a failed task down, and with a smaller
// team nobody is told to give work to someone who is not there.
func TestRolesInSmallerTeams(t *testing.T) {
	r := setup(t)
	if r.e.stronger(agent.Opus) != agent.Opus || r.e.stronger(agent.Neon) != agent.Opus {
		t.Error("a failed task goes to a weaker model")
	}
	for _, c := range []struct {
		off     []agent.Worker
		who     agent.Worker
		has     []string
		without []string
	}{
		{[]agent.Worker{agent.Sonnet}, agent.Opus, []string{"small edits to Helium", "medium and the biggest code to Neon"}, []string{"Sonnet and Helium", "check each other"}},
		{[]agent.Worker{agent.Neon}, agent.Opus, []string{"medium code and finishing touches to Sonnet", "small edits to Helium", "Work of Helium comes checked by Sonnet"}, []string{"Neon checks", "to Neon"}},
		{nil, agent.Helium, []string{"hand medium code to Sonnet", "hand it to Neon"}, []string{"Medium code is yours"}},
		{[]agent.Worker{agent.Sonnet}, agent.Helium, []string{"hand it to Neon"}, []string{"to Sonnet"}},
		{[]agent.Worker{agent.Helium}, agent.Sonnet, []string{"Medium code is yours", "hand it to Neon"}, []string{"let Helium check"}},
		{[]agent.Worker{agent.Sonnet, agent.Helium}, agent.Opus, []string{"the biggest code to Neon"}, []string{"Sonnet", "Helium, who"}},
	} {
		r.p.Config.Off = c.off
		r.e.Reload()
		rules := checking(r.e.config(), c.who)
		for _, x := range c.has {
			if !strings.Contains(rules, x) {
				t.Errorf("without %v %s misses %q", c.off, c.who, x)
			}
		}
		for _, x := range c.without {
			if strings.Contains(rules, x) {
				t.Errorf("without %v %s is told %q", c.off, c.who, x)
			}
		}
	}
}

// A message written while the work is being stopped still arrives.
func TestMessageDuringStop(t *testing.T) {
	r := setup(t)
	began, got := make(chan bool, 1), make(chan string, 1)
	r.c.f = func(ctx context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if strings.Contains(q.Prompt, "second") {
			got <- q.Prompt
			return "ok", nil
		}
		began <- true
		<-ctx.Done()
		r.e.Chat([]agent.Worker{agent.Sonnet}, "", "second")
		return "", ctx.Err()
	}
	r.e.Chat([]agent.Worker{agent.Sonnet}, "", "first")
	<-began
	r.e.Stop()
	r.wait() // the stopped job
	select {
	case <-got:
		r.wait() // the job with the message
	case <-time.After(5 * time.Second):
		t.Fatal("the message got lost")
	}
}

// When one model fails, the others still answer a question for all.
func TestAllAnswerWithoutTheFailed(t *testing.T) {
	r := setup(t)
	r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "", errors.New("broken") }
	answered := 0
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { answered++; return "hi", nil }
	r.e.Chat([]agent.Worker{agent.Opus, agent.Neon, agent.Helium}, "", "hello everyone")
	if err := r.wait(); err != nil || answered != 2 {
		t.Error(err, answered, r.logs)
	}
}
