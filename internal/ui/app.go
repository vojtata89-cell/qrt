// Package ui is the terminal screen of the app.
package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"qrt/internal/agent"
	"qrt/internal/engine"
	"qrt/internal/project"
)

type (
	// BatchMsg carries events collected over a short moment.
	BatchMsg  []any
	tickMsg   time.Time
	modelsMsg struct {
		kind agent.Kind
		list []string
	}
	limitsErrMsg struct {
		kind agent.Kind
		err  error
	}
	openedMsg struct {
		p   *project.Project
		err error
	}
	editedMsg  struct{ err error }
	stoppedMsg struct{}
	// CloseMsg ends the app as /quit does, for example when the terminal window closes.
	CloseMsg struct{}
)

type App struct {
	agents map[agent.Kind]agent.Agent
	emit   func(any)
	start  string // folder to open after the start

	p      *project.Project
	e      *engine.Engine
	w, h   int
	now    time.Time
	lanes  []*lane
	focus  int
	cells  []cell
	zoom   bool
	feed   feed
	limits map[agent.Kind]agent.Limits
	models map[agent.Kind][]string
	phase  string
	since  time.Time
	paused bool

	dialogs  []*dialog
	shownAt  time.Time
	input    textarea.Model
	history  []string
	histPos  int
	suggest  int
	quitting bool
	quitAt   time.Time
	usageAt  time.Time
	sel      selection
	screen   []string // the last drawn screen
	feedAt   int      // where the updates are on the screen
	feedH    int
	flash    string
	flashAt  time.Time
	status   bool // the overview of the plan is open
	statusAt int
	exe      time.Time // when this version was installed
	oldTold  bool
	next     *engine.SwitchMsg // where to go on once the job ends
	drawn    bool
	sent     map[int]string // sizes of pictures the terminal already has
	Notes    []string       // shown after the start, such as a missing app
}

// maxInput is how many lines of the message being written are visible.
const maxInput = 6

// newMessage is the field for messages. Enter sends, alt+enter starts a new line.
func newMessage() textarea.Model {
	in := textarea.New()
	st := textarea.DefaultDarkStyles()
	for _, s := range []*textarea.StyleState{&st.Focused, &st.Blurred} {
		s.Base, s.CursorLine, s.EndOfBuffer = lipgloss.NewStyle(), lipgloss.NewStyle(), lipgloss.NewStyle()
		s.Text, s.Placeholder, s.Prompt = fg, dim, blue
	}
	st.Cursor.Color = lipgloss.Color("#6f98ee")
	in.SetStyles(st)
	in.ShowLineNumbers = false
	in.SetPromptFunc(2, func(p textarea.PromptInfo) string {
		if p.LineNumber == 0 {
			return "› "
		}
		return "  "
	})
	in.DynamicHeight, in.MinHeight, in.MaxHeight = true, 1, maxInput
	in.MaxContentHeight = 500
	in.CharLimit = 0
	in.KeyMap.InsertNewline.SetKeys("alt+enter", "shift+enter", "ctrl+j")
	in.Focus()
	return in
}

func newInput() textinput.Model {
	in := textinput.New()
	st := textinput.DefaultDarkStyles()
	st.Focused.Text, st.Blurred.Text = fg, fg
	st.Focused.Placeholder, st.Blurred.Placeholder = dim, dim
	st.Focused.Prompt, st.Blurred.Prompt = blue, dim
	st.Cursor.Color = lipgloss.Color("#6f98ee")
	in.SetStyles(st)
	return in
}

// NewApp prepares the screen. start is a project folder or an empty text.
func NewApp(agents map[agent.Kind]agent.Agent, emit func(any), start string) *App {
	return &App{agents: agents, emit: emit, start: start, input: newMessage(), now: time.Now(), exe: exeTime(),
		limits: map[agent.Kind]agent.Limits{}, models: map[agent.Kind][]string{}}
}

func (a *App) startNotes() {
	for _, n := range a.Notes {
		a.addLog(engine.LogMsg{From: "qrt", Text: n, Bad: true})
	}
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (a *App) Init() tea.Cmd {
	a.startNotes()
	cmds := []tea.Cmd{tick(), textarea.Blink, a.refreshLimits()}
	for k, ag := range a.agents {
		cmds = append(cmds, func() tea.Msg {
			l, _ := ag.Models(context.Background())
			return modelsMsg{k, l}
		})
	}
	if a.start != "" {
		cmds = append(cmds, open(a.start))
	}
	return tea.Batch(cmds...)
}

func (a *App) refreshLimits() tea.Cmd {
	a.usageAt = time.Now()
	var cmds []tea.Cmd
	for k, ag := range a.agents {
		cmds = append(cmds, func() tea.Msg {
			l, err := ag.Limits(context.Background())
			if err != nil {
				return limitsErrMsg{k, err}
			}
			return engine.LimitsMsg{Kind: k, Limits: l}
		})
	}
	return tea.Batch(cmds...)
}

func open(dir string) tea.Cmd {
	return func() tea.Msg {
		p, err := project.Open(dir)
		return openedMsg{p, err}
	}
}

// nextDir is the folder a switch leads to, or nothing.
func nextDir(s *engine.SwitchMsg) string {
	if s == nil {
		return ""
	}
	return s.Dir
}

func (a *App) note(format string, args ...any) {
	a.addLog(engine.LogMsg{From: "qrt", Text: fmt.Sprintf(format, args...)})
}

func (a *App) fail(err error) {
	if err != nil {
		a.addLog(engine.LogMsg{From: "qrt", Text: err.Error(), Bad: true})
	}
}

func (a *App) addLog(m engine.LogMsg) {
	a.feed.log(m)
	if a.e != nil {
		e := a.feed.entries[len(a.feed.entries)-1]
		e.pics = a.e.Pictures(e.text)
	}
}

func (a *App) busy() bool { return a.e != nil && a.e.Busy() }

// setLanes puts one column per model on the screen and refreshes idle ones.
func (a *App) setLanes() {
	var out []*lane
	for _, w := range a.p.Config.Members() {
		id := string(w) + "-1"
		l := a.lane(id)
		if l == nil {
			l = &lane{LaneMsg: engine.LaneMsg{ID: id, Kind: w.Kind(), Who: w, Status: engine.Idle}}
		}
		if !l.active() {
			l.Model, l.Role = a.p.Config.Shown(w), ""
		}
		out = append(out, l)
		for _, x := range a.lanes { // second columns stay while they work
			if x.Who == w && x.ID != id && x.active() {
				out = append(out, x)
			}
		}
	}
	focus := ""
	if a.focus < len(a.lanes) {
		focus = a.lanes[a.focus].ID
	}
	a.lanes = out
	a.setFocus(focus)
}

// setFocus picks the column by its id, Sonnet when it does not exist.
func (a *App) setFocus(id string) {
	a.focus = 0
	for i, l := range a.lanes {
		if l.ID == id || (l.ID == "sonnet-1" && a.lane(id) == nil) {
			a.focus = i
		}
	}
}

func (a *App) lane(id string) *lane {
	for _, l := range a.lanes {
		if l.ID == id {
			return l
		}
	}
	return nil
}

// save stores changed settings and hands them to the running job.
func (a *App) save() {
	a.fail(a.p.Save())
	a.e.Reload()
	a.setLanes()
}

func (a *App) push(d *dialog) {
	a.dialogs = append(a.dialogs, d)
	if len(a.dialogs) == 1 {
		a.shownAt = time.Now()
	}
}

// pick opens a choice that belongs only to the screen.
func (a *App) pick(title, body string, qs []engine.Question, done func(engine.Reply) tea.Cmd) {
	a.push(newDialog(&engine.Dialog{Title: title, Body: body, Questions: qs}, done))
}

func (a *App) apply(m any) tea.Cmd {
	switch m := m.(type) {
	case engine.LaneMsg:
		l := a.lane(m.ID)
		if l == nil { // the model works on two things at once, add a column next to the first
			l = &lane{LaneMsg: engine.LaneMsg{ID: m.ID, Kind: m.Kind, Who: m.Who}}
			focus := a.lanes[a.focus].ID
			at := len(a.lanes)
			for i, x := range a.lanes {
				if x.Who == m.Who {
					at = i + 1
				}
			}
			a.lanes = slices.Insert(a.lanes, at, l)
			a.setFocus(focus)
		}
		l.status(m)
		if !l.active() {
			a.feed.close(m.ID)
		}
	case engine.AgentMsg:
		if m.Event.Type == agent.EvText {
			a.feed.write(m.Lane, m.Who, m.To, m.Event.Text)
			if l := a.lane(m.Lane); l != nil {
				l.heard, l.quiet = time.Now(), time.Now()
			}
		} else if l := a.lane(m.Lane); l != nil {
			l.event(m.Event)
		}
	case engine.QueueMsg:
		for _, l := range a.lanes {
			l.next = m.Next[l.Who]
		}
	case engine.LimitsMsg:
		if a.e != nil {
			a.e.SetLimits(m.Kind, m.Limits)
		}
		a.limits[m.Kind] = a.limits[m.Kind].With(m.Limits)
	case engine.LogMsg:
		a.addLog(m)
	case engine.FlashMsg:
		a.say(m.Text)
	case engine.PhaseMsg:
		if a.phase == "" && m.Text != "" {
			a.since = time.Now()
		}
		a.phase = m.Text
	case engine.DialogMsg:
		a.push(newDialog(m.D, nil))
	case engine.DialogCancelMsg:
		for i, d := range a.dialogs {
			if d.d == m.D {
				a.dialogs = append(a.dialogs[:i:i], a.dialogs[i+1:]...)
				if i == 0 {
					a.shownAt = time.Now()
				}
				break
			}
		}
	case engine.AllowMsg:
		a.p.Config.Allow = append(a.p.Config.Allow, m.Commands...)
		a.save()
	case engine.SwitchMsg:
		a.next = &m
	case engine.JobDoneMsg:
		a.paused = false
		for _, l := range a.lanes {
			l.next = ""
		}
		if errors.Is(m.Err, context.Canceled) {
			a.note("stopped")
		} else {
			a.fail(m.Err)
		}
		a.setLanes()
		if a.next != nil && m.Err == nil {
			return tea.Batch(a.refreshLimits(), a.open(a.next.Dir))
		}
		a.next = nil
		return a.refreshLimits()
	}
	return nil
}

func (a *App) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m, cmd := a.update(msg)
	if _, ok := msg.(tickMsg); ok {
		a.drawn = true // the screen for the app is on by now, pictures belong to it
	}
	if _, ok := msg.(editedMsg); ok {
		a.sent = nil
	}
	if s := a.sendPictures(); s != "" {
		cmd = tea.Batch(cmd, tea.Raw(s))
	}
	return m, cmd
}

func (a *App) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch m := msg.(type) {
	case tea.WindowSizeMsg:
		a.w, a.h = m.Width, m.Height
		a.feed.high = tileRoom(a.h)
		a.sel = selection{}
		a.input.SetWidth(max(5, a.w-3))
	case tickMsg:
		a.now = time.Time(m)
		if t := exeTime(); !a.oldTold && !a.exe.IsZero() && t.After(a.exe) {
			a.oldTold = true
			a.note("a newer qrt was installed, this window still runs the old one. When the models finish, use /quit and start qrt again.")
		}
		if a.now.Sub(a.usageAt) > 5*time.Minute || (a.busy() && a.now.Sub(a.usageAt) > time.Minute) {
			return a, tea.Batch(tick(), a.refreshLimits())
		}
		return a, tick()
	case BatchMsg:
		var cmds []tea.Cmd
		for _, x := range m {
			cmds = append(cmds, a.apply(x))
		}
		return a, tea.Batch(cmds...)
	case engine.LimitsMsg:
		return a, a.apply(m)
	case limitsErrMsg:
		a.fail(fmt.Errorf("cannot read the %s limits: %s", m.kind.Label(), m.err))
	case modelsMsg:
		a.models[m.kind] = m.list
	case openedMsg:
		if m.err != nil {
			a.next = nil
			a.fail(m.err)
			break
		}
		if a.busy() { // work began while the folder was opening
			m.p.Close()
			a.next = nil
			a.fail(engine.ErrBusy)
			break
		}
		if a.p != nil {
			a.p.Close()
		}
		a.p = m.p
		a.sent = nil // numbers of pictures begin again in every project
		a.e = engine.New(m.p, a.agents, a.emit)
		a.e.Help = commandList(commands)
		for k, l := range a.limits {
			a.e.SetLimits(k, l)
		}
		a.lanes, a.focus, a.zoom = nil, 0, false
		a.feed = feed{high: tileRoom(a.h)}
		talk := a.e.Talk()
		a.feed.restore(talk)
		for _, e := range a.feed.entries {
			e.pics = a.e.Pictures(e.text)
		}
		a.history = nil
		for _, s := range talk {
			if s.From == "You" && s.To != "team" {
				a.history = append(a.history, s.Text)
			}
		}
		a.histPos = len(a.history)
		a.setLanes()
		a.startNotes()
		a.note("opened project %s", a.p.Name())
		next := a.next
		a.next = nil
		if real, err := filepath.EvalSymlinks(nextDir(next)); err == nil && real == a.p.Dir {
			if next.Execute {
				a.try(a.e.Execute())
			} else {
				a.try(a.e.Plan(""))
			}
		} else if idea := a.e.Unfinished(); idea != "" {
			a.note("planning was interrupted, /plan without an idea continues it: %s", cut(strings.Join(strings.Fields(idea), " "), 80))
		}
	case editedMsg:
		a.fail(m.err)
		if m.err == nil && a.p != nil {
			if _, err := os.Stat(a.p.PlanPath()); err == nil {
				if _, err := a.p.LoadPlan(); err != nil {
					a.fail(fmt.Errorf("the plan has a mistake: %w", err))
				}
			}
		}
	case stoppedMsg:
		return a, tea.Quit
	case CloseMsg:
		return a, a.quit()
	case tea.PasteMsg:
		m.Content = agent.Clean(m.Content)
		var cmd tea.Cmd
		if len(a.dialogs) > 0 {
			if d := a.dialogs[0]; d.typing {
				d.input, cmd = d.input.Update(m)
			}
			return a, cmd
		}
		a.input, cmd = a.input.Update(m)
		return a, cmd
	case tea.MouseWheelMsg:
		d := 3
		if m.Button == tea.MouseWheelDown {
			d = -3
		}
		if l := a.laneAt(m.X, m.Y); l != nil {
			l.scroll = max(0, l.scroll+d)
		} else {
			a.scroll(d)
		}
	case tea.MouseClickMsg:
		if m.Button != tea.MouseLeft {
			break
		}
		if l := a.laneAt(m.X, m.Y); l != nil && len(a.dialogs) == 0 {
			a.setFocus(l.ID)
		}
		a.selStart(tea.Mouse(m))
	case tea.MouseMotionMsg:
		a.selDrag(tea.Mouse(m))
	case tea.MouseReleaseMsg:
		return a, a.selEnd(tea.Mouse(m))
	case tea.KeyPressMsg:
		return a, a.key(m)
	default:
		var cmd tea.Cmd
		a.input, cmd = a.input.Update(msg)
		return a, cmd
	}
	return a, nil
}

// scroll moves the enlarged column, otherwise the updates.
func (a *App) scroll(d int) {
	if a.status {
		a.statusAt = max(0, a.statusAt-d)
		return
	}
	if a.zoom && len(a.lanes) > 0 {
		l := a.lanes[a.focus]
		l.scroll = max(0, l.scroll+d)
		return
	}
	a.feed.scroll = max(0, a.feed.scroll+d)
}

// Shutdown stops the agents and stores their work after the screen has ended.
func (a *App) Shutdown() {
	if a.e == nil {
		return
	}
	select {
	case <-a.e.Stop():
	case <-time.After(15 * time.Second):
	}
}

func (a *App) quit() tea.Cmd {
	if a.quitting {
		return nil
	}
	a.quitting = true
	if a.e == nil {
		return tea.Quit
	}
	done := a.e.Stop()
	a.note("stopping the agents and storing unfinished work")
	return func() tea.Msg {
		select {
		case <-done:
		case <-time.After(15 * time.Second):
		}
		return stoppedMsg{}
	}
}

func (a *App) key(k tea.KeyPressMsg) tea.Cmd {
	s := k.String()
	if s == "ctrl+c" {
		if !a.busy() || time.Since(a.quitAt) < 3*time.Second {
			return a.quit()
		}
		a.quitAt = time.Now()
		a.note("agents are working, ctrl+c once more stops them and quits")
		return nil
	}
	if s == "esc" && a.sel.on { // only the selection, nothing else is lost
		a.sel = selection{}
		return nil
	}
	if len(a.dialogs) == 0 && a.feed.mark != nil {
		return a.copyKey(s)
	}
	if cmd, ok := a.navKey(s); ok {
		return cmd
	}
	if len(a.dialogs) > 0 {
		// a short guard so that an enter meant for the text does not confirm a fresh dialog
		if time.Since(a.shownAt) < 400*time.Millisecond {
			return nil
		}
		d := a.dialogs[0]
		r, cmd := d.key(k)
		if r == nil {
			return cmd
		}
		a.dialogs = a.dialogs[1:]
		a.shownAt = time.Now()
		if d.done != nil {
			if r.Action == "cancel" {
				return nil
			}
			return d.done(*r)
		}
		d.d.Answer(*r)
		return nil
	}

	sug := a.suggestions()
	switch s {
	case "enter":
		text := strings.TrimSpace(a.input.Value())
		// enter completes a partial command from the selected suggestion
		if len(sug) > 0 && !strings.Contains(text, " ") {
			text = sug[min(a.suggest, len(sug)-1)].name
		}
		if text == "" {
			return nil
		}
		cmd, ok := a.submit(text)
		if ok {
			if n := len(a.history); n == 0 || a.history[n-1] != text {
				a.history = append(a.history, text)
			}
			a.histPos = len(a.history)
			a.input.Reset()
			a.suggest = 0
		}
		return cmd
	case "tab":
		if len(sug) > 0 {
			a.input.SetValue(sug[min(a.suggest, len(sug)-1)].name + " ")
			a.input.CursorEnd()
			a.suggest = 0
		} else if len(a.lanes) > 0 {
			a.focus = (a.focus + 1) % len(a.lanes)
		}
		return nil
	case "shift+tab":
		if n := len(a.lanes); n > 0 {
			a.focus = (a.focus + n - 1) % n
		}
		return nil
	case "up", "down":
		d := 1
		if s == "up" {
			d = -1
		}
		if len(sug) > 0 {
			a.suggest = (min(a.suggest, len(sug)-1) + d + len(sug)) % len(sug)
			return nil
		}
		// inside a longer message the arrows move over its lines first
		if li := a.input.LineInfo(); (d < 0 && a.input.Line()+li.RowOffset > 0) ||
			(d > 0 && (a.input.Line() < a.input.LineCount()-1 || li.RowOffset < li.Height-1)) {
			break
		}
		a.histPos = min(max(a.histPos+d, 0), len(a.history))
		a.input.SetValue("")
		if a.histPos < len(a.history) {
			a.input.SetValue(a.history[a.histPos])
			a.input.CursorEnd()
		}
		return nil
	case "pgup":
		a.scroll(8)
		return nil
	case "pgdown":
		a.scroll(-8)
		return nil
	case "alt+c":
		a.startCopy()
		return nil
	case "esc":
		// one thing at a time, so that a draft is not lost by closing a view
		switch {
		case a.status:
			a.status = false
		case a.zoom:
			a.zoom = false
		default:
			a.input.Reset()
		}
		return nil
	}
	a.suggest = 0
	var cmd tea.Cmd
	a.input, cmd = a.input.Update(k)
	return cmd
}

func (a *App) inputView() []string {
	var out []string
	for _, l := range strings.Split(a.input.View(), "\n") {
		out = append(out, fit(" "+l, a.w))
	}
	return out
}

// exeTime tells when the running program was installed.
func exeTime() time.Time {
	path, err := os.Executable()
	if err != nil {
		return time.Time{}
	}
	st, err := os.Stat(strings.TrimSuffix(path, " (deleted)"))
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

func home(path string) string {
	if h, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(h, path); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.Join("~", rel)
		}
	}
	return path
}

// header is the title on the left and the limits table on the right.
func (a *App) header() []string {
	const tw = 38
	left := a.w - tw - 1
	where, phase := "no project", ""
	if a.p != nil {
		where = home(a.p.Dir)
	}
	switch {
	case a.paused:
		phase = warn.Render("paused · "+a.phase) + dim.Render(" · /resume")
	case a.phase != "":
		phase = blue.Render(a.phase) + dim.Render(" · "+clock(a.now.Sub(a.since)))
	default:
		phase = dim.Render("ready")
	}
	ls := []string{bold.Render("qrt"), fg.Render(where), phase}
	rs := []string{dim.Render(fit("limits", 8) + fit("5 hours", 15) + "week")}
	for _, k := range []agent.Kind{agent.Claude, agent.Gemini} {
		l := a.limits[k]
		rs = append(rs, fg.Render(fit(k.Label(), 8))+window(l.FiveHour, a.now)+"  "+window(l.Week, a.now))
	}
	var out []string
	for i := range ls {
		out = append(out, fit(" "+ls[i], left)+" "+fit(rs[i], tw))
	}
	return out
}

// cell is where a column was last drawn, for the mouse.
type cell struct {
	l          *lane
	x, y, w, h int
}

func (a *App) laneAt(x, y int) *lane {
	for _, c := range a.cells {
		if x >= c.x && x < c.x+c.w && y >= c.y && y < c.y+c.h {
			return c.l
		}
	}
	return nil
}

// gridRows says how the columns split into rows: each needs at least 26 cells.
func (a *App) gridRows() (rows, cols int) {
	n := len(a.lanes)
	cols = min(n, max(1, (a.w+1)/27))
	for cols > 1 && n%cols != 0 && (n+cols-1)/cols == (n+cols-2)/(cols-1) {
		cols--
	}
	return (n + cols - 1) / cols, cols
}

// grid draws the columns into an area of height h that starts at line top.
func (a *App) grid(top, h int) []string {
	a.cells = a.cells[:0]
	if a.zoom {
		a.cells = append(a.cells, cell{a.lanes[a.focus], 0, top, a.w, h})
		return a.lanes[a.focus].view(a.w, h, true, a.now)
	}
	n := len(a.lanes)
	rows, cols := a.gridRows()
	var out []string
	for r := 0; r < rows; r++ {
		rh := h / rows
		if r < h%rows {
			rh++
		}
		inRow := min(cols, n-r*cols)
		drawn := make([][]string, inRow)
		x := 0
		for c := range drawn {
			cw := (a.w - (inRow - 1)) / inRow
			if c < (a.w-(inRow-1))%inRow {
				cw++
			}
			i := r*cols + c
			drawn[c] = a.lanes[i].view(cw, rh, i == a.focus, a.now)
			a.cells = append(a.cells, cell{a.lanes[i], x, top + len(out), cw, rh})
			x += cw + 1
		}
		for y := 0; y < rh; y++ {
			var b strings.Builder
			for c := range drawn {
				if c > 0 {
					sep := "│"
					if y == 0 {
						sep = "┬"
					}
					b.WriteString(line.Render(sep))
				}
				b.WriteString(drawn[c][y])
			}
			out = append(out, b.String())
		}
	}
	return out
}

func (a *App) welcome(h int) []string {
	ls := []string{"", bold.Render("Claude and Gemini in one window"), "",
		fg.Render("/new name") + dim.Render("      creates a project in ~/projects"),
		fg.Render("/open") + dim.Render("          picks an existing project"),
		fg.Render("/help") + dim.Render("          shows all commands"), "",
		dim.Render("Inside a project, type /plan and your idea.")}
	out := []string{rule("", a.w)}
	for _, l := range ls {
		out = append(out, fit("  "+l, a.w))
	}
	for len(out) < h {
		out = append(out, strings.Repeat(" ", a.w))
	}
	return out[:h]
}

// render puts the whole screen together as lines of exact width.
func (a *App) render() []string {
	if a.w < 60 || a.h < 16 {
		return []string{cut("Make the window at least 60 × 16 characters.", a.w)}
	}
	out := a.header()
	var bottom []string
	if len(a.dialogs) > 0 {
		bottom = a.dialogs[0].view(a.w, max(9, a.h*6/10))
		if n := len(a.dialogs) - 1; n > 0 {
			bottom[len(bottom)-1] = fit(" "+warn.Render(fmt.Sprintf("%d more waiting · ", n))+dim.Render(a.dialogs[0].help()), a.w)
		}
	} else {
		if sug := a.suggestions(); len(sug) > 0 {
			const show = 7
			bottom = append(bottom, rule(fg.Render("COMMANDS"), a.w))
			sel := min(a.suggest, len(sug)-1)
			from := max(0, sel-show+1)
			for i := from; i < min(len(sug), from+show); i++ {
				c := sug[i]
				name := fit(c.usage, 34)
				if i == sel {
					bottom = append(bottom, fit(" "+picked.Render(name)+" "+fg.Render(c.help), a.w))
				} else {
					bottom = append(bottom, fit(" "+fg.Render(name)+" "+dim.Render(c.help), a.w))
				}
			}
		}
		a.input.Placeholder = "/new name, /open or /help"
		if len(a.lanes) > 0 {
			a.input.Placeholder = "message " + a.lanes[a.focus].Who.Label() + " · /plan idea · /help"
		}
		bottom = append(bottom, rule("", a.w))
		bottom = append(append(bottom, a.inputView()...), a.footer())
	}
	mid := a.h - len(out) - len(bottom)
	const feedMin = 3
	if a.p == nil {
		feedH := min(6, max(0, mid-12))
		if len(a.feed.entries) > 0 && mid > 6 {
			feedH = max(feedH, feedMin)
		}
		out = append(out, a.welcome(mid-feedH)...)
		if feedH > 0 {
			out = append(out, a.feed.view(a.w, feedH)...)
		}
		return append(out, bottom...)
	}
	// the columns are the smaller part, the updates get the rest
	rows, _ := a.gridRows()
	gridH := max(mid*2/5, min(rows*6, mid/2))
	if a.zoom {
		gridH = mid
	}
	if mid-gridH < feedMin {
		gridH = mid
	}
	a.feedH = 0
	if a.status && mid > 0 {
		a.cells = a.cells[:0]
		return append(append(out, a.statusView(mid)...), bottom...)
	}
	out = append(out, a.grid(len(out), gridH)...)
	if gridH < mid {
		a.feedAt, a.feedH = len(out), mid-gridH
		out = append(out, a.feed.view(a.w, mid-gridH)...)
	}
	return append(out, bottom...)
}

func (a *App) View() tea.View {
	if a.sel.on && a.sel.moved && len(a.sel.screen) == a.h {
		a.screen = a.sel.highlight()
	} else {
		a.screen = a.render()
	}
	v := tea.NewView(strings.Join(a.screen, "\n"))
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = "qrt"
	if a.p != nil {
		v.WindowTitle += " · " + a.p.Name()
	}
	if len(a.dialogs) > 0 && a.dialogs[0].done == nil {
		v.WindowTitle = "● needs you · " + v.WindowTitle
	}
	return v
}
