package ui

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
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
		case "alt+left":
			m.Code, m.Mod = tea.KeyLeft, tea.ModAlt
		case "alt+right":
			m.Code, m.Mod = tea.KeyRight, tea.ModAlt
		case "alt+c", "alt+o":
			m.Code, m.Mod = rune(k[4]), tea.ModAlt
		case "ctrl+y":
			m.Code, m.Mod = 'y', tea.ModCtrl
		case "up":
			m.Code = tea.KeyUp
		case "alt+up":
			m.Code, m.Mod = tea.KeyUp, tea.ModAlt
		case "alt+2":
			m.Code, m.Mod = '2', tea.ModAlt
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
	a.Update(tea.MouseClickMsg{X: 5, Y: 6, Button: tea.MouseLeft})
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
	press(a, "/swarm auto", "enter")
	if !a.p.Config.Auto() {
		t.Fatal(a.p.Config.Lanes)
	}
	press(a, "/swarm claude 2 gemini 3", "enter")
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
	if !strings.Contains(screen(a), agent.DefaultModels[agent.Opus]+" · max") {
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

// /model opus offers 5.6 and 5.5 first, so switching is one or two keys.
func TestSwitchOpus(t *testing.T) {
	a := app(t)
	a.models[agent.Claude] = []string{"default", "opus", "sonnet", "claude-opus-5-5"}
	press(a, "/model opus", "enter", "down", "enter")
	if m := a.p.Config.Team[agent.Opus]; m != "claude-opus-5-5" {
		t.Fatal(m)
	}
	press(a, "/model opus", "enter", "enter")
	if m := a.p.Config.Team[agent.Opus]; m != "claude-opus-5-6" {
		t.Fatal(m)
	}
}

// /images opens the gallery, or one picture by its number.
func TestImagesCommand(t *testing.T) {
	a := app(t)
	var opened []string
	old := openFile
	openFile = func(p string) error { opened = append(opened, filepath.Base(p)); return nil }
	defer func() { openFile = old }()
	if _, ok := a.submit("/images"); ok {
		t.Error("an empty gallery opened")
	}
	dir := a.p.StatePath("images")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "images.json"), []byte(`[{"n":1,"from":"Opus","caption":"menu","file":"1.png"}]`), 0o600)
	for _, x := range []string{"/images", "/images 1"} {
		cmd, ok := a.submit(x)
		if !ok || cmd == nil {
			t.Fatal(x)
		}
		cmd()
	}
	if strings.Join(opened, " ") != "index.html 1.png" {
		t.Error(opened)
	}
}

// Pictures stand side by side in the updates, the terminal gets each once for
// every size, and a click opens the right one.
func TestPicturesInUpdates(t *testing.T) {
	old, oldOpen := graphics, openFile
	defer func() { graphics, openFile = old, oldOpen }()
	graphics = true
	opened := ""
	openFile = func(p string) error { opened = filepath.Base(p); return nil }
	a := app(t)
	a.Update(tea.WindowSizeMsg{Width: 190, Height: 50})
	dir := a.p.StatePath("images")
	os.MkdirAll(dir, 0o700)
	var b bytes.Buffer
	png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 192, 108)))
	index := ""
	for i := 1; i <= 4; i++ {
		os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.png", i)), b.Bytes(), 0o600)
		index += fmt.Sprintf(`,{"n":%d,"from":"Opus","caption":"look %d","file":"%d.png"}`, i, i, i)
	}
	os.WriteFile(filepath.Join(dir, "images.json"), []byte("["+index[1:]+"]"), 0o600)
	a.apply(engine.LogMsg{From: "Opus", To: "You", Text: "pictures, /images shows them side by side:\n- 1 look 1\n- 2 look 2\n- 3 look 3\n- 4 look 4"})
	if a.sendPictures() != "" {
		t.Error("pictures went out before the screen was on")
	}
	a.Update(tickMsg(time.Now()))
	if len(a.sent) != 4 || a.sendPictures() != "" {
		t.Errorf("sent %v", a.sent)
	}
	exact(t, a, "pictures")
	a.View()
	row, last := -1, 0
	for y, l := range a.screen {
		if isPicture(l) {
			row, last = y, last+1
		}
	}
	if x, y := find(t, a, "4 look 4"); y != row+1 || a.pictureAt(x, row) == "" || last < 5 {
		t.Fatalf("captions on %d, pictures end on %d, %d lines", y, row, last)
	} else {
		a.Update(tea.MouseClickMsg{X: x + 3, Y: row, Button: tea.MouseLeft})
		if _, cmd := a.Update(tea.MouseReleaseMsg{X: x + 3, Y: row, Button: tea.MouseLeft}); cmd != nil {
			cmd()
		}
		if opened != "4.png" {
			t.Errorf("a click opened %q", opened)
		}
	}
	a.Update(tea.WindowSizeMsg{Width: 100, Height: 50})
	exact(t, a, "narrow pictures")
	if s := a.sent[1]; s != "c=64,r=18" {
		t.Errorf("size after the change is %s", s)
	}
	graphics = false
	a.Update(tea.WindowSizeMsg{Width: 101, Height: 50})
	if s := screen(a); strings.Contains(s, "\U0010EEEE") || !strings.Contains(s, "- 4 look 4") {
		t.Error("a terminal without pictures does not list them")
	}
}

// find returns where a text is on the screen.
func find(t *testing.T, a *App, s string) (x, y int) {
	t.Helper()
	a.View()
	for y, l := range a.screen {
		p := ansi.Strip(l)
		if i := strings.Index(p, s); i >= 0 {
			return ansi.StringWidth(p[:i]), y
		}
	}
	t.Fatalf("%q is not on the screen", s)
	return
}

func mouse(x, y int) tea.Mouse { return tea.Mouse{X: x, Y: y, Button: tea.MouseLeft} }

func TestMouseSelectionCopies(t *testing.T) {
	a := app(t)
	for range 40 {
		a.feed.add(&entry{from: "Neon", text: "filler"})
	}
	a.feed.add(&entry{from: "Opus", text: "Hello selectable world\nsecond line"})
	x, y := find(t, a, "Hello")
	a.Update(tea.MouseClickMsg(mouse(x, y)))
	a.Update(tea.MouseMotionMsg(mouse(x+4, y)))
	// a message that comes during the drag must not move the text away
	a.feed.add(&entry{from: "Neon", text: "new message"})
	a.View()
	if got := a.sel.text(); got != "Hello" {
		t.Errorf("selected %q", got)
	}
	// several lines without the indentation, the time and the name
	a.Update(tea.MouseMotionMsg(mouse(x+5, y+1)))
	if got := a.sel.text(); got != "Hello selectable world\nsecond" {
		t.Errorf("selected %q", got)
	}
	n := len(a.feed.entries)
	_, cmd := a.Update(tea.MouseReleaseMsg(mouse(x+5, y+1)))
	if cmd == nil || a.sel.on || len(a.feed.entries) != n || !strings.Contains(screen(a), "copied 29 characters") {
		t.Error("the release did not copy, or left a note in the updates")
	}
	// esc drops only the selection
	a.input.SetValue("my draft")
	x, y = find(t, a, "selectable")
	a.Update(tea.MouseClickMsg(mouse(x, y)))
	a.Update(tea.MouseMotionMsg(mouse(x+3, y)))
	press(a, "esc")
	if a.sel.on || a.input.Value() != "my draft" {
		t.Error("esc did more than drop the selection")
	}
}

func TestKeyboardCopy(t *testing.T) {
	a := app(t)
	a.feed.add(&entry{from: "Opus", text: "first"})
	a.feed.add(&entry{from: "Neon", text: "second"})
	a.note("a note of the app")
	press(a, "alt+c")
	if a.feed.mark == nil || a.feed.mark.text != "second" {
		t.Fatal("the last message is not chosen")
	}
	exact(t, a, "copying")
	press(a, "up", "enter")
	if a.feed.mark != nil || !strings.Contains(screen(a), "copied 5 characters") {
		t.Error("enter did not copy the first message")
	}
	press(a, "ctrl+y")
	if !strings.Contains(screen(a), "copied 6 characters") {
		t.Error("ctrl+y did not copy the last message of a model")
	}
}

// It is visible who writes to whom, live and after a restart.
func TestMessagesBetweenModels(t *testing.T) {
	a := app(t)
	a.feed.write("sonnet-1", agent.Sonnet, "", "I will ask.\n@helium: are you there?\n**@opus:** and you?")
	a.feed.close("sonnet-1")
	a.feed.write("helium-1", agent.Helium, "Sonnet", "Yes.")
	a.feed.close("helium-1")
	for _, x := range []string{"Sonnet → Helium   are you there?", "Sonnet → Opus     and you?", "Helium → Sonnet   Yes."} {
		if !strings.Contains(screen(a), x) {
			t.Errorf("missing %q in\n%s", x, screen(a))
		}
	}
	a.feed = feed{}
	a.feed.restore([]engine.Said{{From: "You", To: "Sonnet", Text: "hi"}, {From: "Sonnet", To: "You", Text: "hello"}})
	if !strings.Contains(screen(a), "You → Sonnet") || !strings.Contains(screen(a), "hello") {
		t.Error("the old conversation is not shown")
	}
}

func TestMarkdown(t *testing.T) {
	a := app(t)
	a.feed.add(&entry{from: "Opus", text: "## Title\n**bold " + strings.Repeat("long ", 30) + "end** and `code`\n```go\nx := 1\n```\n2 ** 3 stays"})
	s := screen(a)
	if strings.Contains(s, "##") || strings.Contains(s, "```") || strings.Contains(s, "`code`") || !strings.Contains(s, "x := 1") || !strings.Contains(s, "2 ** 3 stays") {
		t.Error(s)
	}
	exact(t, a, "markdown")
}

func TestStatus(t *testing.T) {
	a := app(t)
	press(a, "alt+o")
	if !strings.Contains(screen(a), "no plan yet") {
		t.Error("no hint without a plan")
	}
	a.p.SavePlan(project.Plan{Title: "Shop", Summary: "s", Tasks: []project.Task{
		{ID: "T1", Title: "base", Agent: agent.Neon, Done: true}, {ID: "T2", Title: strings.Repeat("long name ", 20), Agent: agent.Sonnet, Deps: []string{"T1"}},
		{ID: "T3", Title: "end", Agent: agent.Helium, Deps: []string{"T2"}}}})
	for _, x := range []string{"Shop · 1 of 3 done", "✓ T1 base", "ready to start", "after T2", "7 days"} {
		if !strings.Contains(screen(a), x) {
			t.Errorf("missing %q in\n%s", x, screen(a))
		}
	}
	for _, w := range []int{60, 80, 133} {
		for _, h := range []int{16, 24, 50} {
			a.Update(tea.WindowSizeMsg{Width: w, Height: h})
			exact(t, a, "status")
			if !strings.Contains(screen(a), "ctrl+c quit") {
				t.Errorf("no way out in the footer at %d", w)
			}
		}
	}
	a.input.SetValue("draft")
	press(a, "esc")
	if a.status || a.input.Value() != "draft" {
		t.Error("esc did not close just the overview")
	}
}

func TestKeyboardNavigation(t *testing.T) {
	a := app(t)
	n := len(a.lanes)
	a.focus = 0
	press(a, "alt+right")
	if a.focus != 1 {
		t.Error("alt+right does not move to the next column")
	}
	press(a, "alt+left", "alt+left")
	if a.focus != n-1 {
		t.Error("alt+left does not wrap around")
	}
	press(a, "alt+2")
	if a.focus != 1 {
		t.Error("alt+2 does not pick the second column")
	}
	press(a, "alt+up")
	if a.lanes[a.focus].scroll == 0 {
		t.Error("alt+up does not scroll the column")
	}
}

func TestNestedListIndent(t *testing.T) {
	e := &entry{from: "Opus", text: "- list\n  - " + strings.Repeat("word ", 30)}
	ls := e.render(80, 20)
	if len(ls) < 3 || !strings.HasPrefix(ansi.Strip(ls[2]), strings.Repeat(" ", feedText+4)+"word") {
		t.Errorf("%q", ls)
	}
}

// A longer message grows upwards, enter sends it and alt+enter adds a line.
func TestMessageOnMoreLines(t *testing.T) {
	a := app(t)
	a.history = []string{"earlier"}
	press(a, "first")
	a.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt})
	press(a, "second")
	if a.input.Value() != "first\nsecond" {
		t.Fatalf("%q", a.input.Value())
	}
	exact(t, a, "two lines")
	if s := ansi.Strip(strings.Join(a.render(), "\n")); !strings.Contains(s, "› first") || !strings.Contains(s, "\n   second") {
		t.Error(s)
	}
	press(a, "up", "x") // the first up moves inside the message
	if a.input.Value() == "earlier" || !strings.Contains(a.input.Value(), "x") {
		t.Errorf("up left the message: %q", a.input.Value())
	}
	press(a, "up", "up")
	if a.input.Value() != "earlier" {
		t.Errorf("up from the first line: %q", a.input.Value())
	}
	for _, w := range []int{60, 100, 220} {
		for _, h := range []int{16, 24, 55} {
			a.Update(tea.WindowSizeMsg{Width: w, Height: h})
			a.input.SetValue(strings.Repeat("long text 漢字 ", 90) + "\n\nend")
			exact(t, a, "a long message")
			a.input.SetValue("")
			exact(t, a, "an empty one")
		}
	}
	a.Update(tea.PasteMsg{Content: "a\nb"})
	if a.input.Value() != "a\nb" {
		t.Errorf("pasted %q", a.input.Value())
	}
}

func TestColumnTellsWhatIsNext(t *testing.T) {
	a := app(t)
	a.apply(engine.QueueMsg{Next: map[agent.Worker]string{agent.Neon: "Next: T3 Tutorial, waits for T1"}})
	exact(t, a, "queue")
	if s := ansi.Strip(strings.Join(a.render(), "\n")); !strings.Contains(s, "Next: T3 Tutorial") {
		t.Error(s)
	}
	a.apply(engine.JobDoneMsg{})
	if s := ansi.Strip(strings.Join(a.render(), "\n")); strings.Contains(s, "Next: T3") {
		t.Error("the queue stayed after the work ended")
	}
	a.apply(engine.LaneMsg{ID: "neon-1", Kind: agent.Gemini, Who: agent.Neon, Model: "m", Status: engine.Working})
	a.apply(engine.AgentMsg{Lane: "neon-1", Who: agent.Neon, Event: agent.Event{Type: agent.EvTokens, Tokens: 203000, Wrote: 41000}})
	a.zoom, a.focus = true, 1
	if s := ansi.Strip(strings.Join(a.render(), "\n")); !strings.Contains(s, "read 162k · wrote 41k") {
		t.Error(s)
	}
	// long thinking shows how long it takes, a pause without any sign of life warns
	l := a.lane("neon-1")
	l.quiet = time.Now().Add(-5 * time.Minute)
	if s := ansi.Strip(strings.Join(a.render(), "\n")); !strings.Contains(s, "Thinking · 05:0") || strings.Contains(s, "Quiet") {
		t.Error(s)
	}
	quiet := l.quiet
	a.apply(engine.AgentMsg{Lane: "neon-1", Who: agent.Neon, Event: agent.Event{Type: agent.EvThink}})
	if l.quiet != quiet || time.Since(l.heard) > time.Second {
		t.Error("thinking must count as a sign of life and not as a step")
	}
	l.heard = time.Now().Add(-12 * time.Minute)
	if s := ansi.Strip(strings.Join(a.render(), "\n")); !strings.Contains(s, "Quiet for 12 minutes") {
		t.Error(s)
	}
}

func TestNewerVersionIsAnnounced(t *testing.T) {
	a := app(t)
	n := len(a.feed.entries)
	a.Update(tickMsg(time.Now()))
	if len(a.feed.entries) != n {
		t.Fatal("announced without a reason")
	}
	a.exe = a.exe.Add(-time.Hour)
	a.Update(tickMsg(time.Now()))
	a.Update(tickMsg(time.Now()))
	if len(a.feed.entries) != n+1 || !strings.Contains(a.feed.entries[n].text, "newer qrt") {
		t.Error("a newer version must be announced exactly once")
	}
}

// When a plan belongs to another project, the app opens it by itself.
func TestSwitchGoesOnThere(t *testing.T) {
	a := app(t)
	p, err := project.Create(filepath.Join(filepath.Dir(a.p.Dir), "game"))
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	a.apply(engine.SwitchMsg{Dir: p.Dir, Execute: true})
	if a.apply(engine.JobDoneMsg{}); a.next == nil {
		t.Fatal("the switch was forgotten")
	}
	a.Update(open(p.Dir)())
	defer func() { <-a.e.Stop(); a.p.Close() }()
	if a.p.Dir != p.Dir || a.next != nil {
		t.Fatal("the other project is not open", a.p.Dir)
	}
	// a stopped job goes nowhere
	a.apply(engine.SwitchMsg{Dir: p.Dir})
	if a.apply(engine.JobDoneMsg{Err: context.Canceled}); a.next != nil {
		t.Fatal("a stopped job still switches")
	}
}

// Notes for colleagues are not for the user.
func TestNotesAreHidden(t *testing.T) {
	a := app(t)
	a.apply(engine.LaneMsg{ID: "neon-1", Kind: agent.Gemini, Who: agent.Neon, Status: engine.Working})
	a.apply(engine.AgentMsg{Lane: "neon-1", Who: agent.Neon, Event: agent.Event{Type: agent.EvText, Text: "All done.\n@note: main.go · run · starts it\n@opus: have a look\n"}})
	a.apply(engine.LaneMsg{ID: "neon-1", Kind: agent.Gemini, Who: agent.Neon, Status: engine.Done})
	s := screen(a)
	if strings.Contains(s, "starts it") || !strings.Contains(s, "All done.") || !strings.Contains(s, "have a look") {
		t.Error(s)
	}
}
