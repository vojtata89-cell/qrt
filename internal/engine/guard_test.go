package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

func TestLoops(t *testing.T) {
	var count, table strings.Builder
	for i := range 400 {
		fmt.Fprintf(&count, "%d. item number %d is fine\n", i, i)
		fmt.Fprintf(&table, "| test_%d | ok | %d ms |\n", i%7, i)
	}
	for name, c := range map[string]struct {
		s    string
		want bool
	}{
		"short piece": {"Findings: " + strings.Repeat("6RtkB-wcRWLgaSRkfmpY", 120), true},
		"paragraph":   {strings.Repeat("I will check the server again and then the tests, one after another, to be sure. ", 30), true},
		"numbers":     {count.String(), false},
		"table":       {table.String(), false},
		"a line":      {"text\n" + strings.Repeat("-", 200), false},
	} {
		if loops(c.s) != c.want {
			t.Errorf("%s: loops = %v", name, !c.want)
		}
	}
	var e echo
	stuck := false
	for range 400 {
		stuck = stuck || e.add("6RtkB-wcRWLgaSRkfmpY")
	}
	if !stuck {
		t.Error("a loop arriving in pieces was missed")
	}
}

// babble repeats itself until it is stopped, in the first n runs.
func babble(n int) func(context.Context, agent.Request, agent.OnEvent) {
	return func(ctx context.Context, _ agent.Request, ev agent.OnEvent) {
		if n--; n < 0 {
			return
		}
		for ctx.Err() == nil {
			ev(agent.Event{Type: agent.EvText, Text: "again and again "})
		}
	}
}

func TestStuckModelStartsAgain(t *testing.T) {
	r := setup(t)
	r.c.f, r.g.f = worker, worker
	r.g.stream = babble(1)
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon})
	r.e.Execute()
	if err := r.wait(); err != nil || r.read("T1.txt") != "T1" {
		t.Fatal(err, r.logs)
	}
	if len(r.g.calls) != 2 || !strings.Contains(r.g.calls[1].Prompt, "already started") || r.g.calls[1].Session != "" {
		t.Errorf("the second try: %+v", r.g.calls)
	}
	// the chat begins again with a clean conversation, a second loop is an error
	r.g.calls, r.g.stream = nil, babble(1)
	r.e.Chat([]agent.Worker{agent.Helium}, "", "hello")
	if err := r.wait(); err != nil || len(r.g.calls) != 2 || r.g.calls[1].Session != "" || !strings.Contains(r.g.calls[1].Prompt, "You are Helium") {
		t.Errorf("chat: %v %d calls", err, len(r.g.calls))
	}
	r.g.stream = babble(5)
	r.e.Chat([]agent.Worker{agent.Helium}, "", "hello")
	var s stuckError
	if err := r.wait(); !errors.As(err, &s) {
		t.Errorf("an endless loop ended with %v", err)
	}
}

func TestSilentModelIsStopped(t *testing.T) {
	oldStall, oldTick := stallAfter, guardTick
	stallAfter, guardTick = 80*time.Millisecond, 10*time.Millisecond
	defer func() { stallAfter, guardTick = oldStall, oldTick }()
	ctx, stop := context.WithCancelCause(context.Background())
	g := newGuard(ctx, stop)
	g.event(agent.Event{Type: agent.EvToolStart, ToolID: "1"}) // a long test run is not silence
	time.Sleep(200 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("stopped while a step was running")
	}
	g.event(agent.Event{Type: agent.EvToolEnd, ToolID: "1"})
	g.ask(1) // neither is waiting for the user
	time.Sleep(200 * time.Millisecond)
	if ctx.Err() != nil {
		t.Fatal("stopped while the user was asked")
	}
	g.ask(-1)
	time.Sleep(300 * time.Millisecond)
	var s stuckError
	if !errors.As(context.Cause(ctx), &s) {
		t.Fatal("a silent model was not stopped")
	}
}

func TestInterrupt(t *testing.T) {
	r := setup(t)
	if _, ok := r.e.Interrupt(agent.Neon, "stop"); ok {
		t.Fatal("interrupted while nothing runs")
	}
	began, first := make(chan bool, 1), true
	r.g.stream = func(ctx context.Context, _ agent.Request, ev agent.OnEvent) {
		if first {
			first = false
			ev(agent.Event{Type: agent.EvSession, Text: "cut"})
			began <- true
			<-ctx.Done()
		}
	}
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "fine", nil }
	r.e.Chat([]agent.Worker{agent.Neon}, "", "push it")
	<-began
	// Opus is not working, so whoever works gets the message
	r.g.polite = true
	if w, ok := r.e.Interrupt(agent.Opus, "do not push"); !ok || w != agent.Neon {
		t.Fatal(w, ok)
	}
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if n := len(r.g.calls); n != 2 || r.g.calls[1].Session != "cut" || !strings.Contains(r.g.calls[1].Prompt, "do not push") {
		t.Fatalf("%+v", r.g.calls)
	}
	if !strings.Contains(strings.Join(r.logs, "\n"), "You>Neon: do not push") {
		t.Error(r.logs)
	}
}

// Even an app that got killed leaves the conversation to go on with.
func TestInterruptedChatGoesOn(t *testing.T) {
	r := setup(t)
	began := make(chan bool, 1)
	r.g.stream = func(ctx context.Context, _ agent.Request, ev agent.OnEvent) {
		ev(agent.Event{Type: agent.EvSession, Text: "early"})
		began <- true
		<-ctx.Done()
	}
	r.e.Chat([]agent.Worker{agent.Neon}, "", "write it")
	<-began
	r.g.polite = true
	b, _ := os.ReadFile(r.p.StatePath("state.json")) // as it is at the moment of a kill
	<-r.e.Stop()
	r.wait()
	if !r.e.mem.Open[agent.Neon] {
		t.Error("a stopped turn counts as finished")
	}
	os.WriteFile(r.p.StatePath("state.json"), b, 0o600)
	r.e = New(r.p, r.e.Agents, r.e.emit)
	r.g.calls, r.g.stream = nil, nil
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "ok", nil }
	for range 2 {
		r.e.Chat([]agent.Worker{agent.Neon}, "", "go on")
		r.wait()
	}
	if c := r.g.calls; c[0].Session != "early" || !strings.Contains(c[0].Prompt, "was interrupted") || strings.Contains(c[0].Prompt, "You are Neon") {
		t.Errorf("after a kill: %+v", c[0])
	}
	if strings.Contains(r.g.calls[1].Prompt, "was interrupted") {
		t.Error("a finished turn still counts as interrupted")
	}
}

func TestLongConversationIsRenewed(t *testing.T) {
	r := setup(t)
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "the plan is blue", nil }
	say := func() agent.Request {
		r.e.Chat([]agent.Worker{agent.Neon}, "", "next")
		if err := r.wait(); err != nil {
			t.Fatal(err)
		}
		return r.g.calls[len(r.g.calls)-1]
	}
	r.g.length = hugeSession - 1
	say()
	r.g.length = hugeSession + 1
	if q := say(); q.Session != "s" {
		t.Error("a bearable conversation was dropped")
	}
	r.g.length = longSession + 1
	if q := say(); q.Session != "" || !strings.Contains(q.Prompt, "You are Neon") || !strings.Contains(q.Prompt, "the plan is blue") {
		t.Errorf("after a long conversation: %q %q", q.Session, q.Prompt)
	}
	if q := say(); q.Session != "s" {
		t.Error("dropped although it is still warm")
	}
	r.e.mem.Last[agent.Neon] = time.Now().Add(-2 * coldAfter)
	if q := say(); q.Session != "" {
		t.Error("a long cold conversation was loaded again")
	}
	delete(r.e.mem.Size, agent.Neon) // from an older version
	if q := say(); q.Session != "" {
		t.Error("a conversation of unknown length was kept")
	}
}

func TestPlanningGoesOn(t *testing.T) {
	r := setup(t)
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if strings.Contains(q.Prompt, "Write the plan of work") {
			return `{"title":"N","summary":"s","tasks":[{"id":"T1","title":"a","agent":"neon","body":"b"}]}`, nil
		}
		return `{"understanding":"u","questions":[{"text":"which colour?"}]}`, nil
	}
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		return `{"ok":true,"issues":[],"understanding":"g","findings":["found a library"],"questions":[]}`, nil
	}
	if r.e.Plan("") == nil {
		t.Fatal("planned nothing")
	}
	n := 0
	r.answer = func(*Dialog) Reply {
		if n++; n == 2 {
			r.e.Stop()
			return Reply{Action: "stopped"}
		}
		return pick("deep blue")
	}
	r.e.Plan("paint it")
	r.wait()
	if r.e.Unfinished() != "paint it" {
		t.Fatal("the planning was forgotten", r.logs)
	}
	r.e = New(r.p, r.e.Agents, r.e.emit)
	r.c.calls = nil
	r.answer = func(d *Dialog) Reply {
		if d.Planning {
			return Reply{Action: "plan"}
		}
		return pick("Keep it for later")
	}
	r.e.Plan("")
	if err := r.wait(); err != nil {
		t.Fatal(err, r.logs)
	}
	for _, x := range []string{"paint it", "deep blue", "found a library", "after round 1"} {
		if !strings.Contains(r.c.calls[0].Prompt, x) {
			t.Errorf("the lead does not know %q", x)
		}
	}
	if pl, err := r.p.LoadPlan(); err != nil || pl.Title != "N" || r.e.Unfinished() != "" {
		t.Error(err, r.e.Unfinished())
	}
}

func TestUnfinishedTaskGoesOn(t *testing.T) {
	r := setup(t)
	began := make(chan bool, 1)
	r.c.f = worker
	r.g.f = func(ctx context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		put(q.Dir, "half.txt", "half")
		began <- true
		<-ctx.Done()
		return "", ctx.Err()
	}
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon})
	r.e.Execute()
	<-began
	<-r.e.Stop()
	r.wait()
	r.e = New(r.p, r.e.Agents, r.e.emit)
	had := ""
	r.g.f = func(ctx context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		b, _ := os.ReadFile(q.Dir + "/half.txt")
		had = string(b) + q.Prompt
		return worker(ctx, q, p)
	}
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err, r.logs)
	}
	if !strings.HasPrefix(had, "half") || !strings.Contains(had, "already started") || r.read("half.txt") != "half" || r.read("T1.txt") != "T1" {
		t.Errorf("the work did not go on: %q", had)
	}
	if out, _ := project.Git(context.Background(), r.p.Dir, "branch", "--list", "qrt/*"); strings.TrimSpace(out) != "" {
		t.Errorf("branches left: %s", out)
	}
}

func TestChatFinishesTask(t *testing.T) {
	r := setup(t)
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon}, project.Task{ID: "T2", Title: "b", Agent: agent.Neon, Deps: []string{"T1"}})
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		return "All works.\n@plan: T1 done\n**@plan: T9 done**", nil
	}
	r.e.Chat([]agent.Worker{agent.Neon}, "", "do T1")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	pl, _ := r.p.LoadPlan()
	if !pl.Tasks[0].Done || pl.Tasks[1].Done {
		t.Errorf("%+v", pl.Tasks)
	}
	if talk := r.e.Talk(); talk[len(talk)-1].Text != "All works." {
		t.Errorf("%q", talk[len(talk)-1].Text)
	}
}

func TestQueueTellsWhy(t *testing.T) {
	r := setup(t)
	pl := project.Plan{Tasks: []project.Task{
		{ID: "T1", Title: "a", Agent: agent.Helium, Files: []string{"web"}},
		{ID: "T2", Title: "b", Agent: agent.Neon, Deps: []string{"T1"}},
		{ID: "T3", Title: "c", Agent: agent.Sonnet, Files: []string{"web/x.js"}}}}
	q := r.e.queued(pl, map[string]string{"T1": "running"}, map[string]project.Task{"T1": pl.Tasks[0]})
	if q[agent.Neon] != "Next: T2 b, waits for T1" || !strings.Contains(q[agent.Sonnet], "waits for T1, it changes the same files") || q[agent.Helium] != "" {
		t.Errorf("%q", q)
	}
}
