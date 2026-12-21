package project

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"qrt/internal/agent"
)

func TestPlanRoundTrip(t *testing.T) {
	in := Plan{Title: "Thing", Summary: "summary\n## heading", Tasks: []Task{
		{ID: "T1", Title: "base", Agent: agent.Opus, Files: []string{"a.go"}, Body: "text\n- point: x"},
		{ID: "T2", Title: "rest", Agent: agent.Neon, Role: "tester", Deps: []string{"T1"}, Done: true, Body: "- bullet: first"}}}
	out, err := ParsePlan(in.Markdown())
	if err != nil {
		t.Fatal(err)
	}
	in.Summary = "summary\n### heading"
	if !reflect.DeepEqual(in, out) {
		t.Fatalf("\n%+v\n%+v", in, out)
	}
}

func TestPlanErrors(t *testing.T) {
	for _, s := range []string{
		"# x\n",
		"# x\n## T1: a\n- agent: nobody\n",
		"# x\n## T1: a\n- agent: claude\n- depends on: T9\n",
		"# x\n## T1: a\n- agent: claude\n- depends on: T2\n## T2: b\n- agent: gemini\n- depends on: T1\n",
		"# x\n## T1: a\n- agent: claude\n## T1: b\n- agent: claude\n",
	} {
		if _, err := ParsePlan(s); err == nil {
			t.Errorf("passed: %q", s)
		}
	}
}

func TestAllowed(t *testing.T) {
	c := Config{Permissions: PermEdit, Allow: []string{"go test", "make && ls"}}
	for cmd, want := range map[string]bool{
		"go test ./...": true, "go test": true, "make && ls": true, "go tester": false,
		"go test; rm -rf x": false, "go test $(rm x)": false, "go test\nrm x": false, "rm x": false, "go test > /etc/x": false,
		"ls -la && python3 --version 2>&1 || true": true, "go test ./... 2>&1 | tail -5": true, "git status --short": true,
		"ls; rm x": false, "git diff --output=x": false, "cat a > b": false, "cat a 2>/dev/null": true, "ls & rm x": false,
		"echo a\nrm x": false, "git push": false,
		`find . -name "*.py"`: true, "find . -delete": false, `find . "-delete"`: false, `git diff --out"put=x"`: false,
		`grep "a" x; rm y`: false, `"rm" x`: false, "cat a 2>/dev/null; ls": true, "ls >/dev/null&rm x": false, "ls 2>&1|tail": true, "./x --version": false, "cat a 2>/dev/nullx": false, "": false,
	} {
		if c.Allowed(cmd) != want {
			t.Errorf("%q: expected %v", cmd, want)
		}
	}
}

func TestSimilar(t *testing.T) {
	c := Config{Permissions: PermEdit}
	for cmd, want := range map[string]string{
		"python3 -m unittest -v 2>&1 | tail -3": "python3 -m unittest", "go test ./...": "go test", "npm run build": "npm run build",
		"python3 cli.py 1 C": "python3 cli.py", "python3 -c x": "", "python3 -B a.py x": "python3 -B a.py", "python3 -B -c x": "", "python3 -B": "", `python3 -c "import x"`: "", "python3 -W error -m unittest -v": "python3 -W error -m unittest", "rm -r a": "", "bash x.sh": "", "go test $(x)": "", "make": "",
	} {
		if got := strings.Join(c.Similar(cmd), "+"); got != want {
			t.Errorf("%q: %q", cmd, got)
		}
	}
	c.Permissions = PermAsk
	if c.Allowed("ls") {
		t.Error("ask mode allowed ls")
	}
}

func TestJunkNotCommitted(t *testing.T) {
	p := env(t)
	ctx := context.Background()
	w, _ := p.NewWorktree(ctx, "t")
	write(t, w.Dir, "a.py", "x")
	write(t, w.Dir, "__pycache__/a.pyc", "x")
	w.Commit(ctx, "a")
	s, _ := Git(ctx, w.Dir, "ls-tree", "-r", "--name-only", "HEAD")
	if s != "a.py\n" {
		t.Fatal(s)
	}
}

// env separates settings, cache and git from the real user.
func env(t *testing.T) *Project {
	t.Helper()
	d := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(d, "cfg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(d, "cache"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(d, "gitconfig"))
	os.WriteFile(filepath.Join(d, "gitconfig"), []byte("[user]\nname=T\nemail=t@t\n[init]\ndefaultBranch=main\n"), 0o600)
	p, err := Create(filepath.Join(d, "proj"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

func write(t *testing.T, dir, name, s string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755)
	if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(dir, name string) string {
	b, _ := os.ReadFile(filepath.Join(dir, name))
	return string(b)
}

func TestWorktreeConflict(t *testing.T) {
	p := env(t)
	ctx := context.Background()
	write(t, p.Dir, "a.txt", "start\n")
	if err := p.CommitAll(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	w1, err := p.NewWorktree(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	w2, _ := p.NewWorktree(ctx, "t2")
	write(t, w1.Dir, "a.txt", "one\n")
	write(t, w1.Dir, ".qrt/plan.md", "forged")
	write(t, w2.Dir, "a.txt", "two\n")
	for _, w := range []*Worktree{w1, w2} {
		if ok, err := w.Commit(ctx, "change"); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
	if f, err := w1.Update(ctx); len(f) != 0 || err != nil {
		t.Fatal(f, err)
	}
	if err := w1.Land(ctx); err != nil {
		t.Fatal(err)
	}
	if read(p.Dir, ".qrt/plan.md") != "" {
		t.Fatal("an agent changed .qrt")
	}
	f, err := w2.Update(ctx)
	if err != nil || len(f) != 1 || f[0] != "a.txt" {
		t.Fatal(f, err)
	}
	if w2.Resolved(ctx, f) == nil {
		t.Fatal("an unresolved conflict passed")
	}
	write(t, w2.Dir, "a.txt", "one and two\n")
	if err := w2.Resolved(ctx, f); err != nil {
		t.Fatal(err)
	}
	if ok, err := w2.Commit(ctx, "second"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := w2.Land(ctx); err != nil {
		t.Fatal(err)
	}
	if read(p.Dir, "a.txt") != "one and two\n" {
		t.Fatal(read(p.Dir, "a.txt"))
	}
	log, _ := Git(ctx, p.Dir, "log", "--merges", "--oneline")
	if log != "" {
		t.Fatal("history is not linear: " + log)
	}
	b, err := w2.Keep("T2")
	if err != nil || b != "qrt/T2-1" {
		t.Fatal(b, err)
	}
	w1.Remove()
	w2.Remove()
	if l, _ := Git(ctx, p.Dir, "worktree", "list"); strings.Count(l, "\n") != 1 {
		t.Fatal(l)
	}
}

func TestLandKeepsUserFiles(t *testing.T) {
	p := env(t)
	ctx := context.Background()
	w, _ := p.NewWorktree(ctx, "t")
	write(t, w.Dir, "n.txt", "agent")
	w.Commit(ctx, "n")
	write(t, p.Dir, "n.txt", "mine")
	if w.Land(ctx) == nil || read(p.Dir, "n.txt") != "mine" {
		t.Fatal("overwrote the user's file")
	}
}

func TestLockAndDocs(t *testing.T) {
	p := env(t)
	if _, err := Open(p.Dir); err == nil {
		t.Fatal("the project opened twice")
	}
	if _, err := p.CreateDoc("roles", "../x", "a"); err == nil {
		t.Fatal("a path passed as a name")
	}
	if _, err := p.CreateDoc("roles", "tester", "Look for bugs."); err != nil {
		t.Fatal(err)
	}
	if _, err := p.CreateDoc("roles", "tester", "other"); err == nil {
		t.Fatal("the role was overwritten")
	}
	r, ok := p.Role("tester")
	if !ok || r.Body != "Look for bugs." {
		t.Fatalf("%+v", r)
	}
}

// Plans and settings written by the first, Czech version still open.
func TestOldCzechFiles(t *testing.T) {
	pl, err := ParsePlan("# x\n## T1: a\n- agent: claude\n- stav: hotovo\n## T2: b\n- agent: gemini\n- závisí: T1\n- soubory: a.go\n")
	if err != nil || !pl.Tasks[0].Done || pl.Tasks[0].Agent != agent.Sonnet || pl.Tasks[1].Deps[0] != "T1" || pl.Tasks[1].Files[0] != "a.go" {
		t.Fatalf("%+v %v", pl, err)
	}
	p := env(t)
	for old, want := range map[Permissions]Permissions{"ptat": PermAsk, "upravovat": PermEdit, "vse": PermAll} {
		p.Config.Permissions, p.Config.Lead = old, "claude"
		p.fix()
		if p.Config.Permissions != want || p.Config.Lead != agent.Opus {
			t.Errorf("%s became %s", old, p.Config.Permissions)
		}
	}
}

// A project from the first version, with the old data folder, still opens.
func TestOldDataFolder(t *testing.T) {
	p := env(t)
	write(t, p.Dir, ".qrt/plan.md", "# x\n## T1: a\n- agent: sonnet\n")
	p.Close()
	if err := os.Rename(filepath.Join(p.Dir, ".qrt"), filepath.Join(p.Dir, ".bridge")); err != nil {
		t.Fatal(err)
	}
	q, err := Open(p.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err := q.LoadPlan(); err != nil || read(q.Dir, ".bridge/plan.md") != "" {
		t.Fatal("the old folder was not moved", err)
	}
}

func TestOldEffort(t *testing.T) {
	p := env(t)
	write(t, filepath.Dir(p.configPath()), filepath.Base(p.configPath()), `{"effort":"high","lead":"opus"}`)
	p.Close()
	q, err := Open(p.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if q.Config.Efforts[agent.Opus] != "high" || q.Config.Efforts[agent.Sonnet] != "high" {
		t.Fatalf("%+v", q.Config)
	}
}

// The numbers of agents that used to be the default become automatic, chosen
// ones stay.
func TestOldLanes(t *testing.T) {
	for saved, auto := range map[string]bool{`"lanes":{"claude":1,"gemini":2}`: true, `"lanes":{"claude":2,"gemini":3}`: false,
		`"lanes":{"claude":1,"gemini":2},"lanesSet":true`: false} {
		p := env(t)
		write(t, filepath.Dir(p.configPath()), filepath.Base(p.configPath()), "{"+saved+"}")
		p.Close()
		q, err := Open(p.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if q.Config.Auto() != auto {
			t.Errorf("%s: %+v", saved, q.Config.Lanes)
		}
		q.Close()
	}
}

// Projects saved with the alias move to the exact version, a model the user
// picked stays.
func TestOldAliases(t *testing.T) {
	for saved, want := range map[string]string{"opus": agent.DefaultModels[agent.Opus], "claude-opus-5-5": "claude-opus-5-5"} {
		p := env(t)
		write(t, filepath.Dir(p.configPath()), filepath.Base(p.configPath()), `{"team":{"opus":"`+saved+`","sonnet":"sonnet"}}`)
		p.Close()
		q, err := Open(p.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if q.Config.Team[agent.Opus] != want || q.Config.Team[agent.Sonnet] != agent.DefaultModels[agent.Sonnet] {
			t.Errorf("%s: %+v", saved, q.Config.Team)
		}
		q.Close()
	}
}

// The chosen permissions apply to projects opened for the first time, never
// to those that have their own.
func TestDefaultPermissions(t *testing.T) {
	p := env(t)
	p.Config.Permissions = PermAsk
	if err := p.Save(); err != nil {
		t.Fatal(err)
	}
	p.Close()
	if err := SaveDefault(PermAll); err != nil {
		t.Fatal(err)
	}
	old, err := Open(p.Dir)
	if err != nil || old.Config.Permissions != PermAsk {
		t.Fatal(err, old.Config.Permissions)
	}
	old.Close()
	fresh, err := Create(p.Dir + "-new")
	if err != nil || fresh.Config.Permissions != PermAll || fresh.Config.Team[agent.Opus] == "" {
		t.Fatal(err, fresh.Config)
	}
	fresh.Close()
}

func TestTempIsCleaned(t *testing.T) {
	p := env(t)
	write(t, p.TempDir(), "old/shot.png", "x")
	write(t, p.TempDir(), "new.txt", "x")
	past := time.Now().Add(-48 * time.Hour)
	os.Chtimes(filepath.Join(p.TempDir(), "old"), past, past)
	p.Close()
	q, err := Open(p.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if read(q.TempDir(), "old/shot.png") != "" || read(q.TempDir(), "new.txt") != "x" {
		t.Error("old temporary files must go, new ones stay")
	}
}

// A command on the second line must not hide behind a removed redirect, and
// allowing one exact command must not allow longer ones.
func TestRulesDoNotWiden(t *testing.T) {
	c := Config{Permissions: PermEdit, Allow: []string{Exactly("rm build"), Exactly("a; b"), "go test"}}
	for cmd, want := range map[string]bool{
		"echo hi\n>/dev/null rm -rf x": false, "echo hi >/dev/null": true,
		"rm build": true, " rm build ": true, "ls && rm build": true, "a; b": true,
		"rm build ../other": false, "rm builds": false, "go test ./...": true,
	} {
		if c.Allowed(cmd) != want {
			t.Errorf("%q allowed: %v", cmd, !want)
		}
	}
}

func TestOverlaps(t *testing.T) {
	for _, x := range []struct {
		a, b string
		want bool
	}{{"./a.go", "a.go", true}, {"src/", "src/a.go", true}, {"src/*.go", "src/a.go", true}, {".", "a.go", true}, {"src/a.go", "src/ab.go", false}, {"src/*.go", "web/a.js", false}} {
		if got := (Task{Files: []string{x.a}}).Overlaps(Task{Files: []string{x.b}}); got != x.want {
			t.Errorf("%s and %s: %v", x.a, x.b, got)
		}
	}
}

// Work an agent took back stays away, and the user's own look of diffs does
// not break moving changes.
func TestWorktreeTakesBack(t *testing.T) {
	p, ctx := env(t), context.Background()
	Git(ctx, p.Dir, "config", "color.ui", "always")
	Git(ctx, p.Dir, "config", "diff.noprefix", "true")
	w, err := p.NewWorktree(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Remove()
	write(t, w.Dir, "bad.txt", "bad")
	if ok, err := w.Commit(ctx, "1"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	os.Remove(filepath.Join(w.Dir, "bad.txt"))
	if ok, err := w.Commit(ctx, "2"); ok || err != nil {
		t.Fatal(ok, err)
	}
	if w.Reset(ctx); read(w.Dir, "bad.txt") != "" {
		t.Error("removed work came back")
	}
	write(t, w.Dir, "good.txt", "good\n")
	if ok, err := w.Commit(ctx, "3"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if err := w.Apply(ctx); err != nil || read(p.Dir, "good.txt") != "good\n" {
		t.Error("the change did not arrive", err)
	}
}
