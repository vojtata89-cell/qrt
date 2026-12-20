package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"qrt/internal/agent"
	"qrt/internal/engine"
	"qrt/internal/project"
)

func app(t *testing.T) *App {
	d := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(d, "cfg"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(d, "cache"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(d, "gitconfig"))
	os.WriteFile(filepath.Join(d, "gitconfig"), []byte("[user]\nname=T\nemail=t@t\n"), 0o600)
	p, err := project.Create(filepath.Join(d, "proj"))
	if err != nil {
		t.Fatal(err)
	}
	a := NewApp(nil, func(any) {}, "")
	a.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	a.Update(openedMsg{p: p})
	t.Cleanup(p.Close)
	return a
}

func press(a *App, keys ...string) {
	a.shownAt = time.Time{}
	for _, k := range keys {
		m := tea.KeyPressMsg{}
		switch k {
		case "enter":
			m.Code = tea.KeyEnter
		case "down":
			m.Code = tea.KeyDown
		case "esc":
			m.Code = tea.KeyEscape
		case "tab":
			m.Code = tea.KeyTab
		case "right":
			m.Code = tea.KeyRight
		case "space":
			m.Code, m.Text = tea.KeySpace, " "
		case "ctrl+e":
			m.Code, m.Mod = 'e', tea.ModCtrl
		default:
			for _, r := range k {
				a.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
			}
			continue
		}
		a.Update(m)
		a.shownAt = time.Time{}
	}
}

func exact(t *testing.T, a *App, what string) {
	t.Helper()
	ls := a.render()
	if a.w < 60 || a.h < 16 {
		return
	}
	if len(ls) != a.h {
		t.Fatalf("%s %dx%d: %d lines", what, a.w, a.h, len(ls))
	}
	for i, l := range ls {
		if n := ansi.StringWidth(l); n != a.w {
			t.Fatalf("%s %dx%d: line %d has width %d: %q", what, a.w, a.h, i, n, ansi.Strip(l))
		}
	}
}

// The screen must fit to the character in every window size.
func TestLayoutSizes(t *testing.T) {
	a := app(t)
	long := strings.Repeat("long text 漢字 👩‍💻 ", 40)
	for _, extra := range []int{0, 1, 3} {
		for i := 1; i <= 1+extra; i++ {
			for _, w := range []agent.Worker{agent.Opus, agent.Neon} {
				id := fmt.Sprintf("%s-%d", w, i)
				a.apply(engine.LaneMsg{ID: id, Kind: w.Kind(), Who: w, Role: "tester", Model: "gemini-4-neon-high", Task: long, Status: engine.Working})
				a.apply(engine.AgentMsg{Lane: id, Who: w, Event: agent.Event{Type: agent.EvToolStart, ToolID: "1", Detail: long, Sub: long}})
				a.apply(engine.AgentMsg{Lane: id, Who: w, Event: agent.Event{Type: agent.EvToolEnd, ToolID: "1", Detail: long}})
				a.apply(engine.AgentMsg{Lane: id, Who: w, Event: agent.Event{Type: agent.EvText, Text: long + "\n- " + long}})
				a.apply(engine.AgentMsg{Lane: id, Who: w, Event: agent.Event{Type: agent.EvTokens, Tokens: 123456}})
			}
		}
		a.addLog(engine.LogMsg{From: "Sonnet", To: "Helium", Text: long})
		d := &engine.Dialog{Title: "Questions", Body: strings.Repeat(long+"\n", 9), Planning: true}
		for i := 0; i < 3; i++ {
			q := engine.Question{Text: long, Custom: true, Multi: i == 1}
			for j := 0; j < 4; j++ {
				q.Options = append(q.Options, engine.Option{Label: fmt.Sprint("option ", j, long), Desc: long})
			}
			d.Questions = append(d.Questions, q)
		}
		for _, w := range []int{60, 79, 80, 100, 107, 133, 220} {
			for _, h := range []int{16, 20, 24, 30, 55} {
				a.Update(tea.WindowSizeMsg{Width: w, Height: h})
				a.input.SetValue("")
				exact(t, a, "base")
				a.scroll(5)
				exact(t, a, "scrolled")
				a.feed.scroll = 0
				a.input.SetValue("/")
				exact(t, a, "suggestions")
				a.zoom = true
				exact(t, a, "enlarged")
				a.zoom = false
				a.push(newDialog(d, nil))
				for k := 0; k < 5; k++ {
					exact(t, a, "dialog")
					if !strings.Contains(strings.Join(a.dialogs[0].view(a.w, max(9, a.h*6/10)), "\n"), "›") {
						t.Fatalf("the selected option is not visible (%dx%d, %d)", w, h, k)
					}
					press(a, "down")
				}
				a.dialogs = nil
			}
		}
	}
}

func screen(a *App) string { return ansi.Strip(strings.Join(a.render(), "\n")) }

// Steps belong to the column of the model, everything it says to the updates.
func TestColumnsAndUpdates(t *testing.T) {
	a := app(t)
	a.Update(tea.WindowSizeMsg{Width: 140, Height: 40})
	if len(a.lanes) != 4 || a.lanes[a.focus].Who != agent.Sonnet {
		t.Fatalf("columns %d, focus %d", len(a.lanes), a.focus)
	}
	st := engine.LaneMsg{ID: "neon-1", Kind: agent.Gemini, Who: agent.Neon, Model: "m", Task: "T1 Parser", Status: engine.Working}
	a.apply(st)
	ev := func(e agent.Event) { a.apply(engine.AgentMsg{Lane: "neon-1", Who: agent.Neon, Event: e}) }
	if !strings.Contains(screen(a), "Thinking") {
		t.Fatal("a working model without a step should be thinking")
	}
	ev(agent.Event{Type: agent.EvText, Text: "First "})
	ev(agent.Event{Type: agent.EvText, Text: "update."})
	ev(agent.Event{Type: agent.EvToolStart, ToolID: "1", Detail: "Running tests", Sub: "pytest -q"})
	ev(agent.Event{Type: agent.EvText, Text: "\n"})
	ev(agent.Event{Type: agent.EvText, Text: "Second update."})
	ev(agent.Event{Type: agent.EvToolEnd, ToolID: "1", OK: true, Detail: "all 19 tests passed"})
	s := screen(a)
	top, bottom, _ := strings.Cut(s, "UPDATES")
	for _, x := range []string{"T1 Parser", "✓ Running tests", "pytest -q", "all 19 tests passed"} {
		if !strings.Contains(top, x) {
			t.Errorf("the column misses %q\n%s", x, s)
		}
	}
	for _, x := range []string{"First update.", "Second update."} {
		if !strings.Contains(bottom, x) || strings.Contains(top, x) {
			t.Errorf("%q is not only in the updates\n%s", x, s)
		}
	}
	if len(a.feed.entries) < 2 || a.feed.entries[len(a.feed.entries)-2].text != "First update." {
		t.Error("messages are not separate")
	}
	st.ID = "neon-2"
	a.apply(st)
	if len(a.lanes) != 5 || a.lanes[2].ID != "neon-2" || a.lanes[a.focus].Who != agent.Sonnet {
		t.Fatal("the second Neon column is in the wrong place")
	}
	// the wheel scrolls what is under the mouse
	a.render()
	a.Update(tea.MouseWheelMsg{X: 5, Y: a.h - 6, Button: tea.MouseWheelUp})
	if a.feed.scroll == 0 {
		t.Error("the wheel did not scroll the updates")
	}
	a.Update(tea.MouseClickMsg{X: 5, Y: 6})
	if a.lanes[a.focus].Who != agent.Opus {
		t.Error("a click did not select the column")
	}
}

func TestQuestionAnswers(t *testing.T) {
	a := app(t)
	var got engine.Reply
	opts := options("A", "B")
	a.push(newDialog(&engine.Dialog{Planning: true, Questions: []engine.Question{
		{Text: "1", Options: opts, Custom: true}, {Text: "2", Options: opts, Multi: true}, {Text: "3", Options: opts, Custom: true}}},
		func(r engine.Reply) tea.Cmd { got = r; return nil }))
	press(a, "down", "enter", "space", "down", "space", "enter", "down", "down", "something else", "enter")
	if fmt.Sprint(got.Answers) != "[[B] [A B] [something else]]" || got.Action != "" {
		t.Fatalf("%+v", got)
	}
	a.push(newDialog(&engine.Dialog{Planning: true, Questions: []engine.Question{{Options: opts, Custom: true}}},
		func(r engine.Reply) tea.Cmd { got = r; return nil }))
	press(a, "esc")
	if len(a.dialogs) != 1 {
		t.Fatal("one esc threw the planning away")
	}
	press(a, "down", "ctrl+e")
	if got.Action != "execute" || len(a.dialogs) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestFreshDialogIgnoresEnter(t *testing.T) {
	a := app(t)
	a.push(newDialog(&engine.Dialog{Questions: []engine.Question{{Options: options("Allow")}}}, nil))
	a.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if len(a.dialogs) != 1 {
		t.Fatal("a typed enter confirmed a fresh dialog")
	}
}

func TestCommands(t *testing.T) {
	a := app(t)
	press(a, "/swarm claude 2 gemini 3", "enter")
	if a.p.Config.Lanes[agent.Claude] != 2 || a.p.Config.Lanes[agent.Gemini] != 3 {
		t.Fatal(a.p.Config.Lanes)
	}
	press(a, "/model opus claude-opus-5", "enter", "/orchestrator gemini", "enter", "/effort opus high", "enter", "/allow go test", "enter")
	p := a.p
	if p.Config.Team[agent.Opus] != "claude-opus-5" || p.Config.Lead != agent.Neon || p.Config.Efforts[agent.Opus] != "high" || !p.Config.Allowed("go test ./...") {
		t.Fatalf("%+v", p.Config)
	}
	press(a, "/permissions", "enter", "enter")
	if p.Config.Permissions != project.PermAsk {
		t.Fatal(p.Config.Permissions)
	}
	p.Close()
	q, err := project.Open(p.Dir)
	if err != nil || q.Config.Lead != agent.Neon || q.Config.Permissions != project.PermAsk || q.Config.Lanes[agent.Gemini] != 3 {
		t.Fatalf("settings were not saved: %v", err)
	}
	q.Close()
	press(a, "/command checks Run the tests $ARGS", "enter", "/role tester Look for bugs.", "enter")
	if len(a.p.Commands()) != 1 || len(a.p.Roles()) != 1 {
		t.Fatal("the role or command was not created")
	}
	press(a, "/nothing", "enter")
	if !a.feed.entries[len(a.feed.entries)-1].bad || a.input.Value() != "/nothing" {
		t.Fatal("an unknown command reported no error")
	}
}

func TestTeamCommand(t *testing.T) {
	a := app(t)
	press(a, "/team opus neon", "enter")
	if len(a.lanes) != 2 || a.lanes[0].Who != agent.Opus || a.lanes[1].Who != agent.Neon {
		t.Fatalf("%d columns", len(a.lanes))
	}
	exact(t, a, "two columns")
	press(a, "@helium hello", "enter")
	if !a.feed.entries[len(a.feed.entries)-1].bad {
		t.Error("a message went to a model off the team")
	}
	a.input.Reset()
	press(a, "/team neon", "enter")
	if a.p.Config.Lead != agent.Neon || len(a.lanes) != 1 {
		t.Fatal(a.p.Config.Lead)
	}
	exact(t, a, "one column")
	// the dialog starts from the current team
	press(a, "/team", "enter", "space", "enter")
	if m := a.p.Config.Members(); len(m) != 2 || m[0] != agent.Opus || m[1] != agent.Neon {
		t.Fatal(m)
	}
	press(a, "/team all", "enter")
	if len(a.lanes) != 4 {
		t.Fatalf("%d columns", len(a.lanes))
	}
}

func TestEffortPerModel(t *testing.T) {
	a := app(t)
	a.models[agent.Gemini] = []string{"gemini-helium-medium", "gemini-helium-high", "gemini-4-neon-high", "gemini-4-neon-xhigh", "gemini-pro-orchestrator"}
	press(a, "/effort opus max", "enter", "/effort helium medium", "enter")
	c := &a.p.Config
	if c.Efforts[agent.Opus] != "max" || c.Efforts[agent.Sonnet] != "" || c.Team[agent.Helium] != "gemini-helium-medium" {
		t.Fatalf("%+v", c)
	}
	if !strings.Contains(screen(a), "opus · max") {
		t.Error("the column does not show the level")
	}
	// a level the model does not have
	press(a, "/effort helium xhigh", "enter")
	if c.Level(agent.Helium) != "medium" || !a.feed.entries[len(a.feed.entries)-1].bad {
		t.Error("an unknown level was accepted")
	}
	a.input.Reset()
	// the dialog: member, then its levels starting from the current one
	press(a, "/effort", "enter", "down", "enter")
	if len(a.dialogs) != 1 || !strings.Contains(a.dialogs[0].d.Title, "Neon") {
		t.Fatal("no choice of levels for Neon")
	}
	press(a, "down", "enter")
	if c.Team[agent.Neon] != "gemini-4-neon-xhigh" {
		t.Fatal(c.Team[agent.Neon])
	}
	press(a, "/effort opus default", "enter", "/model neon gemini-pro-orchestrator", "enter", "/effort neon high", "enter")
	if c.Level(agent.Opus) != "default" || c.Team[agent.Neon] != "gemini-pro-orchestrator" {
		t.Fatalf("%+v", c)
	}
}
