package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ClaudeCLI drives Claude Code in stream-json mode.
type ClaudeCLI struct{ Bin string }

type claudeUsage struct {
	Input       int `json:"input_tokens"`
	CacheCreate int `json:"cache_creation_input_tokens"`
	CacheRead   int `json:"cache_read_input_tokens"`
	Output      int `json:"output_tokens"`
}

func (u claudeUsage) total() int { return u.Input + u.CacheCreate + u.Output }

type claudeMsg struct {
	Type      string  `json:"type"`
	Subtype   string  `json:"subtype"`
	SessionID string  `json:"session_id"`
	Parent    *string `json:"parent_tool_use_id"`
	IsError   bool    `json:"is_error"`
	Result    string  `json:"result"`
	Errors    []any   `json:"errors"`
	Usage     claudeUsage
	Message   struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	Event struct {
		Type    string `json:"type"`
		Message struct {
			Usage claudeUsage `json:"usage"`
		} `json:"message"`
		Usage claudeUsage `json:"usage"`
		Delta struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Thinking string `json:"thinking"`
		} `json:"delta"`
	} `json:"event"`
	RateLimit struct {
		Windows map[string]struct {
			Utilization float64 `json:"utilization"`
			ResetsAt    int64   `json:"resetsAt"`
		} `json:"unifiedWindows"`
	} `json:"rate_limit_info"`
	RequestID string `json:"request_id"`
	Request   struct {
		Subtype string          `json:"subtype"`
		Tool    string          `json:"tool_name"`
		Input   json.RawMessage `json:"input"`
	} `json:"request"`
}

type claudeBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

func claudeArgs(r Request) []string {
	mode := "manual"
	if r.Edit && !r.Ask {
		mode = "acceptEdits"
	}
	// Every extra tool makes starting an agent more expensive, so it gets only what it needs.
	tools := "Bash,Read,Grep,Glob"
	if r.Edit {
		tools += ",Edit,Write"
	}
	if r.Web {
		tools += ",WebSearch,WebFetch"
	}
	a := []string{
		"-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--include-partial-messages",
		"--permission-prompt-tool", "stdio", "--permission-mode", mode,
		"--strict-mcp-config",
		// settings of a foreign project are not loaded and hooks do not run
		"--setting-sources", "user", "--settings", `{"disableAllHooks":true}`,
		"--tools", tools,
	}
	if r.Model != "" {
		a = append(a, "--model", r.Model)
	}
	if r.Effort != "" {
		a = append(a, "--effort", r.Effort)
	}
	if r.Session != "" {
		a = append(a, "--resume", r.Session)
	}
	return a
}

// toolDetail picks the tool parameter worth showing.
func toolDetail(raw json.RawMessage, keys ...string) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

var claudeKeys = []string{"command", "file_path", "notebook_path", "pattern", "url", "query", "path", "description"}

func claudePerm(tool string, input json.RawMessage) PermRequest {
	p := PermRequest{Tool: tool, Detail: Clean(toolDetail(input, claudeKeys...))}
	switch tool {
	case "Bash":
		p.Kind = PermCommand
	case "Edit", "Write", "NotebookEdit":
		p.Kind = PermEdit
	case "Read", "Grep", "Glob", "WebSearch", "WebFetch":
		p.Kind = PermRead
	}
	if p.Detail == "" {
		p.Detail = oneLine(string(input))
	}
	return p
}

func (c ClaudeCLI) bin() string {
	if c.Bin != "" {
		return c.Bin
	}
	return "claude"
}

func (c ClaudeCLI) Run(ctx context.Context, r Request, ev OnEvent, perm OnPerm) (Result, error) {
	p, err := start(ctx, r.Dir, r.Temp, c.bin(), claudeArgs(r)...)
	if err != nil {
		return Result{}, err
	}
	defer p.stop()
	if err := p.send(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": r.Prompt}}); err != nil {
		return Result{}, p.exitError(ctx, err)
	}
	st := claudeState{p: p, ev: ev, perm: perm, cancels: map[string]context.CancelFunc{}, commands: map[string]string{}}
	for {
		b, err := p.read()
		if err != nil {
			return Result{Session: st.session, Tokens: st.tokens, Wrote: st.wrote, Context: st.context}, p.exitError(ctx, err)
		}
		if res, done, err := st.handle(ctx, b); done {
			return res, err
		}
	}
}

type claudeState struct {
	p       *proc
	ev      OnEvent
	perm    OnPerm
	session string
	tokens  int
	wrote   int
	context int
	mu      sync.Mutex
	cancels map[string]context.CancelFunc
	// shell commands by tool call, needed to read their results
	commands map[string]string
}

// resultText returns a tool result, which is either text or a list of blocks.
func resultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	json.Unmarshal(raw, &blocks)
	for _, b := range blocks {
		s += b.Text + "\n"
	}
	return s
}

func (s *claudeState) handle(ctx context.Context, b []byte) (Result, bool, error) {
	var m claudeMsg
	if json.Unmarshal(b, &m) != nil {
		return Result{}, false, nil
	}
	if m.SessionID != "" && m.SessionID != s.session {
		s.session = m.SessionID
		s.ev(Event{Type: EvSession, Text: s.session})
	}
	main := m.Parent == nil
	switch m.Type {
	case "stream_event":
		switch m.Event.Type {
		case "message_start":
			u := m.Event.Message.Usage
			s.tokens += u.Input + u.CacheCreate
			if main {
				s.context = u.Input + u.CacheCreate + u.CacheRead
				s.ev(Event{Type: EvText, Text: "\n"})
			}
		case "message_delta":
			s.tokens += m.Event.Usage.Output
			s.wrote += m.Event.Usage.Output
			if main {
				s.context += m.Event.Usage.Output
			}
		case "content_block_delta":
			if main && m.Event.Delta.Type == "text_delta" {
				s.ev(Event{Type: EvText, Text: Clean(m.Event.Delta.Text)})
			}
			if m.Event.Delta.Type == "thinking_delta" {
				s.ev(Event{Type: EvThink, Text: m.Event.Delta.Thinking})
			}
			return Result{}, false, nil
		default:
			return Result{}, false, nil
		}
		s.ev(Event{Type: EvTokens, Tokens: s.tokens, Wrote: s.wrote})
	case "assistant", "user":
		var blocks []claudeBlock
		if json.Unmarshal(m.Message.Content, &blocks) != nil {
			break
		}
		for _, bl := range blocks {
			switch bl.Type {
			case "tool_use":
				st := claudeStep(bl.Name, bl.Input)
				if bl.Name == "Bash" {
					s.commands[bl.ID] = toolDetail(bl.Input, "command")
				}
				s.ev(Event{Type: EvToolStart, ToolID: bl.ID, Tool: bl.Name, Detail: st.title, Sub: st.sub})
			case "tool_result":
				res, ok := outcome(s.commands[bl.ToolUseID], resultText(bl.Content), !bl.IsError)
				s.ev(Event{Type: EvToolEnd, ToolID: bl.ToolUseID, OK: ok, Detail: res})
			}
		}
	case "rate_limit_event":
		l := &Limits{}
		for k, w := range m.RateLimit.Windows {
			win := Window{Known: true, Used: w.Utilization, Reset: time.Unix(w.ResetsAt, 0)}
			switch k {
			case "five_hour":
				l.FiveHour = win
			case "seven_day":
				l.Week = win
			}
		}
		s.ev(Event{Type: EvLimits, Limits: l})
	case "control_cancel_request":
		s.mu.Lock()
		if c := s.cancels[m.RequestID]; c != nil {
			c()
		}
		s.mu.Unlock()
	case "control_request":
		s.control(ctx, m)
	case "result":
		res := Result{Text: Clean(m.Result), Session: s.session, Tokens: m.Usage.total(), Wrote: m.Usage.Output, Context: s.context}
		s.ev(Event{Type: EvTokens, Tokens: res.Tokens, Wrote: res.Wrote})
		if m.IsError || m.Subtype != "success" {
			msg := res.Text
			if msg == "" && len(m.Errors) > 0 {
				msg = oneLine(fmt.Sprint(m.Errors...))
			}
			if msg == "" {
				msg = "Claude ended with error " + m.Subtype
			}
			return res, true, errors.New(msg)
		}
		return res, true, nil
	}
	return Result{}, false, nil
}

func (s *claudeState) control(ctx context.Context, m claudeMsg) {
	if m.Request.Subtype != "can_use_tool" {
		s.p.send(map[string]any{"type": "control_response", "response": map[string]any{
			"subtype": "error", "request_id": m.RequestID, "error": "not supported"}})
		return
	}
	cctx, cancel := context.WithCancel(ctx)
	s.mu.Lock()
	s.cancels[m.RequestID] = cancel
	s.mu.Unlock()
	go func() {
		defer cancel()
		resp := map[string]any{"behavior": "deny", "message": "The user did not allow this action. Try another way, or say what you need."}
		if s.perm(cctx, claudePerm(m.Request.Tool, m.Request.Input)) {
			resp = map[string]any{"behavior": "allow", "updatedInput": m.Request.Input}
		}
		if cctx.Err() == nil {
			s.p.send(map[string]any{"type": "control_response", "response": map[string]any{
				"subtype": "success", "request_id": m.RequestID, "response": resp}})
		}
		s.mu.Lock()
		delete(s.cancels, m.RequestID)
		s.mu.Unlock()
	}()
}

// query asks claude a control question that uses no tokens.
func (c ClaudeCLI) query(ctx context.Context, subtype string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	p, err := start(ctx, "", "", c.bin(), "-p", "--input-format", "stream-json", "--output-format", "stream-json",
		"--verbose", "--strict-mcp-config", "--setting-sources", "user", "--settings", `{"disableAllHooks":true}`)
	if err != nil {
		return err
	}
	defer p.stop()
	ask := func(what string) error {
		return p.send(map[string]any{"type": "control_request", "request_id": what, "request": map[string]any{"subtype": what}})
	}
	err = ask("initialize")
	if err == nil && subtype != "initialize" {
		err = ask(subtype)
	}
	if err != nil {
		return p.exitError(ctx, err)
	}
	for {
		b, err := p.read()
		if err != nil {
			return p.exitError(ctx, err)
		}
		var m struct {
			Type     string `json:"type"`
			Response struct {
				RequestID string          `json:"request_id"`
				Error     string          `json:"error"`
				Response  json.RawMessage `json:"response"`
			} `json:"response"`
		}
		if json.Unmarshal(b, &m) != nil || m.Type != "control_response" || m.Response.RequestID != subtype {
			continue
		}
		if m.Response.Error != "" {
			return errors.New(m.Response.Error)
		}
		return json.Unmarshal(m.Response.Response, out)
	}
}

func (c ClaudeCLI) Limits(ctx context.Context) (Limits, error) {
	type win *struct {
		Utilization float64   `json:"utilization"`
		ResetsAt    time.Time `json:"resets_at"`
	}
	var r struct {
		RateLimits struct {
			FiveHour win `json:"five_hour"`
			SevenDay win `json:"seven_day"`
		} `json:"rate_limits"`
	}
	if err := c.query(ctx, "get_usage", &r); err != nil {
		return Limits{}, err
	}
	conv := func(w win) Window {
		if w == nil {
			return Window{}
		}
		return Window{Known: true, Used: w.Utilization / 100, Reset: w.ResetsAt}
	}
	return Limits{FiveHour: conv(r.RateLimits.FiveHour), Week: conv(r.RateLimits.SevenDay)}, nil
}

func (c ClaudeCLI) Models(ctx context.Context) ([]string, error) {
	var r struct {
		Models []struct {
			Value string `json:"value"`
		} `json:"models"`
	}
	if err := c.query(ctx, "initialize", &r); err != nil {
		return nil, err
	}
	var out []string
	for _, m := range r.Models {
		out = append(out, m.Value)
	}
	return out, nil
}
