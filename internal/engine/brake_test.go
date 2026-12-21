package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

// game creates another project with code next to the open one.
func (r *rig) game() *project.Project {
	r.t.Helper()
	p, err := project.Create(filepath.Join(filepath.Dir(r.p.Dir), "dead-by-larp"))
	if err != nil {
		r.t.Fatal(err)
	}
	p.Close()
	os.MkdirAll(filepath.Join(p.Dir, "src"), 0o755)
	put(p.Dir, "src/tutorial.rs", "code")
	return p
}

func (r *rig) calls() int { return len(r.c.calls) + len(r.g.calls) }

func forbidden(t *testing.T) func(context.Context, agent.Request, agent.OnPerm) (string, error) {
	return func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		t.Error("a model was started")
		return "", errors.New("no")
	}
}

// On 21 December 2026 a plan for one project ran in another, empty one.
func TestPlanOfAnotherProjectMoves(t *testing.T) {
	r := setup(t)
	g := r.game()
	os.MkdirAll(g.DataDir(), 0o755)
	os.WriteFile(g.PlanPath(), []byte("# old"), 0o600)
	r.c.f, r.g.f = forbidden(t), forbidden(t)
	save := func() {
		r.p.SavePlan(project.Plan{Title: "P", Summary: "The code is in `" + g.Dir + "`, run it after /open dead-by-larp.",
			Tasks: []project.Task{{ID: "T1", Title: "a", Agent: agent.Neon, Files: []string{"src/tutorial.rs"}, Body: "b", Done: true}, {ID: "T2", Title: "b", Agent: agent.Neon, Body: "b"}}})
	}
	save()
	r.answer = func(*Dialog) Reply { return pick("Cancel") }
	r.e.Execute()
	if err := r.wait(); err != nil || len(r.gone) != 0 {
		t.Fatal(err, r.gone)
	}
	r.answer = func(d *Dialog) Reply { return pick(d.Questions[0].Options[0].Label) }
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if len(r.gone) != 1 || !r.gone[0].Execute || r.gone[0].Dir != g.Dir {
		t.Fatal(r.gone)
	}
	if pl, err := g.LoadPlan(); err != nil || pl.Title != "P" || pl.Tasks[0].Done {
		t.Fatal(pl, err)
	}
	if old, _ := filepath.Glob(filepath.Join(g.DataDir(), "plan.old-*.md")); len(old) != 1 {
		t.Fatal("the older plan is lost")
	}
}

func TestOwnPlanStays(t *testing.T) {
	r := setup(t)
	g := r.game()
	os.MkdirAll(filepath.Join(r.p.Dir, "src"), 0o755)
	put(r.p.Dir, "src/tutorial.rs", "ours")
	pl := project.Plan{Summary: "Take the look from " + g.Dir, Tasks: []project.Task{{ID: "T1", Files: []string{"src/tutorial.rs"}}}}
	if d := r.e.belongs(pl); d != "" {
		t.Error("a plan that only mentions another project would move to", d)
	}
}

func TestPlanningMovesToTheCode(t *testing.T) {
	r := setup(t)
	g := r.game()
	r.c.f, r.g.f = forbidden(t), forbidden(t)
	r.answer = func(d *Dialog) Reply { return pick(d.Questions[0].Options[0].Label) }
	r.e.Plan("oprava tutorialu deadbylarp")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if len(r.gone) != 1 || r.gone[0].Execute || r.e.Unfinished() != "" {
		t.Fatal(r.gone, r.e.Unfinished())
	}
	e := New(g, r.e.Agents, func(any) {})
	if e.Unfinished() != "oprava tutorialu deadbylarp" {
		t.Fatal("the idea did not move")
	}
	// the lead finds out later, the answers move too
	put(r.p.Dir, "x.txt", "not empty")
	r.p.CommitAll(context.Background(), "x")
	r.gone = nil
	n := 0
	r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		if n++; n == 1 {
			return `{"understanding":"u","questions":[{"text":"q?"}]}`, nil
		}
		return `{"understanding":"u","questions":[],"project":"dead-by-larp"}`, nil
	}
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		return `{"understanding":"g","findings":["f"]}`, nil
	}
	r.answer = func(d *Dialog) Reply {
		if d.Planning {
			return pick("deep blue")
		}
		return pick(d.Questions[0].Options[0].Label)
	}
	r.e.Plan("fix it")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if s := e.unfinishedPlanning(); len(r.gone) != 1 || s.Idea != "fix it" || !strings.Contains(s.Answers, "deep blue") || s.Round != 1 {
		t.Fatal(r.gone, s)
	}
}

func TestBlockedTaskAsksTheUser(t *testing.T) {
	r := setup(t)
	f := func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if !q.Edit {
			t.Error("somebody reviews or advises on nothing")
		}
		return "The folder is empty.\n@opus: what now?\n@blocked: the code is not here, use /open", nil
	}
	r.c.f, r.g.f = f, f
	r.p.Config.Lanes = map[agent.Kind]int{agent.Claude: 1, agent.Gemini: 1}
	r.e.Reload()
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon}, project.Task{ID: "T2", Title: "b", Agent: agent.Helium}, project.Task{ID: "T3", Title: "c", Agent: agent.Helium})
	r.answer = func(d *Dialog) Reply {
		if !strings.Contains(d.Body, "the code is not here") {
			t.Error("the user does not know why:", d.Body)
		}
		time.Sleep(200 * time.Millisecond) // nobody may start meanwhile
		return pick(d.Questions[0].Options[0].Label)
	}
	r.e.Execute()
	if err := r.wait(); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if r.calls() != 1 || len(r.titles) != 1 {
		t.Fatalf("%d steps, %v", r.calls(), r.titles)
	}
	if pl, _ := r.p.LoadPlan(); pl.Tasks[0].Done {
		t.Fatal("the blocked task counts as done")
	}
}

// Models may ignore the @blocked line, so the app watches the files itself.
func TestNothingChangedIsNotReviewed(t *testing.T) {
	r := setup(t)
	reviews := 0
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "I cannot do it here", nil }
	r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		reviews++
		return `{"ok":false,"issues":["everything is missing"]}`, nil
	}
	r.answer = func(d *Dialog) Reply { return pick(d.Questions[0].Options[0].Label) }
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon, Files: []string{"a.txt"}})
	r.e.Execute()
	if r.wait(); reviews != 0 || len(r.g.calls) != 1 {
		t.Fatalf("%d reviews, %d tries", reviews, len(r.g.calls))
	}
	// a task without files, such as a release, gets one review and no loop
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon})
	r.e.Execute()
	if r.wait(); reviews != 1 || len(r.g.calls) != 2 {
		t.Fatalf("%d reviews, %d tries", reviews, len(r.g.calls))
	}
}

func TestReviewsHaveAnEnd(t *testing.T) {
	r := setup(t)
	r.p.Config.Off = []agent.Worker{agent.Opus}
	r.e.Reload()
	n := 0
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		n++
		put(q.Dir, "a.txt", strings.Repeat("x", n))
		return "ok", nil
	}
	r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		return `{"ok":false,"issues":["still wrong"]}`, nil
	}
	r.answer = func(d *Dialog) Reply {
		for _, o := range d.Questions[0].Options {
			if o.Label == optMore {
				return pick(optMore)
			}
		}
		return pick(optStop)
	}
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon})
	r.e.Execute()
	if r.wait(); n != maxReviews {
		t.Fatalf("%d rounds although the user always chose to keep fixing", n)
	}
}

func TestBudgetAsks(t *testing.T) {
	defer func(n int) { budgetStep = n }(budgetStep)
	budgetStep = 3000 // the fake models use 1000 per step
	r := setup(t)
	r.c.f, r.g.f = worker, worker
	r.p.Config.Lanes = map[agent.Kind]int{agent.Claude: 1, agent.Gemini: 1}
	r.e.Reload()
	tasks := []project.Task{{ID: "T1", Title: "a", Agent: agent.Helium}, {ID: "T2", Title: "b", Agent: agent.Helium, Deps: []string{"T1"}}, {ID: "T3", Title: "c", Agent: agent.Helium, Deps: []string{"T2"}}}
	r.plan(tasks...)
	r.answer = func(d *Dialog) Reply { return pick(d.Questions[0].Options[0].Label) }
	r.e.Execute()
	if err := r.wait(); !errors.Is(err, context.Canceled) || r.calls() != 3 {
		t.Fatal(err, r.calls())
	}
	asked := 0
	r.answer = func(d *Dialog) Reply {
		if strings.Contains(d.Title, "tokens used") {
			asked++
			return pick(optGoOn)
		}
		return pick("Close")
	}
	r.e.Execute()
	if err := r.wait(); err != nil || asked != 1 {
		t.Fatal(err, asked, r.titles)
	}
}

func TestResearchStaysSmall(t *testing.T) {
	r := setup(t)
	lead := 0
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if strings.HasPrefix(q.Prompt, "Write the plan") {
			return `{"title":"N","summary":"s","tasks":[{"id":"T1","title":"a","agent":"neon","body":"b"}]}`, nil
		}
		if lead++; lead > 2 {
			return `{"understanding":"u","questions":[],"clear":true}`, nil
		}
		return `{"understanding":"u","questions":[{"text":"which colour?"}]}`, nil
	}
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		return `{"ok":true,"understanding":"g","findings":["short steps (https://vertexaisearch.cloud.google.com/grounding-api-redirect/AUZIYQ-x_y==): good"]}`, nil
	}
	r.answer = func(d *Dialog) Reply {
		if d.Planning {
			return pick("deep blue")
		}
		return pick("Keep it for later")
	}
	r.e.Plan("paint it")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	for i, q := range r.g.calls[:3] {
		if q.Session != "" {
			t.Error("an old research conversation was loaded again")
		}
		if i > 0 && (!strings.Contains(q.Prompt, "paint it") || !strings.Contains(q.Prompt, "deep blue") || !strings.Contains(q.Prompt, "short steps")) {
			t.Error("the new research does not know what is known:", q.Prompt)
		}
	}
	for _, q := range r.c.calls {
		if strings.Contains(q.Prompt, "AUZIYQ") {
			t.Fatal("a redirect address got to the lead")
		}
	}
}

func TestColdGeminiConversation(t *testing.T) {
	r := setup(t)
	r.e.mem.Chat[agent.Helium], r.e.mem.Size[agent.Helium] = "s", longGemini+1
	r.e.mem.Last[agent.Helium] = time.Now()
	if r.e.renew(agent.Helium); r.e.mem.Chat[agent.Helium] == "" {
		t.Error("dropped while warm")
	}
	r.e.mem.Last[agent.Helium] = time.Now().Add(-2 * coldGemini)
	if r.e.renew(agent.Helium); r.e.mem.Chat[agent.Helium] != "" {
		t.Error("a cold long conversation was kept")
	}
}
