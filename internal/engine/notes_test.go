package engine

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

func TestParseNote(t *testing.T) {
	d := t.TempDir()
	os.MkdirAll(filepath.Join(d, "src"), 0o755)
	put(d, "src/run.go", "x")
	put(filepath.Dir(d), "outside.go", "x")
	for line, want := range map[string]Note{
		"src/run.go · run() · starts the game":                           {File: "src/run.go", Place: "run()", Text: "starts the game"},
		"`src/run.go:12-40` · `run()` · a · b":                           {File: "src/run.go", Place: "run()", Text: "a · b"},
		"[run.go](file:///x/src/run.go) · run":                           {},
		"[src/run.go](file://" + d + "/src/run.go#L5) · starts the game": {File: "src/run.go", Text: "starts the game"},
		d + "/src/run.go · loop · turns":                                 {File: "src/run.go", Place: "loop", Text: "turns"},
		"../outside.go · x · y":                                          {},
		"src · x · y":                                                    {},
		"src/gone.go · x · y":                                            {},
		"src/run.go":                                                     {},
	} {
		n, ok := parseNote(d, line)
		if ok != (want.File != "") || ok && n != want {
			t.Errorf("%q: %+v %v", line, n, ok)
		}
	}
	if n, _ := parseNote(d, "src/run.go · x · "+strings.Repeat("ž", 2*noteText)); len([]rune(n.Text)) > noteText+1 {
		t.Error("a note without an end")
	}
}

// What one model learned about the code gets to the others and to itself in
// a new conversation, but not to the user.
func TestNotesAreHandedOver(t *testing.T) {
	r := setup(t)
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		put(q.Dir, "game.go", "v1")
		put(q.Dir, "menu.go", "v1")
		return "Done.\n@note: game.go · chase() · the officer waits, see TestChase\n", nil
	}
	r.c.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "ok", nil }
	chat := func(w agent.Worker) string {
		r.e.Chat([]agent.Worker{w}, "", "go")
		if err := r.wait(); err != nil {
			t.Fatal(err)
		}
		f := r.c
		if w.Kind() == agent.Gemini {
			f = r.g
		}
		return f.calls[len(f.calls)-1].Prompt
	}
	chat(agent.Neon)
	talk := r.e.Talk()
	if last := talk[len(talk)-1].Text; last != "Done." {
		t.Errorf("the note stayed in the answer: %q", last)
	}
	const note = "game.go · chase() · the officer waits, see TestChase [Neon"
	p := chat(agent.Sonnet)
	if !strings.Contains(p, note) || !strings.Contains(p, "menu.go · changed, no details") || strings.Contains(p, "(old:") {
		t.Errorf("sonnet got %q", p)
	}
	if p = chat(agent.Sonnet); strings.Contains(p, note) {
		t.Error("the same note was paid for twice")
	}
	r.g.f = r.c.f
	if p = chat(agent.Neon); strings.Contains(p, note) {
		t.Error("neon was told its own note in the same conversation")
	}
	// a new conversation, after the file changed
	put(r.p.Dir, "game.go", "v2")
	agents := r.e.Agents
	r.e = New(r.p, agents, r.e.emit)
	r.e.mem.Size[agent.Neon] = 2 * hugeSession
	if p = chat(agent.Neon); !strings.Contains(p, note) || !strings.Contains(p, "(old: the file has changed since") {
		t.Errorf("the new conversation got %q", p)
	}
	os.Remove(filepath.Join(r.p.Dir, "game.go"))
	if s := r.e.notesText(r.p.Dir, agent.Opus, time.Time{}, nil); strings.Contains(s, "game.go") {
		t.Error("a note about a deleted file")
	}
}

func TestTasksGetNotes(t *testing.T) {
	r := setup(t)
	r.g.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if !q.Edit {
			return `{"ok":true,"issues":[]}`, nil
		}
		if strings.Contains(q.Prompt, "Task T1:") {
			put(q.Dir, "a.go", "a")
			return "done\n@note: a.go · base() · everything starts here", nil
		}
		put(q.Dir, "b.go", "b")
		return "done", nil
	}
	r.c.f = worker
	r.answer = func(*Dialog) Reply { return pick("Close") }
	r.plan(project.Task{ID: "T1", Title: "one", Agent: agent.Neon, Files: []string{"a.go"}, Body: "x"},
		project.Task{ID: "T2", Title: "two", Agent: agent.Neon, Deps: []string{"T1"}, Files: []string{"b.go"}, Body: "x"})
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range r.g.calls {
		if c.Edit && strings.Contains(c.Prompt, "Task T2:") {
			found = strings.Contains(c.Prompt, "a.go · base() · everything starts here [Neon") && !strings.Contains(c.Prompt, "(old:") && strings.Contains(c.Prompt, "@note:")
		}
	}
	if !found {
		t.Error("the second task does not know what the first one left")
	}
}

func TestNotesDoNotGrow(t *testing.T) {
	var all []Note
	for i := range 3 * fileNotes {
		all = joinNotes(all, []Note{{File: "a", Place: strings.Repeat("p", i)}, {File: "b", Place: "same", Text: strings.Repeat("t", i)}})
	}
	n := map[string]int{}
	for _, x := range all {
		n[x.File]++
	}
	if n["a"] != fileNotes || n["b"] != 1 || all[len(all)-1].Text != strings.Repeat("t", 3*fileNotes-1) {
		t.Errorf("%v %+v", n, all)
	}
	r := setup(t)
	for i := range 100 {
		f := strings.Repeat("f", i+1)
		put(r.p.Dir, f, "x")
		r.e.notes = append(r.e.notes, Note{At: time.Now(), File: f, Text: strings.Repeat("x", noteText)})
	}
	if s := r.e.notesText(r.p.Dir, agent.Neon, time.Time{}, []string{"f"}); len(s) > shownText+200 || !strings.HasPrefix(strings.SplitN(s, "\n", 2)[1], "- f ·") {
		t.Errorf("%d characters, the file of the task is not first: %.200s", len(s), s)
	}
}

func TestAsksProgress(t *testing.T) {
	for _, s := range []string{"co neon dela tak dlouho?", "co neon dela tak dlouho", "hej co tam varis", "co děláš?", "jak se jim teď vede", "jak to jde?", "proč to trvá tak dlouho",
		"What is Neon doing?", "what are you doing", "how is it going", "why is it taking so long", "co delaji modely", "neon se zasekl", "is neon stuck?", "how far are you"} {
		if !AsksProgress(s) {
			t.Errorf("not recognized: %q", s)
		}
	}
	for _, s := range []string{"", "hej", "co dela funkce run", "co to dela", "jak to dela", "proc to dela", "oprav to", "do not push yet", "how does it work", "what does this do", "uz nic",
		"co dela neon spatne oprav to", "what is the plan", "zastav neona", "neon", "why"} {
		if AsksProgress(s) {
			t.Errorf("a real message taken for a question: %q", s)
		}
	}
}

// The app itself answers what a model is doing and nobody is interrupted.
func TestProgressCostsNothing(t *testing.T) {
	r := setup(t)
	if r.e.Answer("what is neon doing") {
		t.Fatal("answered while nobody works")
	}
	began, end := make(chan bool), make(chan bool)
	r.g.stream = func(ctx context.Context, q agent.Request, ev agent.OnEvent) {
		ev(agent.Event{Type: agent.EvToolStart, ToolID: "1", Detail: "Editing " + q.Dir + "/game.go"})
		put(q.Dir, "game.go", "x")
		began <- true
		<-end
		ev(agent.Event{Type: agent.EvToolEnd, ToolID: "1", OK: true})
		ev(agent.Event{Type: agent.EvTokens, Tokens: 215000, Wrote: 27000})
		began <- true
		<-end
	}
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) { return "ok", nil }
	r.e.Chat([]agent.Worker{agent.Neon}, "", "write it")
	last := func() string {
		if !r.e.Answer("co neon dělá tak dlouho?") {
			t.Fatal("not answered")
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.logs[len(r.logs)-1]
	}
	<-began
	if s := last(); !strings.Contains(s, "Neon · Chat with you") || !strings.Contains(s, "Now: Editing game.go, for") || !strings.Contains(s, "Changed since it started, 1: game.go") {
		t.Error(s)
	}
	end <- true
	<-began
	if s := last(); !strings.Contains(s, "thinking for") || !strings.Contains(s, "the last step was: Editing game.go") || !strings.Contains(s, "read 188k, wrote 27k") {
		t.Error(s)
	}
	end <- true
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if len(r.g.calls) != 1 || len(r.c.calls) != 0 {
		t.Error("the question reached a model")
	}
	for _, s := range r.e.Talk() {
		if strings.Contains(s.Text, "tak dlouho") {
			t.Error("the question is in the shared conversation")
		}
	}
}

// Joined commands save steps, but nobody can approve them by hand.
func TestStepsFollowPermissions(t *testing.T) {
	r := setup(t)
	for perm, want := range map[project.Permissions]string{project.PermAll: fewSteps, project.PermAsk: simpleCommands} {
		r.p.Config.Permissions = perm
		r.e.Reload()
		if s := r.e.about(agent.Neon); !strings.Contains(s, want) || strings.Contains(s, fewSteps) && strings.Contains(s, simpleCommands) {
			t.Errorf("%s: %s", perm, s)
		}
	}
}

// Every research starts a new conversation, so the next one, the critic of the
// plan and whoever does the work must know what the earlier ones found.
func TestResearchLeavesNotes(t *testing.T) {
	r := setup(t)
	put(r.p.Dir, "game.go", "v1")
	if err := r.p.CommitAll(context.Background(), "game"); err != nil {
		t.Fatal(err)
	}
	const note = "game.go · chase() · starts when the player moves [Helium"
	lead := 0
	r.c.f = func(_ context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		switch {
		case strings.HasPrefix(q.Prompt, "Write the plan"):
			return `{"title":"N","summary":"s","tasks":[{"id":"T1","title":"a","agent":"neon","files":["T1.txt"],"body":"b"}]}`, nil
		case strings.HasPrefix(q.Prompt, "You help the user"), strings.HasPrefix(q.Prompt, "The user's answers"):
			if lead++; lead > 2 {
				return `{"understanding":"u","questions":[],"clear":true}`, nil
			}
			return `{"understanding":"u","questions":[{"text":"which colour?"}]}`, nil
		}
		return worker(nil, q, p)
	}
	r.g.f = func(ctx context.Context, q agent.Request, p agent.OnPerm) (string, error) {
		if q.Edit {
			return worker(ctx, q, p)
		}
		return "I found the chase.\n@note: game.go · chase() · starts when the player moves\n" +
			`{"ok":true,"understanding":"g","findings":["f"]}`, nil
	}
	r.answer = func(d *Dialog) Reply {
		if d.Planning {
			return pick("blue")
		}
		return pick("Keep it for later")
	}
	r.e.Plan("paint it")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	for i, q := range r.g.calls {
		if !strings.Contains(q.Prompt, "before the JSON leave notes") {
			t.Errorf("call %d was not asked for notes", i)
		}
		if i > 0 && !strings.Contains(q.Prompt, note) {
			t.Errorf("call %d does not know what the first one found: %s", i, q.Prompt)
		}
	}
	if n := len(r.g.calls); n < 3 || !strings.HasPrefix(r.g.calls[n-1].Prompt, "Check your colleague's plan") {
		t.Fatal("no critic", n)
	}
	// the app was closed in between, the notes are for the work too
	r.g.calls = nil
	r.answer = func(*Dialog) Reply { return pick("Close") }
	r.e = New(r.p, r.e.Agents, r.e.emit)
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	if q := r.g.calls[0]; !q.Edit || !strings.Contains(q.Prompt, "game.go · chase() · starts when the player moves [") || strings.Contains(q.Prompt, "(old:") {
		t.Errorf("the task does not know it: %s", q.Prompt)
	}
}
