package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"qrt/internal/agent"
)

var (
	// stallAfter is how long a model may stay silent with no step running.
	// Long thinking sends nothing for minutes, so it cannot be short.
	stallAfter = 15 * time.Minute
	guardTick  = 5 * time.Second
)

const (
	loopLength  = 1500 // characters of pure repetition that count as a loop
	loopRepeats = 8
	loopPeriod  = 800 // the longest repeated piece that is recognized
)

// stuckError says why a model was stopped by the app itself.
type stuckError struct{ why string }

func (s stuckError) Error() string { return s.why }

// interruptError carries a message the user wants delivered right away.
type interruptError struct{ text string }

func (interruptError) Error() string { return "interrupted by the user" }

// loops says whether the text ends with the same piece over and over.
func loops(s string) bool {
	n := len(s)
	for p := 1; p <= loopPeriod; p++ {
		need := max(loopLength, loopRepeats*p)
		if need > n {
			return false
		}
		same := p
		for same < need && s[n-1-same] == s[n-1-same+p] {
			same++
		}
		if same >= need {
			return true
		}
	}
	return false
}

// echo watches one stream of text for loops.
type echo struct {
	text  string
	fresh int
}

func (c *echo) add(s string) bool {
	if s == "\n" { // the start of a new message
		c.text, c.fresh = "", 0
		return false
	}
	c.text += s
	if keep := 2 * loopRepeats * loopPeriod; len(c.text) > keep {
		c.text = c.text[len(c.text)-keep/2:]
	}
	if c.fresh += len(s); c.fresh < 200 {
		return false
	}
	c.fresh = 0
	return loops(c.text)
}

// guard stops a model that repeats itself or went silent for too long.
type guard struct {
	mu            sync.Mutex
	stop          context.CancelCauseFunc
	last          time.Time
	open          map[string]bool // running steps
	asking        int             // permission requests waiting for the user
	said, thought echo
}

func newGuard(ctx context.Context, stop context.CancelCauseFunc) *guard {
	g := &guard{stop: stop, last: time.Now(), open: map[string]bool{}}
	go func() {
		t := time.NewTicker(guardTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			g.mu.Lock()
			quiet := time.Since(g.last)
			if len(g.open) > 0 || g.asking > 0 {
				quiet = 0
			}
			g.mu.Unlock()
			if quiet > stallAfter {
				stop(stuckError{fmt.Sprintf("said and did nothing for %d minutes", int(quiet.Minutes()))})
				return
			}
		}
	}()
	return g
}

func (g *guard) event(ev agent.Event) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ev.Type == agent.EvLimits {
		return
	}
	g.last = time.Now()
	stuck := false
	switch ev.Type {
	case agent.EvToolStart:
		g.open[ev.ToolID] = true
	case agent.EvToolEnd:
		delete(g.open, ev.ToolID)
	case agent.EvText:
		stuck = g.said.add(ev.Text)
	case agent.EvThink:
		stuck = g.thought.add(ev.Text)
	}
	if stuck {
		g.stop(stuckError{"kept repeating the same text"})
	}
}

func (g *guard) ask(d int) {
	g.mu.Lock()
	g.asking += d
	g.last = time.Now()
	g.mu.Unlock()
}

// Interrupt hands a message to a working model at once: it is stopped and
// continues in the same conversation with the message. When the wanted model
// is not working, whoever works gets it. It returns who that was.
func (e *Engine) Interrupt(to agent.Worker, text string) (agent.Worker, bool) {
	e.mu.Lock()
	var l *live
	for _, x := range e.live {
		if l == nil || (x.who == to && l.who != to) {
			l = x
		}
	}
	if l == nil {
		e.mu.Unlock()
		return "", false
	}
	l.stop(interruptError{text})
	e.mu.Unlock()
	e.hear(text)
	e.log("You", l.who.Label(), "%s", text)
	return l.who, true
}

// run lets a model work on one assignment. A model that gets stuck starts
// once more, an urgent message of the user is delivered in between.
func (e *Engine) run(ctx context.Context, t turn) (agent.Result, error) {
	for again := false; ; {
		if err := e.pass(ctx); err != nil {
			return agent.Result{}, err
		}
		res, err := e.runOnce(ctx, t)
		if ctx.Err() != nil {
			return res, err
		}
		var in interruptError
		var stuck stuckError
		var over limitError
		switch {
		case errors.As(err, &over) && t.limit != lastWords && res.Session != "":
			e.log("qrt", t.who.Label(), "%dk tokens is enough for this step, answer now", over.n/1000)
			t.session, t.limit = res.Session, lastWords
			t.prompt = "You have used up the tokens for this step. Do not open or run anything more. Answer now from what you already know, in the form you were asked for. What you did not get to check is not a problem to report."
		case errors.As(err, &in):
			if res.Session != "" {
				t.session = res.Session
			}
			t.prompt = "The user interrupted you with a new message:\n" + in.text +
				"\n\nWhat you have done so far stays. Do what they say now. If it does not change your task, take it into account and finish the task, with the answer in the form you were asked for."
		case errors.As(err, &stuck) && !again:
			again = true
			e.bad(t.who.Label(), "%s, so the app stopped it and it starts again", stuck.why)
			switch {
			case t.chat: // only the conversation knows how to begin again
				return res, err
			case t.brief != "" || t.session == "":
				t.session = ""
				if t.edit && !strings.Contains(t.prompt, startedNote) {
					t.prompt += startedNote
				}
			default:
				t.prompt = "Your last answer got stuck and was stopped: you " + stuck.why + ". Do the last request again and answer normally."
			}
		default:
			return res, err
		}
	}
}

// startedNote tells whoever continues that the work is not at the beginning.
const startedNote = "\n\nThis task was already started and got interrupted. The unfinished work is in the current folder, not committed: look at git status and git diff HEAD and continue from it, do not start over."
