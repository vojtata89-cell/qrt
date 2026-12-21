package engine

import (
	"bufio"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

// Said is one message of the shared conversation. Planning, chat and work on
// tasks all write into the same one, so every model can know what the others
// and the user talked about. It is stored and survives closing the app.
type Said struct {
	At   time.Time `json:"at"`
	From string    `json:"from"` // "You" is the user
	To   string    `json:"to,omitempty"`
	Text string    `json:"text"`
	Bad  bool      `json:"bad,omitempty"`
}

const (
	keepTalk    = 400  // messages kept in memory
	recentTalk  = 24   // messages a model gets at most
	longMessage = 1500 // a longer one is shortened for the others
	ownMessage  = 4000 // more is kept for the one who wrote or got it
	allTalk     = 14000
)

// memory is what is stored about the conversations of single models.
type memory struct {
	Chat  map[agent.Worker]string    `json:"chat"`  // sessions of claude and agy
	Heard map[agent.Worker]time.Time `json:"heard"` // until when each knows the conversation
	Told  map[agent.Worker]string    `json:"told"`  // the last introduction each got
	Size  map[agent.Worker]int       `json:"size"`  // how long the session is, in tokens
	Last  map[agent.Worker]time.Time `json:"last"`  // when it was last used
	Open  map[agent.Worker]bool      `json:"open"`  // the last turn did not get to its end
}

func newMemory() memory {
	return memory{map[agent.Worker]string{}, map[agent.Worker]time.Time{}, map[agent.Worker]string{},
		map[agent.Worker]int{}, map[agent.Worker]time.Time{}, map[agent.Worker]bool{}}
}

const (
	hugeSession = 200_000 // tokens, from here on every step is expensive
	longSession = 60_000  // too much to load again after the app forgot it
	coldAfter   = time.Hour
	// Gemini forgets a loaded conversation within two minutes, then all of it
	// is paid for again
	coldGemini = 2 * time.Minute
	longGemini = 100_000
)

// renew starts a new conversation for a model whose old one became too long.
// Every step pays for the whole length, and after a while it is even loaded
// from scratch. The model gets the introduction and the shared conversation.
func (e *Engine) renew(w agent.Worker) {
	e.mu.Lock()
	size, known := e.mem.Size[w]
	old := e.mem.Chat[w] != "" && !e.mem.Open[w] &&
		(!known || size > hugeSession || (size > longSession && time.Since(e.mem.Last[w]) > coldAfter) ||
			(w.Kind() == agent.Gemini && size > longGemini && time.Since(e.mem.Last[w]) > coldGemini))
	if old {
		e.forget(w)
	}
	e.mu.Unlock()
	if old {
		e.emit(LogMsg{From: "qrt", Text: w.Label() + " starts a new conversation to save the limit, the old one got too long. It knows what was said."})
	}
}

// forget drops the session of a model. Call it with the lock held.
func (e *Engine) forget(w agent.Worker) {
	delete(e.mem.Chat, w)
	delete(e.mem.Told, w)
	delete(e.mem.Heard, w)
	delete(e.mem.Size, w)
	delete(e.mem.Open, w)
	delete(e.restored, w)
	e.saveMemory()
}

func (e *Engine) loadMemory() {
	e.mem = newMemory()
	e.restored = map[agent.Worker]bool{}
	if b, err := os.ReadFile(e.P.StatePath("state.json")); err == nil {
		var m memory
		if json.Unmarshal(b, &m) == nil {
			maps.Copy(e.mem.Chat, m.Chat)
			maps.Copy(e.mem.Heard, m.Heard)
			maps.Copy(e.mem.Told, m.Told)
			maps.Copy(e.mem.Size, m.Size)
			maps.Copy(e.mem.Last, m.Last)
			maps.Copy(e.mem.Open, m.Open)
		}
	}
	for w := range e.mem.Chat {
		e.restored[w] = true
	}
	f, err := os.Open(e.P.StatePath("talk.jsonl"))
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		var s Said
		if json.Unmarshal(sc.Bytes(), &s) == nil && s.Text != "" {
			e.talk = append(e.talk, s)
		}
	}
	e.talk = e.talk[max(0, len(e.talk)-keepTalk):]
}

// saveMemory must be called with the lock held.
func (e *Engine) saveMemory() {
	if b, err := json.Marshal(e.mem); err == nil {
		project.WriteFile(e.P.StatePath("state.json"), b)
	}
}

// Talk returns the stored conversation.
func (e *Engine) Talk() []Said {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Said(nil), e.talk...)
}

// ForgetChat starts new conversations. The old one stays in a file.
func (e *Engine) ForgetChat() {
	e.mu.Lock()
	defer e.mu.Unlock()
	os.Rename(e.P.StatePath("talk.jsonl"), e.P.StatePath("talk.old.jsonl"))
	os.Remove(e.P.StatePath("state.json"))
	e.talk = nil
	e.mem = newMemory()
	e.restored = map[agent.Worker]bool{}
}

// say adds a message to the shared conversation without showing it, because
// the user has already seen it as it was written.
func (e *Engine) say(from, to, text string) { e.remember(Said{From: from, To: to, Text: text}) }

func (e *Engine) remember(s Said) {
	if s.Text = strings.TrimSpace(s.Text); s.Text == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	s.At = time.Now()
	if n := len(e.talk); n > 0 && !s.At.After(e.talk[n-1].At) {
		s.At = e.talk[n-1].At.Add(time.Microsecond)
	}
	e.talk = append(e.talk, s)
	e.talk = e.talk[max(0, len(e.talk)-keepTalk):]
	appendJSON(e.P.StatePath("talk.jsonl"), s)
}

func appendJSON(path string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(b, '\n'))
}

func person(s string) string {
	if s == "You" {
		return "the user"
	}
	return s
}

// digest writes down messages for a model, the newest ones win when there is
// too much. Call it with the lock held.
func (e *Engine) digest(news []Said, me agent.Worker) string {
	if len(news) == 0 {
		return ""
	}
	var out []string
	size, i := 0, len(news)
	for i > 0 && len(out) < recentTalk {
		s := news[i-1]
		to := ""
		if s.To != "" {
			to = " to " + person(s.To)
		}
		limit := longMessage
		if s.From == me.Label() || s.To == me.Label() {
			limit = ownMessage
		}
		l := fmt.Sprintf("[%s, %s%s] %s", s.At.Format("Jan 2 15:04"), person(s.From), to, clip(s.Text, limit))
		if size += len(l); size > allTalk && len(out) > 0 {
			break
		}
		out = append(out, l)
		i--
	}
	var b strings.Builder
	if i > 0 {
		fmt.Fprintf(&b, "(%d older messages left out)\n", i)
	}
	for j := len(out) - 1; j >= 0; j-- {
		b.WriteString(out[j] + "\n")
	}
	fmt.Fprintf(&b, "(The whole conversation is in %s, one JSON message per line. Open it only when someone refers to something you do not see here, and then search it instead of reading it all.)\n", e.P.StatePath("talk.jsonl"))
	return b.String()
}

// context is what a model must know before it reads a message in the chat:
// where it is, when that changed, and what was said since it spoke last.
func (e *Engine) context(w agent.Worker) string {
	about := e.about(w)
	next := e.nextImage()
	e.mu.Lock()
	since := e.mem.Heard[w]
	if e.mem.Chat[w] == "" {
		since = time.Time{}
	}
	e.mu.Unlock()
	notes := e.notesText(e.P.Dir, w, since, nil)
	e.mu.Lock()
	defer e.mu.Unlock()
	var b strings.Builder
	if e.mem.Told[w] != about {
		b.WriteString(about + "\n\n")
		e.mem.Told[w] = about
	}
	b.WriteString(next + "\n\n")
	fresh := e.mem.Chat[w] == ""
	if e.mem.Open[w] && !fresh {
		b.WriteString("Your last turn was interrupted before you finished: the user stopped it or the app was closed. What you changed in files stayed. If you continue that work, look at git status first and do not start over.\n\n")
	}
	var news []Said
	for _, s := range e.talk {
		// its own messages it remembers itself, unless it starts from scratch
		if s.At.After(e.mem.Heard[w]) && (fresh || (s.From != w.Label() && s.To != w.Label())) {
			news = append(news, s)
		}
	}
	e.mem.Heard[w] = time.Now()
	if d := e.digest(news, w); d != "" {
		b.WriteString("The shared conversation since your last message. It covers planning, chat and work on tasks:\n" + d + "\n")
	}
	if notes != "" {
		b.WriteString(notes + "\n")
	}
	if b.Len() > 0 {
		b.WriteString("The message for you:\n")
	}
	return b.String()
}
