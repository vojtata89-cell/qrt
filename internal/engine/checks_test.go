package engine

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qrt/internal/agent"
	"qrt/internal/project"
)

func tool(ev agent.OnEvent, id, cmd, result string) {
	ev(agent.Event{Type: agent.EvToolStart, ToolID: id, Tool: "Bash", Detail: "Running", Sub: cmd})
	ev(agent.Event{Type: agent.EvToolEnd, ToolID: id, OK: true, Detail: result})
}

// The second review gets only the problems and the new changes, and nobody
// repeats tests that the app saw pass on the same code.
func TestSecondReviewIsShort(t *testing.T) {
	r := setup(t)
	os.MkdirAll(filepath.Join(r.p.Dir, "src"), 0o755)
	tries := 0
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) { return "I moved Joe", nil }
	r.g.stream = func(_ context.Context, q agent.Request, ev agent.OnEvent) {
		if !q.Edit {
			return
		}
		tries++
		put(q.Dir, "big.go", "package a\n\nfunc unchangedPart() {\n}\n"+strings.Repeat("\n// text", 30)+"\n\nfunc joe() int {\n\treturn "+strings.Repeat("1", tries)+"\n}\n")
		tool(ev, "1", "cargo test --release", "all 170 tests passed")
		tool(ev, "2", "cd /elsewhere && go test ./...", "all 3 packages passed")
		if tries == 1 { // the code changes after the tests, so they prove nothing
			put(q.Dir, "late.txt", "x")
		}
	}
	var reviews []string
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if !strings.HasPrefix(q.Prompt, "Review") {
			t.Error("unexpected", q.Prompt)
		}
		if reviews = append(reviews, q.Prompt); len(reviews) == 1 {
			return `{"ok":false,"issues":["big.go: Joe hides Claire"]}`, nil
		}
		return `{"ok":true}`, nil
	}
	r.plan(project.Task{ID: "T1", Title: "a", Body: "LONG BODY OF THE TASK", Agent: agent.Neon, Files: []string{"big.go"}})
	r.e.Execute()
	if err := r.wait(); err != nil || len(reviews) != 2 {
		t.Fatal(err, len(reviews), r.logs)
	}
	a, b := reviews[0], reviews[1]
	if !strings.Contains(a, "LONG BODY") || !strings.Contains(a, "about 80k tokens") || !strings.Contains(a, "has not seen the tests pass") || !strings.Contains(a, "big.go") {
		t.Error("the first review:", a)
	}
	for _, want := range []string{"Joe hides Claire", "I moved Joe", "+\treturn 11", "cargo test --release · all 170 tests passed", "do not run them again", `{"ok":true`} {
		if !strings.Contains(b, want) {
			t.Errorf("the second review misses %q", want)
		}
	}
	for _, no := range []string{"LONG BODY", "package a", "elsewhere", "Notes of the team", " code show "} {
		if strings.Contains(b, no) {
			t.Errorf("the second review has %q", no)
		}
	}
	if len(b) > 5000 {
		t.Error("the second review is long", len(b))
	}
}

// The final check knows about the tests too when the code stayed the same.
func TestFinalCheckIsShort(t *testing.T) {
	r := setup(t)
	r.g.f = worker
	r.g.stream = func(_ context.Context, q agent.Request, ev agent.OnEvent) {
		if strings.Contains(q.Prompt, "Task T2:") {
			put(q.Dir, "T2.txt", "T2")
			tool(ev, "1", "go test ./...", "all 5 packages passed")
		}
	}
	var final string
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if strings.HasPrefix(q.Prompt, "All tasks") {
			final = q.Prompt
		}
		return `{"ok":true,"report":"works"}`, nil
	}
	r.answer = func(*Dialog) Reply { return pick("Close") }
	r.plan(project.Task{ID: "T1", Title: "first", Body: "BODY ONE", Agent: agent.Neon}, project.Task{ID: "T2", Title: "second", Body: "BODY TWO", Agent: agent.Neon, Deps: []string{"T1"}})
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(final, "go test ./... · all 5 packages passed") || !strings.Contains(final, "- T2 (neon): second") || strings.Contains(final, "BODY") {
		t.Error(final)
	}
}

// A review that keeps reading is stopped and has to answer.
func TestReviewHasALimit(t *testing.T) {
	for _, stubborn := range []bool{false, true} {
		r := setup(t)
		r.g.f = worker
		r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return `{"ok":true}`, nil }
		r.c.stream = func(ctx context.Context, q agent.Request, ev agent.OnEvent) {
			if q.Session != "" && !stubborn {
				ev(agent.Event{Type: agent.EvTokens, Tokens: 90_000}) // an answer is never cut
				return
			}
			for i, n := range []int{50_000, 79_000, 95_000, 120_000} {
				if ctx.Err() != nil {
					return
				}
				ev(agent.Event{Type: agent.EvTokens, Tokens: n})
				if ctx.Err() == nil && i == 3 {
					t.Error("it went on over the limit")
				}
				ev(agent.Event{Type: agent.EvToolStart, ToolID: "x", Detail: "Reading"})
			}
		}
		r.answer = func(d *Dialog) Reply { return pick(optAccept) }
		r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Neon})
		r.e.Execute()
		if err := r.wait(); err != nil || r.read("T1.txt") != "T1" {
			t.Fatal(err, r.logs)
		}
		if n := len(r.c.calls); n != 2 || r.c.calls[1].Session != "cut" || !strings.Contains(r.c.calls[1].Prompt, "Answer now") {
			t.Errorf("stubborn %v: %d calls %+v", stubborn, n, r.c.calls)
		}
		if asked := len(r.titles) > 0; asked != stubborn {
			t.Errorf("stubborn %v: the user was asked %v", stubborn, r.titles)
		}
	}
}

func TestSnapshotMatchesCommit(t *testing.T) {
	r := setup(t)
	ctx := t.Context()
	w, err := r.p.NewWorktree(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Remove()
	put(w.Dir, "a.txt", "a")
	s := project.Snapshot(ctx, w.Dir)
	if st, _ := project.Git(ctx, w.Dir, "status", "--porcelain"); !strings.Contains(st, "?? a.txt") {
		t.Error("the snapshot changed the index:", st)
	}
	if ok, err := w.Commit(ctx, "a"); !ok || err != nil || s == "" || w.Tree(ctx) != s {
		t.Error(ok, err, s, w.Tree(ctx))
	}
	put(w.Dir, "a.txt", "b")
	if project.Snapshot(ctx, w.Dir) == s {
		t.Error("a change was not noticed")
	}
}

func TestModelsGetTheMap(t *testing.T) {
	r := setup(t)
	if s := r.e.codeText(r.p.Dir, "", nil, true); strings.Contains(s, " code ") {
		t.Error("a project without code has a map", s)
	}
	put(r.p.Dir, "tutorial.rs", "fn tutorial_post() {\n    a();\n}\nfn other() {}\n")
	r.p.CommitAll(t.Context(), "code")
	r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return `{"ok":true}`, nil }
	r.g.f = worker
	r.plan(project.Task{ID: "T1", Title: "a", Body: "Fix tutorial_post", Agent: agent.Neon, Files: []string{"tutorial.rs"}})
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{codeBin + " code show NAME", "tutorial.rs:1-3 tutorial_post", "other 4"} {
		if !strings.Contains(r.g.calls[0].Prompt, want) {
			t.Errorf("missing %q", want)
		}
	}
	if !strings.Contains(r.e.about(agent.Neon), "tutorial.rs, 5 lines") {
		t.Error("the conversation does not know the map")
	}
}

// The commands of the map only read, so nobody is asked about them, but
// nothing else may hide behind them.
func TestOnlyLooks(t *testing.T) {
	for cmd, want := range map[string]bool{
		" code show a b.rs:c d.js:1-20": true, ` code find "fn a(" 'x y'`: true, " code map src/": true,
		"": false, " code show a; rm -rf x": false, " code show a && rm x": false, " code find \"$(rm x)\"": false, " code find `rm x`": false,
		" code show a > b": false, " code show a\nrm x": false, " /etc": false, " code find \"a\\\" ; rm": false, " code show a | sh": false,
		" code show $(rm)": false, " code show $HOME": true,
	} {
		if got := onlyLooks(codeBin + cmd); got != want {
			t.Errorf("%q: %v", cmd, got)
		}
	}
	if onlyLooks("rm code show a") {
		t.Error("another program passed")
	}
}

// The whole way as a model takes it: the real program in a real project.
func TestCodeCommand(t *testing.T) {
	r := setup(t)
	bin := filepath.Join(t.TempDir(), "qrt")
	if out, err := exec.Command("go", "build", "-o", bin, "../..").CombinedOutput(); err != nil {
		t.Skip("cannot build here: " + string(out))
	}
	os.MkdirAll(filepath.Join(r.p.Dir, "src"), 0o755)
	put(r.p.Dir, "src/a.py", "def one():\n    return 1\n\ndef two(): pass\n")
	c := exec.Command(bin, "code", "show", "one")
	c.Dir = filepath.Join(r.p.Dir, "src")
	if out, err := c.Output(); err != nil || string(out) != "== src/a.py:1-2 one\ndef one():\n    return 1\n" {
		t.Errorf("%v %q", err, out)
	}
}
