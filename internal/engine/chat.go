package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"qrt/internal/agent"
	"qrt/internal/project"
)

// said is one message of the shared conversation.
type said struct {
	from, to string
	text     string
}

const (
	maxMessages = 8 // between models for one message of the user
	recentTalk  = 12
)

// Chat sends a message to one or more models and continues the earlier
// conversation. They answer one after another, so each knows the answers before.
func (e *Engine) Chat(to []agent.Worker, role, text string) error {
	return e.start(func(ctx context.Context) error {
		e.emit(PhaseMsg{"chat"})
		e.hear(text)
		name := "all"
		if len(to) == 1 {
			name = to[0].Label()
		}
		e.log("You", name, "%s", text)
		for i, w := range to {
			if i == 0 {
				e.say("the user", name, text)
			}
			if err := e.converse(ctx, w, role, text); err != nil {
				return err
			}
		}
		return nil
	})
}

// converse lets a model answer and delivers its messages to colleagues until
// it has nothing more to send.
func (e *Engine) converse(ctx context.Context, w agent.Worker, role, text string) error {
	prompt, sent := text, 0
	for {
		answer, err := e.chatTurn(ctx, w, role, prompt)
		if err != nil {
			return err
		}
		own, mail := e.messages(w, answer)
		e.say(w.Label(), "the user", own)
		if len(mail) == 0 || sent >= maxMessages {
			return nil
		}
		var replies strings.Builder
		for _, m := range mail {
			if sent++; sent > maxMessages {
				fmt.Fprintf(&replies, "%s did not get your message, this was too many for one question.\n\n", m.to.Label())
				continue
			}
			reply, err := e.chatTurn(ctx, m.to, "", "Your colleague "+w.Label()+" writes to you:\n"+m.text+
				"\n\nAnswer them directly and briefly. This time do not send messages to others.")
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.say(w.Label(), m.to.Label(), m.text)
			if err != nil {
				e.bad(m.to.Label(), "could not answer: %s", firstLine(err.Error()))
				reply = "(could not answer: " + firstLine(err.Error()) + ")"
			}
			e.say(m.to.Label(), w.Label(), reply)
			fmt.Fprintf(&replies, "%s replied:\n%s\n\n", m.to.Label(), reply)
		}
		prompt = replies.String() + "Continue with what the user wanted. The user already sees these replies, so do not repeat them."
		if sent >= maxMessages {
			prompt += " Do not send any more messages, finish with what you have."
		}
	}
}

func (e *Engine) say(from, to, text string) {
	if text = strings.TrimSpace(text); text == "" {
		return
	}
	e.mu.Lock()
	e.talk = append(e.talk, said{from, to, text})
	e.mu.Unlock()
}

type message struct {
	to   agent.Worker
	text string
}

var mailRE = regexp.MustCompile(`(?mi)^[ \t>*-]*@(opus|neon|sonnet|helium)\*{0,2}:\*{0,2}[ \t]*`)

// messages splits an answer into the part for the user and messages to colleagues.
func (e *Engine) messages(me agent.Worker, s string) (string, []message) {
	at := mailRE.FindAllStringSubmatchIndex(s, -1)
	if len(at) == 0 {
		return s, nil
	}
	var out []message
	for i, m := range at {
		end := len(s)
		if i+1 < len(at) {
			end = at[i+1][0]
		}
		to, _ := agent.ParseWorker(s[m[2]:m[3]])
		text := strings.TrimSpace(s[m[1]:end])
		if to != me && text != "" && e.on(to) {
			out = append(out, message{to, text})
		}
	}
	return s[:at[0][0]], out
}

// context is what a model must know before it reads a message: where it is,
// when that changed, and what was said since it spoke last.
func (e *Engine) context(w agent.Worker) string {
	about := e.about(w)
	e.mu.Lock()
	defer e.mu.Unlock()
	var b strings.Builder
	if e.told[w] != about {
		b.WriteString(about + "\n\n")
		e.told[w] = about
	}
	var news []said
	for _, s := range e.talk[min(e.heard[w], len(e.talk)):] {
		if s.from != w.Label() && s.to != w.Label() {
			news = append(news, s)
		}
	}
	e.heard[w] = len(e.talk)
	if len(news) > recentTalk {
		news = news[len(news)-recentTalk:]
	}
	if len(news) > 0 {
		b.WriteString("Said in the shared conversation since your last message:\n")
		for _, s := range news {
			fmt.Fprintf(&b, "[%s to %s] %s\n", s.from, s.to, clip(s.text, 600))
		}
		b.WriteString("\n")
	}
	if b.Len() > 0 {
		b.WriteString("The message for you:\n")
	}
	return b.String()
}

// chatTurn is one answer of one model.
func (e *Engine) chatTurn(ctx context.Context, w agent.Worker, role, text string) (string, error) {
	ask := e.config().Permissions == project.PermAsk
	t := turn{who: w, web: true, role: role, prompt: e.context(w) + text, dir: e.P.Dir, edit: true, confirm: ask}
	e.mu.Lock()
	t.session = e.chat[w]
	e.mu.Unlock()
	if ask && w.Kind() == agent.Gemini {
		t.confirm = false
		return e.chatIsolated(ctx, t)
	}
	return e.answer(ctx, t)
}

func (e *Engine) answer(ctx context.Context, t turn) (string, error) {
	res, err := e.run(ctx, t)
	e.mu.Lock()
	defer e.mu.Unlock()
	if res.Session != "" {
		e.chat[t.who] = res.Session
	}
	if err != nil && e.chat[t.who] == "" {
		e.told[t.who], e.heard[t.who] = "", 0 // it never got the introduction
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

// ForgetChat starts new conversations.
func (e *Engine) ForgetChat() {
	e.mu.Lock()
	e.chat, e.told = map[agent.Worker]string{}, map[agent.Worker]string{}
	e.talk, e.heard = nil, map[agent.Worker]int{}
	e.mu.Unlock()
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
