package engine

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

const (
	maxMessages = 12 // between models for one message of the user
	maxDepth    = 3  // how long a chain of models asking each other can be
)

// letter is a message of the user on its way to one or more models.
type letter struct {
	to         []agent.Worker
	role, text string
}

// Chat sends a message to one or more models and continues the earlier
// conversation. They answer one after another, so each knows the answers
// before. While the models work, the message waits for the next step.
func (e *Engine) Chat(to []agent.Worker, role, text string) error {
	e.hear(text)
	name := "all"
	if len(to) == 1 {
		name = to[0].Label()
	}
	busy := e.Busy()
	e.log("You", name, "%s", text)
	e.mu.Lock()
	e.queue = append(e.queue, letter{to, role, text})
	e.mu.Unlock()
	if busy {
		e.emit(FlashMsg{"delivered after the current step · start with ! to interrupt right away"})
	}
	e.deliver()
	return nil
}

// FlashMsg is a short notice that does not belong to the conversation.
type FlashMsg struct{ Text string }

// deliver starts handing over waiting messages unless something already runs.
func (e *Engine) deliver() {
	e.mu.Lock()
	n := len(e.queue)
	e.mu.Unlock()
	if n == 0 {
		return
	}
	e.start(func(ctx context.Context) error {
		e.emit(PhaseMsg{"chat"})
		for {
			e.mu.Lock()
			if len(e.queue) == 0 {
				e.mu.Unlock()
				return nil
			}
			l := e.queue[0]
			e.queue = e.queue[1:]
			e.mu.Unlock()
			for _, w := range l.to {
				left := maxMessages
				_, err := e.converse(ctx, talker{who: w}, l.role, l.text, &left)
				if err != nil && (ctx.Err() != nil || len(l.to) == 1) {
					return err
				}
				if err != nil { // the others can still answer
					e.bad(w.Label(), "could not answer: %s", firstLine(err.Error()))
				}
			}
		}
	})
}

// waiting takes messages the user wrote to this model in the meantime.
func (e *Engine) waiting(w agent.Worker) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out string
	var rest []letter
	for _, l := range e.queue {
		if len(l.to) == 1 && l.to[0] == w && l.role == "" {
			out += "\n\nMeanwhile the user wrote to you:\n" + l.text
		} else {
			rest = append(rest, l)
		}
	}
	e.queue = rest
	return out
}

// talker is a model in a conversation and the colleagues waiting for it.
type talker struct {
	who   agent.Worker
	chain []agent.Worker
}

// to is who gets the answer.
func (t talker) to() string {
	if len(t.chain) == 0 {
		return ""
	}
	return t.chain[len(t.chain)-1].Label()
}

// converse lets a model answer and delivers its messages to colleagues until
// it has nothing more to send. It returns the final answer.
func (e *Engine) converse(ctx context.Context, t talker, role, text string, left *int) (string, error) {
	to := t.to()
	if to == "" {
		to = "You"
	}
	e.renew(t.who)
	prompt, last := text, false
	for {
		answer, err := e.chatTurn(ctx, t, role, prompt)
		if err != nil {
			return "", err
		}
		own, mail := e.messages(t.who, e.planDone(answer), t.chain)
		e.say(t.who.Label(), to, own)
		if len(mail) == 0 || last || len(t.chain) >= maxDepth {
			if len(t.chain) == 0 {
				if more := e.waiting(t.who); more != "" {
					prompt, last = strings.TrimSpace(more), *left == 0
					continue
				}
			}
			return own, nil
		}
		var replies strings.Builder
		for _, m := range mail {
			if *left == 0 {
				fmt.Fprintf(&replies, "%s did not get your message, there were too many for one question.\n\n", m.to.Label())
				continue
			}
			*left--
			e.say(t.who.Label(), m.to.Label(), m.text)
			letter := letterText(t.who, m.text, len(t.chain)+1 < maxDepth)
			letter += "\nIf this is a check of their work, keep it small: " + narrowCheck
			reply, err := e.converse(ctx, talker{m.to, append(append([]agent.Worker{}, t.chain...), t.who)}, "", letter, left)
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if err != nil {
				e.bad(m.to.Label(), "could not answer: %s", firstLine(err.Error()))
				reply = "(could not answer: " + firstLine(err.Error()) + ")"
			}
			fmt.Fprintf(&replies, "%s replied to you:\n%s\n\n", m.to.Label(), reply)
		}
		prompt = replies.String() + "Continue with what " + person(to) + " wanted. You can write to colleagues again if something is still open. The user already sees these replies, so do not repeat them, only say what follows from them."
		if last = *left == 0; last {
			prompt += " Do not send any more messages, finish with what you have."
		}
		if len(t.chain) == 0 {
			prompt += e.waiting(t.who)
		}
	}
}

func letterText(from agent.Worker, text string, more bool) string {
	s := from.Label() + ", your colleague, writes to you. This is not the user:\n" + text +
		"\n\nYour answer goes back to " + from.Label() + ", the user can read it too. Answer to the point, and if they ask for work, do it and say what you did."
	if more {
		return s + " If you need someone else for it, you can write to them the same way."
	}
	return s + " This time do not send messages to others."
}

// PlanRE finds lines that mark a task of the plan as done.
var PlanRE = regexp.MustCompile(`(?mi)^[ \t>*-]*@plan:?\*{0,2}:?[ \t]*([A-Z]\d+)[ \t]+(?:done|hotovo)[ \t.*]*$\n?`)

// planDone marks tasks that were finished in the conversation, so that
// /execute does not do them again, and returns the answer without those lines.
func (e *Engine) planDone(s string) string {
	found := PlanRE.FindAllStringSubmatch(s, -1)
	if len(found) == 0 {
		return s
	}
	if pl, err := e.P.LoadPlan(); err == nil {
		for _, m := range found {
			id := strings.ToUpper(m[1])
			for _, t := range pl.Tasks {
				if t.ID != id || t.Done {
					continue
				}
				if err := e.P.MarkDone(id); err != nil {
					e.bad("qrt", "could not save the status of %s to the plan: %v", id, err)
				} else {
					e.log("qrt", "", "%s is marked as done in the plan", id)
				}
			}
		}
	}
	return PlanRE.ReplaceAllString(s, "")
}

type message struct {
	to   agent.Worker
	text string
}

// MailRE finds lines that address a colleague, such as "@helium: hello".
var MailRE = regexp.MustCompile(`(?mi)^[ \t>*-]*@(opus|neon|sonnet|helium|all|team)\*{0,2}:\*{0,2}[ \t]*`)

// messages splits an answer into the part for the reader and messages to
// colleagues. Those who wait for this answer read it anyway.
func (e *Engine) messages(me agent.Worker, s string, chain []agent.Worker) (string, []message) {
	at := MailRE.FindAllStringSubmatchIndex(s, -1)
	if len(at) == 0 {
		return s, nil
	}
	own := s[:at[0][0]]
	var out []message
	for i, m := range at {
		end := len(s)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		text := strings.TrimSpace(s[m[1]:end])
		if text == "" {
			continue
		}
		to := e.config().Members()
		if w, ok := agent.ParseWorker(s[m[2]:m[3]]); ok {
			to = []agent.Worker{w}
		}
		for _, w := range to {
			switch {
			case slices.Contains(chain, w):
				if len(to) == 1 {
					own += text + "\n"
				}
			case w != me && e.on(w):
				out = append(out, message{w, text})
			}
		}
	}
	return own, out
}

// consult lets a model that works on a task ask its colleagues.
func (e *Engine) consult(ctx context.Context, work *turn, res agent.Result) (agent.Result, error) {
	for {
		left := maxAdvice - work.asked
		if why, _ := blocked(res.Text); why != "" {
			return res, nil // the user decides, not the colleagues
		}
		own, mail := e.messages(work.who, res.Text, nil)
		res.Text = own
		if len(mail) == 0 || left <= 0 {
			return res, nil
		}
		me := work.who.Label()
		e.say(me, "", own)
		var replies strings.Builder
		for _, m := range mail {
			if left == 0 {
				fmt.Fprintf(&replies, "%s did not get your message, there were too many.\n\n", m.to.Label())
				continue
			}
			left--
			work.asked++
			e.say(me, m.to.Label(), m.text)
			r, err := e.run(ctx, turn{who: m.to, web: true, dir: work.dir, id: work.id, task: "Advice for " + me + " on " + work.id, to: me, recall: true,
				with:   me + " is working on this task in the current folder and waits for your answer.",
				prompt: letterText(work.who, m.text, false) + " Their unfinished work is in the current folder, do not change files.\n\nTheir task:\n" + work.brief})
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if err != nil {
				e.bad(m.to.Label(), "could not answer: %s", firstLine(err.Error()))
				r.Text = "(could not answer: " + firstLine(err.Error()) + ")"
			}
			e.say(m.to.Label(), me, r.Text)
			fmt.Fprintf(&replies, "%s replied to you:\n%s\n\n", m.to.Label(), r.Text)
		}
		work.session = res.Session
		work.prompt = replies.String() + "Continue with your task. " + updates
		var err error
		if res, err = e.attempt(ctx, work); err != nil {
			return res, err
		}
	}
}

// chatTurn is one answer of one model.
func (e *Engine) chatTurn(ctx context.Context, who talker, role, text string) (string, error) {
	w := who.who
	ask := e.config().Permissions == project.PermAsk
	t := turn{who: w, web: true, role: role, dir: e.P.Dir, edit: true, confirm: ask, chat: true, to: who.to()}
	t.task = "Chat with you"
	if t.to != "" {
		t.task = "Answering " + t.to
	}
	for again := false; ; {
		t.prompt = e.context(w) + text
		e.mu.Lock()
		t.session = e.mem.Chat[w]
		old := e.restored[w]
		delete(e.restored, w)
		e.mu.Unlock()
		var answer string
		var err error
		if ask && w.Kind() == agent.Gemini {
			t.confirm = false
			answer, err = e.chatIsolated(ctx, t)
		} else {
			answer, err = e.answer(ctx, t)
		}
		var stuck stuckError
		if errors.As(err, &stuck) && !again {
			old, again = true, true // a clean start gets it out of the loop
		}
		if err == nil || !old || ctx.Err() != nil {
			return answer, err
		}
		// the app no longer has the session from last time, start a new one
		// from the stored conversation
		e.mu.Lock()
		e.forget(w)
		e.mu.Unlock()
	}
}

// unlearn makes the model get the introduction and the conversation again.
func (e *Engine) unlearn(w agent.Worker) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.mem.Told, w)
	delete(e.mem.Heard, w)
	e.saveMemory()
}

func (e *Engine) answer(ctx context.Context, t turn) (string, error) {
	e.mu.Lock()
	e.mem.Open[t.who] = true
	e.saveMemory()
	e.mu.Unlock()
	res, err := e.run(ctx, t)
	e.mu.Lock()
	if res.Session != "" {
		e.mem.Chat[t.who] = res.Session
	}
	if res.Context > 0 || err == nil {
		e.mem.Size[t.who] = res.Context
	}
	e.mem.Last[t.who] = time.Now()
	if err == nil {
		delete(e.mem.Open, t.who)
	} else if ctx.Err() == nil {
		e.restored[t.who] = true // the session may be broken, the next failure drops it
	}
	lost := err != nil && e.mem.Chat[t.who] == ""
	e.saveMemory()
	e.mu.Unlock()
	if lost {
		e.unlearn(t.who) // it never got the introduction
	}
	return res.Text, err
}

// chatIsolated: agy writes into its folder without asking, so in ask mode it
// works in a copy and the changes move over after approval.
func (e *Engine) chatIsolated(ctx context.Context, t turn) (string, error) {
	if d, err := e.P.Dirty(ctx); err != nil {
		return "", err
	} else if len(d) > 0 {
		e.log("qrt", "", "%s", t.who.Label()+" works in a copy of the last commit and does not see uncommitted changes")
	}
	w, err := e.P.NewWorktree(ctx, "chat-gemini")
	if err != nil {
		return "", err
	}
	defer w.Remove()
	t.dir = w.Dir
	text, err := e.answer(ctx, t)
	if err != nil {
		return "", err
	}
	changed, err := w.Commit(ctx, "chat")
	if err != nil || !changed {
		return text, err
	}
	ok, err := e.approve(ctx, w, t.who, t.who.Label()+" proposes changes")
	if err != nil {
		return "", err
	}
	if !ok {
		e.log("You", t.who.Label(), "changes rejected")
		return text + "\n(The user rejected the file changes.)", nil
	}
	return text, w.Apply(ctx)
}

func (e *Engine) approve(ctx context.Context, w *project.Worktree, k agent.Worker, title string) (bool, error) {
	diff, err := w.Diff(ctx)
	if err != nil {
		return false, err
	}
	a, err := e.choose(ctx, string(k), title+" · "+w.Stat(ctx), clip(agent.Clean(diff), 200000),
		Option{"Accept", "the changes move into the project"}, Option{"Reject", "the project stays as it is"})
	return a == "Accept", err
}

// Custom runs a custom project command.
func (e *Engine) Custom(d project.Doc, focus agent.Worker, args string) error {
	k, ok := d.Agent()
	if !ok {
		k = focus
	}
	text := d.Body
	if strings.Contains(text, "$ARGS") {
		text = strings.ReplaceAll(text, "$ARGS", args)
	} else if args != "" {
		text += "\n\n" + args
	}
	return e.Chat([]agent.Worker{e.available(k)}, d.Meta["role"], text)
}
