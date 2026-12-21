package engine

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

// live is a model that is working right now.
type live struct {
	who  agent.Worker
	stop context.CancelCauseFunc
	task string
	dir  string

	mu     sync.Mutex
	began  time.Time
	quiet  time.Time // when the last visible thing happened
	steps  int
	open   map[string]string // running steps
	last   string            // the last finished step
	tokens int
	wrote  int
}

func newLive(t turn, stop context.CancelCauseFunc) *live {
	return &live{who: t.who, stop: stop, task: t.task, dir: t.dir, began: time.Now(), quiet: time.Now(), open: map[string]string{}}
}

func (l *live) used() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.tokens
}

func (l *live) event(ev agent.Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch ev.Type {
	case agent.EvToolStart:
		l.steps++
		l.open[ev.ToolID] = strings.ReplaceAll(ev.Detail, l.dir+"/", "")
	case agent.EvToolEnd:
		if s := l.open[ev.ToolID]; s != "" {
			l.last = s
		}
		delete(l.open, ev.ToolID)
	case agent.EvTokens:
		l.tokens, l.wrote = ev.Tokens, ev.Wrote
		return
	case agent.EvText:
	default:
		return
	}
	l.quiet = time.Now()
}

func ago(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm %02ds", int(d.Minutes()), int(d.Seconds())%60)
}

func kilo(n int) string {
	if n < 1000 {
		return fmt.Sprint(n)
	}
	return fmt.Sprintf("%dk", (n+500)/1000)
}

func (l *live) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := fmt.Sprintf("%s · %s · %s", l.who.Label(), l.task, ago(time.Since(l.began)))
	if l.steps > 0 {
		s += fmt.Sprintf(", %d steps", l.steps)
	}
	quiet := ago(time.Since(l.quiet))
	if len(l.open) > 0 {
		var now []string
		for _, x := range l.open {
			now = append(now, x)
		}
		slices.Sort(now)
		s += "\nNow: " + strings.Join(now, "; ") + ", for " + quiet
	} else {
		s += "\nNow: thinking for " + quiet
		if l.last != "" {
			s += ", the last step was: " + l.last
		}
	}
	if l.tokens > 0 {
		s += fmt.Sprintf("\nTokens: read %s, wrote %s", kilo(l.tokens-l.wrote), kilo(l.wrote))
	}
	return s
}

// Now describes what each working model does, without asking any of them.
func (e *Engine) Now() []string {
	e.mu.Lock()
	ls := slices.Clone(e.live)
	e.mu.Unlock()
	var out []string
	for _, l := range ls {
		out = append(out, l.String())
	}
	return out
}

// Progress is the answer of the app to "what is Neon doing?". It costs no
// tokens and interrupts nobody.
func (e *Engine) Progress() string {
	e.mu.Lock()
	ls, paused, waiting := slices.Clone(e.live), e.resume != nil, len(e.queue)
	e.mu.Unlock()
	var out []string
	for _, l := range ls {
		s := l.String()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		if f := project.ChangedSince(ctx, l.dir, l.began); len(f) > 0 {
			s += fmt.Sprintf("\nChanged since it started, %d: %s", len(f), strings.Join(f[:min(len(f), 6)], ", "))
			if len(f) > 6 {
				s += " …"
			}
		} else {
			s += "\nNo file changed since it started"
		}
		cancel()
		out = append(out, s)
	}
	if len(out) == 0 {
		out = append(out, "No model runs a step right now.")
	}
	end := "Long thinking shows nothing, that is normal. After 15 minutes of silence the app starts the model again."
	if paused {
		end = "The work is paused, /resume continues."
	}
	if waiting > 0 {
		end += fmt.Sprintf(" Your messages that wait for the end of the work: %d.", waiting)
	}
	return strings.Join(append(out, end), "\n\n")
}

var (
	accents = strings.NewReplacer("á", "a", "č", "c", "ď", "d", "é", "e", "ě", "e", "í", "i", "ň", "n", "ó", "o", "ř", "r", "š", "s", "ť", "t", "ú", "u", "ů", "u", "ý", "y", "ž", "z")
	words   = regexp.MustCompile(`[\p{L}\p{N}]+`)

	// what a question about progress may consist of besides names of models
	filler = set("hej ahoj cau prosim te a ted zrovna prave tak tam to tu se si jim ti vam mu ji je jsi jste jsou uz jeste vlastne porad furt dlouho dlouha moc vubec " +
		"modely model modelove tym vsichni ostatni hey hi please the a an is are s it its you they he she so now right still all everyone models team up on that there at been for")
	asks    = set("co jak what whats how where kde")
	reasons = set("proc why")
	doing   = set("dela delaji delate delas varis varite vari doing working")
	going   = set("jde vede dari pokracuje pokracujou pokracuji going progress stav daleko far")
	lasting = set("trva trvat long taking takes")
	stuck   = set("zasekl zasekla zasekli zasekly zaseknul zaseknuty stuck")
	someone = set("ty vy oni ono you they he she jim ti vam tam ted zrovna prave now jsi jste modely model tym vsichni everyone models team")
)

func set(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

// AsksProgress recognizes a short question about what the models are doing.
// Every word must fit such a question, so that no real message gets lost.
func AsksProgress(text string) bool {
	ws := words.FindAllString(accents.Replace(strings.ToLower(text)), -1)
	if len(ws) == 0 || len(ws) > 10 {
		return false
	}
	has := map[string]bool{}
	for _, w := range ws {
		_, name := agent.ParseWorker(w)
		known := false
		for k, m := range map[string]map[string]bool{"ask": asks, "reason": reasons, "doing": doing, "going": going, "lasting": lasting, "stuck": stuck, "someone": someone, "filler": filler} {
			if m[w] {
				has[k], known = true, true
			}
		}
		if name {
			has["someone"] = true
		} else if !known {
			return false
		}
		switch w { // these say who is meant by themselves
		case "delaji", "delate", "delas", "varis", "varite":
			has["someone"] = true
		}
	}
	return has["ask"] && (has["doing"] && has["someone"] || has["going"]) || (has["ask"] || has["reason"]) && has["lasting"] || has["stuck"] && has["someone"]
}

// Answer replies to a question about progress itself. It returns false when
// the text is something else or when nobody works, then a model answers.
func (e *Engine) Answer(text string) bool {
	if !e.Busy() || !AsksProgress(text) {
		return false
	}
	// not a part of the shared conversation, the models have no use for it
	e.emit(LogMsg{From: "You", To: "qrt", Text: text})
	e.emit(LogMsg{From: "qrt", To: "You", Text: e.Progress()})
	return true
}
