package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	"qrt/internal/agent"
	"qrt/internal/engine"
	"qrt/internal/project"
)

type command struct{ name, usage, help string }

var commands = []command{
	{"/plan", "/plan idea", "the agents ask questions and write a plan, without an idea it continues an interrupted one"},
	{"/execute", "/execute", "carries out the plan"},
	{"/status", "/status", "tasks of the plan and spent tokens"},
	{"/images", "/images [number]", "opens the pictures from the models side by side in the browser"},
	{"/pause", "/pause", "finishes running steps and waits"},
	{"/resume", "/resume", "continues after a pause"},
	{"/stop", "/stop", "stops the agents"},
	{"/new", "/new name", "creates a project in ~/projects"},
	{"/open", "/open [folder]", "opens a project"},
	{"/team", "/team opus neon", "which models work, /team all for everyone"},
	{"/model", "/model [member] [model]", "what model each member uses"},
	{"/effort", "/effort [member] [level]", "how much a model thinks, /effort all for everyone"},
	{"/orchestrator", "/orchestrator [member]", "who leads, Opus by default"},
	{"/swarm", "/swarm auto", "how many agents at once: auto, or claude 2 gemini 3, and with which roles"},
	{"/permissions", "/permissions", "what agents may do without asking"},
	{"/allow", "/allow command prefix", "allows a command without asking"},
	{"/role", "/role name description", "your own agent role"},
	{"/command", "/command name steps", "your own project command"},
	{"/edit", "/edit plan|role x|command x", "opens the file in an editor"},
	{"/clear", "/clear", "starts a new conversation"},
	{"/usage", "/usage", "refreshes the limits"},
	{"/help", "/help", "help"},
	{"/quit", "/quit", "quit"},
}

func (a *App) allCommands() []command {
	out := commands
	if a.p != nil {
		for _, d := range a.p.Commands() {
			out = append(out[:len(out):len(out)], command{"/" + d.Name, "/" + d.Name, "custom: " + strings.SplitN(d.Body, "\n", 2)[0]})
		}
	}
	return out
}

// suggestions are the commands matching the text typed so far.
func (a *App) suggestions() []command {
	v := a.input.Value()
	if !strings.HasPrefix(v, "/") || strings.Contains(v, " ") {
		return nil
	}
	var out []command
	for _, c := range a.allCommands() {
		if strings.HasPrefix(c.name, v) {
			out = append(out, c)
		}
	}
	return out
}

var errNoProject = errors.New("open a project first with /new or /open")

// submit handles a line. It returns false when the text should stay in the input.
func (a *App) submit(text string) (tea.Cmd, bool) {
	if !strings.HasPrefix(text, "/") {
		if a.p == nil {
			a.fail(errNoProject)
			return nil, false
		}
		to := []agent.Worker{a.lanes[a.focus].Who}
		text, urgent := strings.CutPrefix(text, "!")
		if text = strings.TrimSpace(text); text == "" {
			return nil, false
		}
		if strings.HasPrefix(text, "@") {
			name, rest, _ := strings.Cut(text[1:], " ")
			name, rest = strings.TrimSuffix(name, ":"), strings.TrimSpace(rest)
			if x, ok := agent.ParseWorker(name); ok && rest != "" {
				if !a.p.Config.On(x) {
					a.fail(errOff(x))
					return nil, false
				}
				to, text = []agent.Worker{x}, rest
			} else if name == "all" && rest != "" {
				to, text = a.p.Config.Members(), rest
			}
		}
		if a.e.Answer(text) { // the app knows it, no model has to be asked
			return nil, true
		}
		if urgent {
			if w, ok := a.e.Interrupt(to[0], text); ok {
				a.say("delivered to " + w.Label() + " right away")
				return nil, true
			}
		}
		return nil, a.try(a.e.Chat(to, "", text))
	}
	name, rest, _ := strings.Cut(text, " ")
	rest = strings.TrimSpace(rest)
	args := strings.Fields(rest)

	switch name {
	case "/new":
		if rest == "" {
			a.fail(errors.New("give the project a name, for example /new calculator"))
			return nil, false
		}
		if !a.try(a.idle()) {
			return nil, false
		}
		return func() tea.Msg {
			p, err := project.Create(project.ResolveNew(rest))
			return openedMsg{p, err}
		}, true
	case "/open":
		if !a.try(a.idle()) {
			return nil, false
		}
		return a.open(rest), true
	case "/help":
		a.help()
		return nil, true
	case "/usage":
		return a.refreshLimits(), true
	case "/quit", "/exit":
		return a.quit(), true
	}
	if a.p == nil {
		a.fail(errNoProject)
		return nil, false
	}
	switch name {
	case "/plan":
		return nil, a.try(a.e.Plan(rest))
	case "/execute":
		return nil, a.try(a.e.Execute())
	case "/status":
		a.status, a.statusAt, a.zoom = true, 0, false
	case "/images":
		path, err := a.e.Gallery(strings.TrimSpace(rest))
		if !a.try(err) {
			return nil, false
		}
		a.note("opening %s", path)
		return func() tea.Msg {
			if err := openFile(path); err != nil {
				return engine.LogMsg{From: "qrt", Text: "could not open the pictures: " + err.Error(), Bad: true}
			}
			return nil
		}, true
	case "/pause":
		a.pause()
	case "/resume":
		a.resume()
	case "/stop":
		if a.busy() {
			a.note("stopping")
			a.e.Stop()
		}
	case "/clear":
		if !a.try(a.idle()) {
			return nil, false
		}
		a.e.ForgetChat()
		a.feed = feed{}
		a.lanes = nil
		a.setLanes()
		a.note("new conversation")
	case "/team":
		return nil, a.team(args)
	case "/model":
		return nil, a.model(args)
	case "/effort":
		return nil, a.effort(args)
	case "/orchestrator":
		return nil, a.orchestrator(args)
	case "/swarm":
		return nil, a.swarm(args)
	case "/permissions":
		a.permissions()
	case "/allow":
		return nil, a.allow(rest)
	case "/role":
		return a.doc("roles", "role", rest)
	case "/command":
		return a.doc("commands", "command", rest)
	case "/edit":
		return a.edit(args)
	default:
		for _, d := range a.p.Commands() {
			if "/"+d.Name == name {
				return nil, a.try(a.e.Custom(d, a.lanes[a.focus].Who, rest))
			}
		}
		a.fail(fmt.Errorf("unknown command %s, /help shows the list", name))
		return nil, false
	}
	return nil, true
}

// openFile shows a file in the default app of the desktop.
var openFile = func(path string) error {
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	cmd := exec.Command(name, path)
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

func (a *App) pause() {
	if a.e.Pause() {
		a.paused = true
		a.note("paused, running steps finish and no new ones start")
	}
}

func (a *App) resume() {
	if a.e.Resume() {
		a.paused = false
		a.note("continuing")
	}
}

func (a *App) try(err error) bool {
	a.fail(err)
	return err == nil
}

func (a *App) idle() error {
	if a.busy() {
		return engine.ErrBusy
	}
	return nil
}

func options(labels ...string) []engine.Option {
	var out []engine.Option
	for _, l := range labels {
		out = append(out, engine.Option{Label: l})
	}
	return out
}

func first(r engine.Reply, i int) string {
	if i < len(r.Answers) && len(r.Answers[i]) > 0 {
		return r.Answers[i][0]
	}
	return ""
}

func (a *App) open(path string) tea.Cmd {
	if path == "" {
		h, _ := os.UserHomeDir()
		dirs, _ := filepath.Glob(filepath.Join(h, "projects", "*"))
		var opts []engine.Option
		for _, d := range dirs {
			if st, err := os.Lstat(d); err == nil && st.IsDir() && (a.p == nil || a.p.Dir != d) {
				opts = append(opts, engine.Option{Label: filepath.Base(d)})
			}
		}
		if len(opts) == 0 {
			a.note("~/projects is empty, use /new name or /open path")
			return nil
		}
		a.pick("Open a project", "", []engine.Question{{Options: opts}}, func(r engine.Reply) tea.Cmd {
			return a.open(filepath.Join(h, "projects", first(r, 0)))
		})
		return nil
	}
	dir := project.ResolveOpen(path)
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		a.fail(fmt.Errorf("folder %s does not exist", home(dir)))
		return nil
	}
	if a.p != nil && a.p.Dir == dir {
		a.note("the project is already open")
		return nil
	}
	if project.IsRepoRoot(dir) && project.HasCommit(dir) {
		return open(dir)
	}
	if top, err := project.Git(context.Background(), dir, "rev-parse", "--show-toplevel"); err == nil && !project.IsRepoRoot(dir) {
		a.fail(fmt.Errorf("the folder belongs to another git project, open %s", strings.TrimSpace(top)))
		return nil
	}
	a.pick("The project has no git history yet", "Agents work in separate copies made by git. It will be set up in "+home(dir)+" and your files stay as they are.",
		[]engine.Question{{Options: options("Set up git")}}, func(engine.Reply) tea.Cmd {
			return func() tea.Msg {
				if err := project.InitGit(dir); err != nil {
					return openedMsg{nil, err}
				}
				return open(dir)()
			}
		})
	return nil
}

// commandList is the text of /help. Models get it too, to answer questions about the app.
func commandList(cs []command) string {
	var b strings.Builder
	for _, c := range cs {
		fmt.Fprintf(&b, "%s%s\n", fit(c.usage, 34), c.help)
	}
	b.WriteString("\nKeys:\n" + keys + "\nText without a slash goes to the model whose column is selected. Start with @opus, @sonnet, @neon or @helium to reach a specific one, or with @all to ask everyone. The models also write to each other, just ask them to. You can write while they work, the message waits for the next step. Start it with ! to interrupt the model that works now and hand it over right away, for example ! do not push yet.")
	return b.String()
}

func (a *App) help() {
	a.pick("Help", commandList(a.allCommands()), []engine.Question{{Options: options("Close")}}, func(engine.Reply) tea.Cmd { return nil })
}

// members offers the team to choose from. desc fills in what to show for each.
func members(desc func(agent.Worker) string) []engine.Option {
	var out []engine.Option
	for _, w := range agent.Workers {
		out = append(out, engine.Option{Label: w.Label(), Desc: desc(w)})
	}
	return out
}

var errWorker = errors.New("the team members are opus, neon, sonnet and helium")

func errOff(w agent.Worker) error {
	return fmt.Errorf("%s is off the team, /team all brings everyone back", w.Label())
}

// team chooses which models work in the project.
func (a *App) team(args []string) bool {
	c := &a.p.Config
	if len(args) == 0 {
		a.pick("Who is on the team", "Only marked models get work. The others use no limit.", []engine.Question{{Multi: true, Options: members(agent.Worker.Duty)}},
			func(r engine.Reply) tea.Cmd { a.team(r.Answers[0]); return nil })
		d := a.dialogs[len(a.dialogs)-1]
		for i, w := range agent.Workers {
			if c.On(w) {
				d.marks[0][i] = true
			}
		}
		return true
	}
	var want []agent.Worker
	for _, s := range args {
		if s == "all" {
			want = agent.Workers
			break
		}
		w, ok := agent.ParseWorker(strings.Trim(s, ","))
		if !ok {
			a.fail(errWorker)
			return false
		}
		want = append(want, w)
	}
	c.Off = nil
	for _, w := range agent.Workers {
		if !slices.Contains(want, w) {
			c.Off = append(c.Off, w)
		}
	}
	if !c.On(c.Lead) {
		for _, w := range []agent.Worker{agent.Opus, agent.Neon, agent.Sonnet, agent.Helium} {
			if c.On(w) {
				c.Lead = w
				break
			}
		}
	}
	a.save()
	var names []string
	for _, w := range c.Members() {
		names = append(names, w.Label())
	}
	a.note("team: %s · %s leads", strings.Join(names, ", "), c.Lead.Label())
	return true
}

func (a *App) model(args []string) bool {
	if len(args) == 0 {
		a.pick("Team: whose model to change", "", []engine.Question{{Options: members(func(w agent.Worker) string {
			return w.Duty() + " · " + a.p.Config.Team[w]
		})}}, func(r engine.Reply) tea.Cmd { a.model([]string{first(r, 0)}); return nil })
		return true
	}
	w, ok := agent.ParseWorker(args[0])
	if !ok {
		a.fail(errWorker)
		return false
	}
	list := a.models[w.Kind()]
	if len(args) == 1 {
		if len(list) == 0 {
			a.fail(errors.New("the model list did not load, type the model by hand"))
			return false
		}
		if w.Kind() == agent.Claude {
			list = versionsFirst(w, list)
		}
		a.pick(w.Label()+": "+w.Duty(), "Default: "+agent.DefaultModels[w]+"\nNow: "+a.p.Config.Team[w], []engine.Question{{Options: options(list...)}},
			func(r engine.Reply) tea.Cmd { a.model([]string{string(w), first(r, 0)}); return nil })
		return true
	}
	m := args[1]
	known := len(list) == 0 || (w.Kind() == agent.Claude && strings.HasPrefix(m, "claude-"))
	for _, x := range list {
		known = known || x == m
	}
	if !known {
		a.fail(fmt.Errorf("unknown model %s, /model %s shows the list", m, w))
		return false
	}
	a.p.Config.Team[w] = m
	a.save()
	a.note("%s now uses %s", w.Label(), m)
	return true
}

// versionsFirst puts the current and the previous version of Opus or Sonnet on
// top. Claude Code lists the newest one only under its alias, which qrt does
// not use.
func versionsFirst(w agent.Worker, list []string) []string {
	out := []string{agent.DefaultModels[w], "claude-" + string(w) + "-5-5"}
	for _, m := range list {
		if m != string(w) && !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// effort sets how much a member thinks: /effort helium high, /effort all low.
func (a *App) effort(args []string) bool {
	c := &a.p.Config
	if len(args) == 0 {
		a.pick("Whose thinking to change", "A higher level is more thorough, slower and uses more of the limit.",
			[]engine.Question{{Options: members(func(w agent.Worker) string { return "now " + c.Level(w) + " · " + c.Team[w] })}},
			func(r engine.Reply) tea.Cmd { a.effort([]string{first(r, 0)}); return nil })
		return true
	}
	if args[0] == "all" && len(args) == 2 {
		ok := true
		for _, w := range agent.Workers {
			ok = a.setLevel(w, args[1]) && ok
		}
		return ok
	}
	w, ok := agent.ParseWorker(args[0])
	if !ok || len(args) > 2 {
		a.fail(errors.New("try /effort helium high, or /effort all medium"))
		return false
	}
	if len(args) == 2 {
		return a.setLevel(w, args[1])
	}
	levels := a.levels(w)
	if len(levels) == 0 {
		a.fail(fmt.Errorf("%s has no thinking levels, pick another model with /model %s", c.Team[w], w))
		return false
	}
	var opts []engine.Option
	for _, l := range levels {
		o := engine.Option{Label: l}
		if l == c.Level(w) {
			o.Desc = "now"
		}
		opts = append(opts, o)
	}
	a.pick("How much "+w.Label()+" should think", "Model: "+c.Team[w], []engine.Question{{Options: opts}},
		func(r engine.Reply) tea.Cmd { a.setLevel(w, first(r, 0)); return nil })
	for i, l := range levels {
		if l == c.Level(w) {
			a.dialogs[len(a.dialogs)-1].cursor = i
		}
	}
	return true
}

func (a *App) levels(w agent.Worker) []string {
	if w.Kind() == agent.Claude {
		return agent.ClaudeLevels
	}
	return agent.Levels(a.p.Config.Team[w], a.models[agent.Gemini])
}

func (a *App) setLevel(w agent.Worker, level string) bool {
	c, levels := &a.p.Config, a.levels(w)
	if !slices.Contains(levels, level) {
		if len(levels) == 0 {
			a.fail(fmt.Errorf("%s has no thinking levels", c.Team[w]))
		} else {
			a.fail(fmt.Errorf("%s can think at %s", w.Label(), strings.Join(levels, ", ")))
		}
		return false
	}
	switch {
	case w.Kind() == agent.Gemini:
		base, _ := agent.SplitLevel(c.Team[w])
		c.Team[w] = base + "-" + level
	case level == "default":
		delete(c.Efforts, w)
	default:
		c.Efforts[w] = level
	}
	a.save()
	a.note("%s thinks at %s", w.Label(), level)
	return true
}

func (a *App) orchestrator(args []string) bool {
	if len(args) == 0 {
		a.pick("Who should lead", "The lead asks questions, writes the plan, assigns tasks and checks the result. Now: "+a.p.Config.Lead.Label(),
			[]engine.Question{{Options: members(func(w agent.Worker) string {
				if w == agent.Opus {
					return "recommended"
				}
				return ""
			})}}, func(r engine.Reply) tea.Cmd { a.orchestrator(r.Answers[0]); return nil })
		return true
	}
	w, ok := agent.ParseWorker(args[0])
	if !ok {
		a.fail(errWorker)
		return false
	}
	if !a.p.Config.On(w) {
		a.fail(errOff(w))
		return false
	}
	a.p.Config.Lead = w
	a.save()
	a.note("%s leads", w.Label())
	return true
}

const maxLanes = 6

func swarmText(c project.Config) string {
	s := fmt.Sprintf("%d × Claude, %d × Gemini", c.Limit(agent.Claude), c.Limit(agent.Gemini))
	if c.Auto() {
		return "auto, at most " + s
	}
	return s
}

func (a *App) swarm(args []string) bool {
	c := &a.p.Config
	if len(args) == 0 {
		nums := options("1", "2", "3", "4", "5", "6")
		qs := []engine.Question{{Text: "How many Claude agents at once?", Options: nums}, {Text: "How many Gemini agents at once?", Options: nums}}
		if rs := a.p.Roles(); len(rs) > 0 {
			q := engine.Question{Text: "Which roles may the plan use?", Multi: true}
			for _, r := range rs {
				q.Options = append(q.Options, engine.Option{Label: r.Name, Desc: strings.SplitN(r.Body, "\n", 2)[0]})
			}
			qs = append(qs, q)
		}
		a.pick("Swarm", "Now: "+swarmText(*c)+". More agents are faster but use the limit faster. /swarm auto lets the app decide.",
			qs, func(r engine.Reply) tea.Cmd {
				x := []string{"claude", first(r, 0), "gemini", first(r, 1)}
				if len(r.Answers) > 2 && len(r.Answers[2]) > 0 {
					x = append(x, "role", strings.Join(r.Answers[2], ","))
				}
				a.swarm(x)
				return nil
			})
		return true
	}
	if len(args) == 1 && args[0] == "auto" {
		c.Lanes, c.LanesSet = nil, false
		a.save()
		a.note("swarm: %s", swarmText(*c))
		return true
	}
	bad := errors.New("try /swarm auto, /swarm claude 2 gemini 3 or /swarm role tester,designer (or role all)")
	if len(args)%2 != 0 {
		a.fail(bad)
		return false
	}
	lanes := map[agent.Kind]int{agent.Claude: c.Limit(agent.Claude), agent.Gemini: c.Limit(agent.Gemini)}
	numbers := false
	roles := c.Roles
	for i := 0; i < len(args); i += 2 {
		if args[i] == "role" {
			roles = nil
			if args[i+1] != "all" {
				roles = strings.Split(args[i+1], ",")
			}
			for _, n := range roles {
				if _, ok := a.p.Role(n); !ok {
					a.fail(fmt.Errorf("role %s does not exist", n))
					return false
				}
			}
			continue
		}
		k, ok := agent.ParseKind(args[i])
		n, err := strconv.Atoi(args[i+1])
		if !ok || err != nil || n < 1 || n > maxLanes {
			a.fail(fmt.Errorf("%w, the number is 1 to %d", bad, maxLanes))
			return false
		}
		lanes[k], numbers = n, true
	}
	c.Roles = roles
	if numbers {
		c.Lanes, c.LanesSet = lanes, true
	}
	a.save()
	who := "all"
	if len(roles) > 0 {
		who = strings.Join(roles, ", ")
	}
	a.note("swarm: %s, roles: %s", swarmText(*c), who)
	return true
}

func (a *App) permissions() {
	c := a.p.Config
	names := map[project.Permissions]string{project.PermAsk: "Ask about everything", project.PermEdit: "Edit the project freely", project.PermAll: "Allow everything"}
	body := "Now: " + names[c.Permissions]
	if len(c.Allow) > 0 {
		body += "\nCommands that run without asking:\n- " + strings.Join(c.Allow, "\n- ")
	}
	a.pick("What agents may do without asking", body, []engine.Question{{Options: []engine.Option{
		{Label: names[project.PermAsk], Desc: "you approve commands, searches and changes"},
		{Label: names[project.PermEdit], Desc: "asks about unknown commands"},
		{Label: names[project.PermAll], Desc: "never asks, even about deleting and installing"},
		{Label: "Forget allowed commands", Desc: "empties the list"}}}},
		func(r engine.Reply) tea.Cmd {
			l := first(r, 0)
			for p, n := range names {
				if n == l {
					a.p.Config.Permissions = p
				}
			}
			if l == "Forget allowed commands" {
				a.p.Config.Allow = nil
			}
			a.save()
			if l == "Forget allowed commands" {
				a.note("the list of allowed commands is empty")
				return nil
			}
			a.fail(project.SaveDefault(a.p.Config.Permissions))
			a.note("permissions: %s, also for projects you open for the first time", strings.ToLower(l))
			return nil
		})
}

func (a *App) allow(cmd string) bool {
	if cmd == "" {
		a.permissions()
		return true
	}
	a.p.Config.Allow = append(a.p.Config.Allow, cmd)
	a.save()
	a.note("runs without asking: %s", cmd)
	return true
}

func (a *App) doc(sub, what, rest string) (tea.Cmd, bool) {
	list := a.p.Roles
	if sub == "commands" {
		list = a.p.Commands
	}
	name, body, _ := strings.Cut(rest, " ")
	if name == "" {
		var names []string
		for _, d := range list() {
			names = append(names, d.Name)
		}
		if len(names) == 0 {
			names = []string{"none yet"}
		}
		a.note("%s: %s · add one with /%s name text", what, strings.Join(names, ", "), what)
		return nil, true
	}
	if sub == "commands" {
		for _, c := range commands {
			if c.name == "/"+name {
				a.fail(fmt.Errorf("/%s is already a built-in command", name))
				return nil, false
			}
		}
	}
	path, err := a.p.CreateDoc(sub, name, body)
	if !a.try(err) {
		return nil, false
	}
	a.note("created %s", home(path))
	if strings.TrimSpace(body) == "" {
		return editor(path), true
	}
	return nil, true
}

func editor(path string) tea.Cmd {
	ed := strings.Fields(os.Getenv("VISUAL"))
	if len(ed) == 0 {
		ed = strings.Fields(os.Getenv("EDITOR"))
	}
	if len(ed) == 0 {
		ed = []string{"nano"}
	}
	return tea.ExecProcess(exec.Command(ed[0], append(ed[1:], path)...), func(err error) tea.Msg { return editedMsg{err} })
}

func (a *App) edit(args []string) (tea.Cmd, bool) {
	path := ""
	switch {
	case len(args) == 0 || args[0] == "plan":
		path = a.p.PlanPath()
	case len(args) == 2 && args[0] == "role" && project.ValidName(args[1]):
		path = a.p.DocPath("roles", args[1])
	case len(args) == 2 && args[0] == "command" && project.ValidName(args[1]):
		path = a.p.DocPath("commands", args[1])
	default:
		a.fail(errors.New("use /edit plan, /edit role name or /edit command name"))
		return nil, false
	}
	if _, err := os.Stat(path); err != nil {
		a.fail(fmt.Errorf("%s does not exist yet", home(path)))
		return nil, false
	}
	return editor(path), true
}
