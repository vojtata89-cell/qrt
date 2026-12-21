package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"qrt/internal/agent"
)

// budgetStep is how many tokens one job may use before the app asks whether
// to go on. It asks again after every further step.
var budgetStep = 500_000

const (
	maxReviews = 2 * reviewRounds // after so many reviews a task never goes on
	maxAdvice  = 4                // messages to colleagues in one task
	optStop    = "Stop the plan"
	optGoOn    = "Continue"
)

// pass is the gate every step of every model goes through. While the app asks
// the user whether to go on, nobody starts anything new.
func (e *Engine) pass(ctx context.Context) error {
	e.gate.Lock()
	defer e.gate.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	e.mu.Lock()
	sum, limit := 0, e.budget
	for _, n := range e.used {
		sum += n
	}
	e.mu.Unlock()
	if limit == 0 || sum < limit {
		return nil
	}
	a, err := e.choose(ctx, "qrt", fmt.Sprintf("%dk tokens used so far", sum/1000),
		"The models wait. "+e.spending()+".\nIf you do not see progress worth that much, stop. Finished and unfinished work is kept.",
		Option{"Stop", "/execute or /plan continues later"}, Option{optGoOn, fmt.Sprintf("asks again after another %dk", budgetStep/1000)})
	if err != nil {
		return err
	}
	if a != optGoOn {
		e.Stop()
		return context.Canceled
	}
	e.mu.Lock()
	e.budget = sum + budgetStep
	e.mu.Unlock()
	return nil
}

// blockedRE finds the line by which a model says that a task cannot be done.
var blockedRE = regexp.MustCompile(`(?mi)^[ \t>*-]*@blocked\*{0,2}:\*{0,2}[ \t]*(.*)$\n?`)

const blockedHow = "If the task cannot be done here at all, for example the code it is about is not in the current folder, or it waits for something only the user can do, stop at once. Do not change files, do not look for the code elsewhere and do not write to colleagues. End your answer with one line: @blocked: the reason and what the user should do, in one or two sentences. The app then asks the user."

// blocked returns the reason a model gave, or an empty text.
func blocked(s string) (reason, rest string) {
	m := blockedRE.FindStringSubmatch(s)
	if m == nil {
		return "", s
	}
	if reason = strings.TrimSpace(m[1]); reason == "" {
		reason = "no reason given"
	}
	return reason, strings.TrimSpace(blockedRE.ReplaceAllString(s, ""))
}

// halt asks the user about a task that cannot go on. No other model checks it
// or takes it over, and nobody starts a new step until the user answers.
func (e *Engine) halt(ctx context.Context, who agent.Worker, id, why string, opts ...Option) (string, error) {
	e.gate.Lock()
	defer e.gate.Unlock()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	e.bad(who.Label(), "%s is stopped: %s", id, why)
	a, err := e.choose(ctx, string(who), id+" cannot go on", agent.Clean(why),
		append([]Option{{optStop, "unfinished work is kept, /execute continues later"}}, opts...)...)
	if err != nil {
		return "", err
	}
	if a == "" || a == optStop {
		e.Stop()
		return "", context.Canceled
	}
	return a, nil
}
