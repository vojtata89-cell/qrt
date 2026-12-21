// Package engine runs the cooperation of agents: chat, planning and execution.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

// Messages for the screen.
type (
	LaneMsg struct {
		ID     string
		Kind   agent.Kind
		Who    agent.Worker // the model that works in this column
		Role   string
		Model  string
		Task   string
		Status Status
	}
	AgentMsg struct {
		Lane  string
		Who   agent.Worker
		To    string // who it is written to, empty means the user
		Event agent.Event
	}
	LimitsMsg struct {
		Kind   agent.Kind
		Limits agent.Limits
	}
	LogMsg struct {
		From, To, Text string
		Bad            bool
	}
	PhaseMsg        struct{ Text string }
	DialogMsg       struct{ D *Dialog }
	DialogCancelMsg struct{ D *Dialog }
	JobDoneMsg      struct{ Err error }
)

type Status string

const (
	Idle    Status = "idle"
	Working Status = "working"
	Waiting Status = "needs you"
	Done    Status = "done"
	Failed  Status = "failed"
)

type Option struct{ Label, Desc string }

type Question struct {
	Text    string
	Options []Option
	Multi   bool
	Custom  bool // allows a custom answer
}

// Dialog is a question for the user. Exactly one answer arrives.
type Dialog struct {
	From      string
	Title     string
	Body      string
	Questions []Question
	Planning  bool // offers shortcuts to end the questions
	reply     chan Reply
}

type Reply struct {
	Answers [][]string // chosen or written answers to each question
	Action  string     // "", "plan", "execute" or "cancel"
}

func (d *Dialog) Answer(r Reply) {
	select {
	case d.reply <- r:
	default:
	}
}

type Engine struct {
	imageMu sync.Mutex // the folder with images
	P       *project.Project
	Agents  map[agent.Kind]agent.Agent
	Help    string // the commands of the app, for models that are asked about it
	emit    func(any)

	mu       sync.Mutex
	cfg      project.Config
	cancel   context.CancelFunc
	finished chan struct{}
	resume   chan struct{} // not nil while paused
	running  map[agent.Kind]int
	slots    map[agent.Worker][]bool // columns in use by each model
	freed    chan struct{}
	talk     []Said // the shared conversation
	mem      memory
	restored map[agent.Worker]bool // sessions from an earlier run, they may be gone
	queue    []letter              // messages of the user written while the models worked
	planName string
	tasks    map[string]TaskView // live state of tasks
	uses     []use
	limits   map[agent.Kind]agent.Limits
	speech   string               // a piece of the user's own text, the models answer in its language
	used     map[agent.Worker]int // tokens used in this job
	live     []*live
	proofs   []proof // tests seen to pass while the plan runs
	notes    []Note
	mergeMu  sync.Mutex
	permMu   sync.Mutex // permission requests go one at a time
	gate     sync.Mutex // held while the user decides whether the work goes on
	budget   int        // tokens of this job after which the user is asked
}

func New(p *project.Project, agents map[agent.Kind]agent.Agent, emit func(any)) *Engine {
	e := &Engine{P: p, Agents: agents, emit: emit, freed: make(chan struct{}),
		tasks: map[string]TaskView{}, uses: loadUsage(), running: map[agent.Kind]int{}, slots: map[agent.Worker][]bool{}, limits: map[agent.Kind]agent.Limits{}}
	e.loadMemory()
	e.loadNotes()
	e.Reload()
	return e
}

// Reload picks up changed project settings.
func (e *Engine) Reload() {
	b, _ := json.Marshal(e.P.Config)
	var c project.Config
	json.Unmarshal(b, &c)
	e.mu.Lock()
	e.cfg = c
	e.signal()
	e.mu.Unlock()
}

func (e *Engine) config() project.Config {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cfg
}

// SetLimits remembers the limits that work is routed by.
func (e *Engine) SetLimits(k agent.Kind, l agent.Limits) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.limits[k] = e.limits[k].With(l)
}

// spent returns how used up the fuller of the two app limits is.
func (e *Engine) spent(k agent.Kind) float64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.limits[k].Used()
}

// limitText describes the remaining limits for whoever writes the plan.
func (e *Engine) limitText() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	var out []string
	for _, k := range []agent.Kind{agent.Claude, agent.Gemini} {
		who := "opus and sonnet"
		if k == agent.Gemini {
			who = "neon and helium"
		}
		l := e.limits[k]
		if !l.FiveHour.Known && !l.Week.Known {
			out = append(out, who+": unknown")
			continue
		}
		out = append(out, fmt.Sprintf("%s: %.0f%% of the 5-hour and %.0f%% of the weekly limit left", who,
			100*(1-l.FiveHour.At(now)), 100*(1-l.Week.At(now))))
	}
	return strings.Join(out, "; ")
}

const nearLimit = 0.9

// spending sums up how many tokens each member used in this job, by the
// limit they come from.
func (e *Engine) spending() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var parts []string
	for _, k := range []agent.Kind{agent.Claude, agent.Gemini} {
		var out []string
		for _, w := range agent.Workers {
			if n := e.used[w]; n > 0 && w.Kind() == k {
				out = append(out, fmt.Sprintf("%s %dk", w.Label(), (n+999)/1000))
			}
		}
		if len(out) > 0 {
			parts = append(parts, "from the "+k.Label()+" limit: "+strings.Join(out, ", "))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "tokens used " + strings.Join(parts, " · ")
}

// signal wakes everyone waiting for a free agent. Call it with the lock held.
func (e *Engine) signal() {
	close(e.freed)
	e.freed = make(chan struct{})
}

var ErrBusy = errors.New("agents are still working, wait or stop them with /stop")

// start runs one job in the background.
func (e *Engine) start(f func(context.Context) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel != nil {
		return ErrBusy
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.cancel, e.finished = cancel, done
	e.used, e.budget = map[agent.Worker]int{}, budgetStep
	go func() {
		err := f(ctx)
		if ctx.Err() != nil {
			err = context.Canceled
		}
		cancel()
		e.mu.Lock()
		e.cancel = nil
		if e.resume != nil {
			close(e.resume)
			e.resume = nil
		}
		e.mu.Unlock()
		e.emit(PhaseMsg{})
		e.emit(JobDoneMsg{Err: err})
		close(done)
		e.deliver() // /stop emptied the queue, what is in it now came later
	}()
	return nil
}

func (e *Engine) Busy() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cancel != nil
}

// Stop cancels the job and returns a channel that closes when it has ended.
func (e *Engine) Stop() <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel == nil {
		c := make(chan struct{})
		close(c)
		return c
	}
	e.queue = nil
	e.cancel()
	return e.finished
}

// Pause lets running steps finish and starts no new ones.
func (e *Engine) Pause() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel == nil || e.resume != nil {
		return false
	}
	e.resume = make(chan struct{})
	return true
}

func (e *Engine) Resume() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.resume == nil {
		return false
	}
	close(e.resume)
	e.resume = nil
	return true
}

// saveFrom is the used part of a limit from which the app stops running more
// agents of that app at once, unless the user set the number.
const saveFrom = 0.75

// room is how many agents of an app may work now. Call it with the lock held.
func (e *Engine) room(k agent.Kind) int {
	if e.cfg.Auto() && e.limits[k].Used() >= saveFrom {
		return 1
	}
	return e.cfg.Limit(k)
}

// single says that only one agent of this model may work at once: on its own
// the app runs Opus beside Sonnet, but never two of the same Claude model.
func (e *Engine) single(w agent.Worker) bool { return e.cfg.Auto() && w.Kind() == agent.Claude }

// free says whether another task of this model can start beside the running ones.
func (e *Engine) free(w agent.Worker, running map[string]project.Task) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, t := range running {
		if t.Agent == w && e.single(w) {
			return false
		}
		if t.Agent.Kind() == w.Kind() {
			n++
		}
	}
	return n < e.room(w.Kind())
}

// acquire waits for a free agent and for the end of a pause. It returns the
// number of the column for the model.
func (e *Engine) acquire(ctx context.Context, w agent.Worker) (int, error) {
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		e.mu.Lock()
		wait := e.resume
		if wait == nil {
			if k := w.Kind(); e.running[k] < e.room(k) && !(e.single(w) && slices.Contains(e.slots[w], true)) {
				e.running[k]++
				i := 0
				for i < len(e.slots[w]) && e.slots[w][i] {
					i++
				}
				if i == len(e.slots[w]) {
					e.slots[w] = append(e.slots[w], false)
				}
				e.slots[w][i] = true
				e.mu.Unlock()
				return i, nil
			}
			wait = e.freed
		}
		e.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
}

func (e *Engine) release(w agent.Worker, i int) {
	e.mu.Lock()
	e.slots[w][i] = false
	e.running[w.Kind()]--
	e.signal()
	e.mu.Unlock()
}

func (e *Engine) log(from, to, format string, a ...any) {
	text := fmt.Sprintf(format, a...)
	e.emit(LogMsg{From: from, To: to, Text: text})
	e.remember(Said{From: from, To: to, Text: text})
}

func (e *Engine) bad(from string, format string, a ...any) {
	text := fmt.Sprintf(format, a...)
	e.emit(LogMsg{From: from, Text: text, Bad: true})
	e.remember(Said{From: from, Text: text, Bad: true})
}

// ask shows a dialog and waits for the answer.
func (e *Engine) ask(ctx context.Context, d *Dialog) (Reply, error) {
	d.reply = make(chan Reply, 1)
	e.emit(DialogMsg{d})
	select {
	case r := <-d.reply:
		return r, nil
	case <-ctx.Done():
		e.emit(DialogCancelMsg{d})
		return Reply{}, ctx.Err()
	}
}

// choose is a dialog with one question. It returns an empty text when cancelled.
func (e *Engine) choose(ctx context.Context, from, title, body string, opts ...Option) (string, error) {
	r, err := e.ask(ctx, &Dialog{From: from, Title: title, Body: body, Questions: []Question{{Options: opts}}})
	if err != nil || len(r.Answers) == 0 || len(r.Answers[0]) == 0 {
		return "", err
	}
	return r.Answers[0][0], nil
}

func sample(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	return string(r[:min(len(r), 200)])
}

// hear remembers how the user writes. One or two words say little about the
// language, so they count only when there is nothing better.
func (e *Engine) hear(text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.speech == "" || len(strings.Fields(text)) > 2 {
		e.speech = sample(text)
	}
}

// languageRule makes a model talk the way the user does.
func languageRule(speech string) string {
	if speech == "" {
		return ""
	}
	return "\n\nLanguage: these instructions are in English, but the user wrote: \"" + speech + "\". Write all messages, updates, questions, plans, " +
		"reviews and reports, including the text values in JSON, in the language of that quote. If it lacks accents, still write with correct spelling. " +
		"JSON keys, ids, agent and role names stay as given. Descriptions of tool calls stay in English. This does not decide the language of the code or of the product itself."
}

// turn is one assignment for one agent.
type turn struct {
	who     agent.Worker
	role    string
	task    string
	id      string // task of the plan the tokens count for
	to      string // the colleague who gets the answer, empty means the user
	with    string // who else takes part in this step and how
	chat    bool   // the prompt already says where the model is
	recall  bool   // the model should know the conversation so far
	prompt  string
	dir     string
	session string
	files   []string // files the work is about, notes about them come first
	edit    bool
	explore bool // looks around for others and leaves notes
	web     bool
	limit   int    // tokens after which the model has to answer, 0 means no limit
	small   bool   // the prompt has all the places, no map and no notes are added
	brief   string // the task for someone who takes over without context
	asked   int    // messages to colleagues sent during this task
	confirm bool   // ask before every file change
	// structured: the answer is JSON for the app, only the text around it is shown
	structured bool
}

// request is what the app of the model gets.
func (e *Engine) request(t turn) agent.Request {
	cfg := e.config()
	req := agent.Request{Dir: t.dir, Prompt: t.prompt, Session: t.session, Edit: t.edit, Ask: t.confirm,
		Web: t.web, Model: cfg.Team[t.who], Temp: e.P.TempDir()}
	if t.session == "" && t.brief != "" && !strings.HasPrefix(t.prompt, t.brief) {
		req.Prompt = t.brief + "\n\nThe current folder already has a colleague's unfinished work, continue from it.\n\n" + t.prompt
	}
	if t.who.Kind() == agent.Claude {
		req.Effort = cfg.Efforts[t.who]
	}
	if r, ok := e.P.Role(t.role); ok {
		if m := r.Meta["model"]; m != "" {
			// a role's model applies only to the app it belongs to
			if k, ok := r.Agent(); ok && k.Kind() == t.who.Kind() {
				req.Model = m
			}
		}
		req.Prompt = "Your role: " + r.Name + "\n" + r.Body + "\n\n" + req.Prompt
	}
	if !t.chat && t.session == "" {
		req.Prompt += e.where(t)
	}
	e.mu.Lock()
	req.Prompt += languageRule(e.speech)
	e.mu.Unlock()
	return req
}

// runOnce is one run of one model, from getting a free column to its answer.
func (e *Engine) runOnce(ctx context.Context, t turn) (agent.Result, error) {
	kind := t.who.Kind()
	i, err := e.acquire(ctx, t.who)
	if err != nil {
		return agent.Result{}, err
	}
	defer e.release(t.who, i)
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	watch := newGuard(ctx, stop)
	tests := newWitness(t)
	me := newLive(t, stop)
	e.mu.Lock()
	e.live = append(e.live, me)
	e.mu.Unlock()
	lane := fmt.Sprintf("%s-%d", t.who, i+1)
	req := e.request(t)
	shown := req.Model
	if req.Effort != "" {
		shown += " · " + req.Effort
	}
	st := LaneMsg{ID: lane, Kind: kind, Who: t.who, Role: t.role, Model: shown, Task: t.task, Status: Working}
	e.emit(st)

	// With a structured answer only the sentences around the JSON are shown.
	var msg strings.Builder
	flush := func() {
		text := strings.TrimSpace(ImageRE.ReplaceAllString(NoteRE.ReplaceAllString(beforeJSON(msg.String())+"\n", ""), ""))
		msg.Reset()
		if text != "" {
			e.emit(AgentMsg{lane, t.who, t.to, agent.Event{Type: agent.EvText, Text: "\n"}})
			e.emit(AgentMsg{lane, t.who, t.to, agent.Event{Type: agent.EvText, Text: text}})
		}
	}
	var waitMu sync.Mutex
	waiting := 0
	var thought time.Time // when the screen last heard about thinking
	setWait := func(d int) {
		waitMu.Lock()
		defer waitMu.Unlock()
		waiting += d
		watch.ask(d)
		st.Status = Working
		if waiting > 0 {
			st.Status = Waiting
		}
		e.emit(st)
	}
	res, err := e.Agents[kind].Run(ctx, req,
		func(ev agent.Event) {
			watch.event(ev)
			me.event(ev)
			tests.event(ctx, e, ev)
			// only a new step is stopped, an answer that is being written is not
			if ev.Type == agent.EvToolStart && t.limit > 0 && me.used() > t.limit {
				stop(limitError{t.limit})
				return
			}
			switch ev.Type {
			case agent.EvThink: // only that it goes on, never what it says
				if time.Since(thought) > time.Second {
					thought = time.Now()
					e.emit(AgentMsg{lane, t.who, t.to, agent.Event{Type: agent.EvThink}})
				}
				return
			case agent.EvSession:
				if t.chat { // stored at once, so that even a killed app can go on
					e.mu.Lock()
					e.mem.Chat[t.who] = ev.Text
					e.saveMemory()
					e.mu.Unlock()
				}
				return
			}
			if ev.Type == agent.EvLimits {
				e.SetLimits(kind, *ev.Limits)
				e.emit(LimitsMsg{kind, *ev.Limits})
				return
			}
			if ev.Type == agent.EvText && t.structured {
				if ev.Text == "\n" {
					flush()
				}
				msg.WriteString(ev.Text)
				return
			}
			ev.Detail = strings.ReplaceAll(ev.Detail, t.dir+"/", "")
			ev.Sub = strings.ReplaceAll(ev.Sub, t.dir+"/", "")
			e.emit(AgentMsg{lane, t.who, t.to, ev})
		},
		func(ctx context.Context, p agent.PermRequest) bool {
			return e.permit(ctx, t, p, setWait)
		})
	// off the list first, so that no urgent message comes too late to be seen
	e.mu.Lock()
	e.live = slices.DeleteFunc(e.live, func(x *live) bool { return x == me })
	e.mu.Unlock()
	var in interruptError
	// agy reports a regular end even when it is being stopped
	if cause := context.Cause(ctx); cause != nil {
		err = cause
		errors.As(err, &in)
	}
	e.spend(t, res)
	flush()
	res.Text = e.takeImages(t, res.Text)
	res.Text = e.takeNotes(context.WithoutCancel(ctx), t, me.began, res.Text)
	waitMu.Lock()
	st.Status = Done
	if err != nil && !errors.As(err, &in) && !errors.As(err, new(limitError)) {
		st.Status = Failed
	}
	e.emit(st)
	waitMu.Unlock()
	return res, err
}

const (
	optYes    = "Allow"
	optAlways = "Always allow"
	optLike   = "Allow similar too"
	optNo     = "Deny"
)

// granted says whether the settings allow a request without asking.
func granted(cfg project.Config, p agent.PermRequest) bool {
	switch {
	case cfg.Permissions == project.PermAll:
		return true
	case p.Kind == agent.PermRead:
		return cfg.Permissions == project.PermEdit
	case p.Kind == agent.PermCommand:
		return cfg.Allowed(p.Detail) || (cfg.Permissions == project.PermEdit && onlyLooks(p.Detail))
	}
	return false
}

// permit decides one agent request by the current permissions.
func (e *Engine) permit(ctx context.Context, t turn, p agent.PermRequest, wait func(int)) bool {
	if p.Kind == agent.PermEdit && !t.edit {
		return false
	}
	if granted(e.config(), p) {
		return true
	}
	e.permMu.Lock()
	defer e.permMu.Unlock()
	// while this waited, the user may have answered the same for another agent
	cfg := e.config()
	if ctx.Err() != nil || granted(cfg, p) {
		return ctx.Err() == nil
	}
	opts := []Option{{optYes, "just this once"}}
	var similar []string
	if p.Kind == agent.PermCommand {
		if similar = cfg.Similar(p.Detail); len(similar) > 0 {
			opts = append(opts, Option{optLike, "always in this project: " + strings.Join(similar, " … and ") + " …"})
		}
		opts = append(opts, Option{optAlways, "only this exact command"})
	}
	opts = append(opts, Option{optNo, "the agent will try another way"})
	what := map[agent.PermKind]string{agent.PermCommand: "wants to run a command",
		agent.PermEdit: "wants to change a file", agent.PermRead: "wants to read or search"}[p.Kind]
	if what == "" {
		what = "wants to use " + p.Tool
	}
	wait(1)
	defer wait(-1)
	a, err := e.choose(ctx, string(t.who), t.who.Label()+" "+what, p.Detail, opts...)
	if err != nil {
		return false
	}
	var rules []string
	switch a {
	case optAlways:
		rules = []string{project.Exactly(p.Detail)}
	case optLike:
		rules = similar
	}
	if len(rules) > 0 {
		e.emit(AllowMsg{rules})
		e.mu.Lock()
		e.cfg.Allow = append(e.cfg.Allow[:len(e.cfg.Allow):len(e.cfg.Allow)], rules...)
		e.mu.Unlock()
	}
	return a == optYes || len(rules) > 0
}

// AllowMsg asks the screen to save commands that are always allowed.
type AllowMsg struct{ Commands []string }

// runJSON requires a JSON answer and lets the agent fix it once.
func runJSON[T any](ctx context.Context, e *Engine, t turn, valid func(T) error) (T, string, error) {
	var zero T
	t.structured = true
	for try := 0; ; try++ {
		res, err := e.run(ctx, t)
		if err != nil {
			return zero, res.Session, err
		}
		v, perr := extractJSON(res.Text, valid)
		if perr == nil {
			return v, res.Session, nil
		}
		if try == 1 {
			return zero, res.Session, fmt.Errorf("%s answered in an unexpected format: %w", t.who.Label(), perr)
		}
		t.session = res.Session
		t.prompt = "The answer could not be processed (" + perr.Error() + "). Send it again in full as one valid JSON object in the requested shape, with no other text."
	}
}

var jsonStart = regexp.MustCompile("```|\\{\\s*(\"|\\}|$)")

// beforeJSON returns the sentences written before a JSON answer.
func beforeJSON(s string) string {
	if at := jsonStart.FindStringIndex(s); at != nil {
		s = s[:at[0]]
	}
	return strings.TrimSpace(s)
}

// extractJSON finds the first object in the text that passes the check.
func extractJSON[T any](s string, valid func(T) error) (T, error) {
	var zero T
	last := errors.New("missing JSON")
	for i := strings.IndexByte(s, '{'); i >= 0; {
		var v T
		err := json.NewDecoder(strings.NewReader(s[i:])).Decode(&v)
		if err == nil {
			err = valid(v)
		}
		if err == nil {
			return v, nil
		}
		if last.Error() == "missing JSON" {
			last = err
		}
		n := strings.IndexByte(s[i+1:], '{')
		if n < 0 {
			break
		}
		i += n + 1
	}
	return zero, last
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "\n… (shortened)"
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	l, _, _ := strings.Cut(s, "\n")
	return l
}
