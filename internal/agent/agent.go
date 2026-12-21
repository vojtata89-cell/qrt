// Package agent runs the installed claude and agy apps and turns their
// output into shared events.
package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/charmbracelet/x/ansi"
)

type Kind string

const (
	Claude Kind = "claude"
	Gemini Kind = "gemini"
)

// Other returns the other app.
func (k Kind) Other() Kind {
	if k == Claude {
		return Gemini
	}
	return Claude
}

func (k Kind) Label() string {
	if k == Claude {
		return "Claude"
	}
	return "Gemini"
}

// ParseKind recognizes an app name, including nicknames.
func ParseKind(s string) (Kind, bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "claude", "c":
		return Claude, true
	case "gemini", "agy", "antigravity", "g":
		return Gemini, true
	}
	return "", false
}

type EventType int

const (
	EvText EventType = iota
	EvToolStart
	EvToolEnd
	EvTokens
	EvLimits
	EvSession // the conversation has begun, Text is its id
	EvThink   // a piece of thinking, never shown
)

type Event struct {
	Type   EventType
	Text   string // EvText: next piece of text
	ToolID string
	Tool   string
	Detail string // EvToolStart: what happens, in words; EvToolEnd: the outcome
	Sub    string // EvToolStart: specifics, such as the test command
	OK     bool
	Tokens int // EvTokens: tokens used in this turn
	Wrote  int // EvTokens: how many of them the model wrote itself
	Limits *Limits
}

// Window is one limit window, Used is 0 to 1.
type Window struct {
	Known bool
	Used  float64
	Reset time.Time
}

// At is how much of the window is used at a time, after its reset nothing is.
func (w Window) At(now time.Time) float64 {
	if !w.Known || (!w.Reset.IsZero() && now.After(w.Reset)) {
		return 0
	}
	return w.Used
}

type Limits struct{ FiveHour, Week Window }

// With returns the limits updated by newer ones, what those do not know stays.
func (l Limits) With(n Limits) Limits {
	if n.FiveHour.Known {
		l.FiveHour = n.FiveHour
	}
	if n.Week.Known {
		l.Week = n.Week
	}
	return l
}

// Used is how used up the fuller of the two windows is.
func (l Limits) Used() float64 { return max(l.FiveHour.At(time.Now()), l.Week.At(time.Now())) }

type PermKind int

const (
	PermOther PermKind = iota
	PermRead
	PermEdit
	PermCommand
)

type PermRequest struct {
	Kind   PermKind
	Tool   string
	Detail string // command, path or another description
}

type Request struct {
	Dir     string
	Prompt  string
	Model   string
	Effort  string // Claude only, Gemini has the level in its model name
	Session string
	Temp    string // folder for temporary files, the app cleans it
	Edit    bool   // may change files
	Ask     bool   // ask before every file change
	Web     bool   // may search the web
}

type Result struct {
	Text    string
	Session string
	Tokens  int
	Wrote   int // tokens the model wrote, the rest it read
	Context int // how long the whole conversation is now
}

type (
	OnEvent func(Event)
	OnPerm  func(context.Context, PermRequest) bool
)

type Agent interface {
	Run(ctx context.Context, r Request, ev OnEvent, perm OnPerm) (Result, error)
	Limits(ctx context.Context) (Limits, error)
	Models(ctx context.Context) ([]string, error)
}

// Clean removes control characters so an agent cannot break the screen.
func Clean(s string) string {
	s = ansi.Strip(s)
	return strings.Map(func(r rune) rune {
		if r == '\n' {
			return r
		}
		if r == '\t' {
			return ' '
		}
		if r < 32 || (r >= 0x7f && r < 0xa0) || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return -1
		}
		return r
	}, s)
}

func oneLine(s string) string { return strings.Join(strings.Fields(Clean(s)), " ") }

// childEnv drops API keys so the app login is always used, and variables
// that would tell claude it runs inside another session.
func childEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "GEMINI_API_KEY", "GOOGLE_API_KEY", "CLAUDECODE":
			continue
		}
		if strings.HasPrefix(k, "CLAUDE_CODE_") && k != "CLAUDE_CODE_OAUTH_TOKEN" {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// proc is a child process that speaks JSON lines.
type proc struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Reader
	mu     sync.Mutex
	errBuf tail
	once   sync.Once
	ended  chan struct{} // closed when the process has ended and stderr is read
}

// wait returns a channel that closes once the process has ended.
func (p *proc) wait() <-chan struct{} {
	p.once.Do(func() {
		go func() {
			p.cmd.Wait()
			close(p.ended)
		}()
	})
	return p.ended
}

type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(Clean(string(t.b)))
}

func start(ctx context.Context, dir, temp, bin string, args ...string) (*proc, error) {
	p := &proc{cmd: exec.CommandContext(ctx, bin, args...), ended: make(chan struct{})}
	p.cmd.Dir = dir
	p.cmd.Env = childEnv()
	if temp != "" {
		p.cmd.Env = append(p.cmd.Env, "TMPDIR="+temp)
	}
	p.cmd.Stderr = &p.errBuf
	p.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	p.cmd.Cancel = func() error { return syscall.Kill(-p.cmd.Process.Pid, syscall.SIGTERM) }
	p.cmd.WaitDelay = 2 * time.Second
	var err error
	if p.in, err = p.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p.out = bufio.NewReaderSize(out, 1<<16)
	if err := p.cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("%s is not installed", bin)
		}
		return nil, err
	}
	return p, nil
}

func (p *proc) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err = p.in.Write(append(b, '\n'))
	return err
}

// read returns the next line that looks like JSON.
func (p *proc) read() ([]byte, error) {
	for {
		b, err := p.out.ReadBytes('\n')
		if len(b) > 0 && b[0] == '{' {
			return b, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// stop lets the process finish and kills its whole group after a while.
func (p *proc) stop() {
	p.mu.Lock()
	p.in.Close()
	p.mu.Unlock()
	pid := p.cmd.Process.Pid
	term := time.AfterFunc(3*time.Second, func() { syscall.Kill(-pid, syscall.SIGTERM) })
	kill := time.AfterFunc(6*time.Second, func() { syscall.Kill(-pid, syscall.SIGKILL) })
	go io.Copy(io.Discard, p.out)
	<-p.wait()
	term.Stop()
	kill.Stop()
	// clean up children that outlived the main process
	syscall.Kill(-pid, syscall.SIGKILL)
}

func (p *proc) exitError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// the reason may still be on its way when the output has already ended
	select {
	case <-p.wait():
	case <-time.After(2 * time.Second):
	}
	if s := p.errBuf.String(); s != "" {
		return errors.New(s)
	}
	if err == io.EOF {
		return errors.New("the app exited before it answered")
	}
	return err
}
