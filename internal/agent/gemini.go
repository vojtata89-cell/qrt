package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// GeminiCLI drives the Antigravity CLI (agy) over the Agent Client Protocol.
type GeminiCLI struct{ Bin string }

func (g GeminiCLI) bin() string {
	if g.Bin != "" {
		return g.Bin
	}
	return "agy"
}

type rpcMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	} `json:"error"`
}

type acpTool struct {
	Update   string          `json:"sessionUpdate"`
	ID       string          `json:"toolCallId"`
	Name     string          `json:"name"`
	Kind     string          `json:"kind"`
	Title    string          `json:"title"`
	Status   string          `json:"status"`
	RawInput json.RawMessage `json:"rawInput"`
	RawOut   json.RawMessage `json:"rawOutput"`
	Content  json.RawMessage `json:"content"`
	Msg      string          `json:"messageId"`
	Used     int             `json:"used"` // length of the conversation
	Meta     struct {
		A struct {
			Usage *acpUsage `json:"turnUsage"`
		} `json:"antigravity"`
	} `json:"_meta"`
}

type acpUsage struct {
	Input  int `json:"inputTokens"`
	Output int `json:"outputTokens"`
}

func (u acpUsage) total() int { return u.Input + u.Output }

var geminiKeys = []string{"CommandLine", "Path", "Url", "Query", "query", "AbsolutePath", "SearchPath"}

func (t acpTool) detail() string {
	if d := toolDetail(t.RawInput, geminiKeys...); d != "" {
		return d
	}
	return t.Title
}

func geminiPerm(t acpTool) PermRequest {
	p := PermRequest{Tool: t.Name, Detail: Clean(t.detail())}
	switch t.Kind {
	case "execute":
		p.Kind = PermCommand
	case "edit", "delete", "move":
		p.Kind = PermEdit
	case "read", "search", "fetch", "think":
		p.Kind = PermRead
	}
	if p.Detail == "" {
		p.Detail = oneLine(string(t.RawInput))
	}
	return p
}

type acpConn struct {
	p      *proc
	ev     OnEvent
	perm   OnPerm
	nextID int
	text   strings.Builder
	msg    string
	tools  map[string]string
	usage  acpUsage // the latest numbers, an interrupted turn has no final ones
	used   int
}

func (c *acpConn) call(ctx context.Context, method string, params any, out any) error {
	c.nextID++
	id := fmt.Sprint(c.nextID)
	if err := c.p.send(map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method, "params": params}); err != nil {
		return c.p.exitError(ctx, err)
	}
	for {
		b, err := c.p.read()
		if err != nil {
			return c.p.exitError(ctx, err)
		}
		var m rpcMsg
		if json.Unmarshal(b, &m) != nil {
			continue
		}
		if m.Method != "" {
			c.incoming(ctx, m)
			continue
		}
		if string(m.ID) != id {
			continue
		}
		if m.Error != nil {
			msg := m.Error.Message
			if len(m.Error.Data) > 0 {
				msg += " " + string(m.Error.Data)
			}
			return errors.New(oneLine(msg))
		}
		if out != nil {
			return json.Unmarshal(m.Result, out)
		}
		return nil
	}
}

func (c *acpConn) incoming(ctx context.Context, m rpcMsg) {
	switch m.Method {
	case "session/update":
		var u struct {
			Update acpTool `json:"update"`
		}
		if json.Unmarshal(m.Params, &u) == nil {
			c.update(u.Update)
		}
	case "session/request_permission":
		var r struct {
			Tool    acpTool `json:"toolCall"`
			Options []struct {
				ID   string `json:"optionId"`
				Kind string `json:"kind"`
			} `json:"options"`
		}
		json.Unmarshal(m.Params, &r)
		go func() {
			want := "reject_once"
			if c.perm(ctx, geminiPerm(r.Tool)) {
				want = "allow_once"
			}
			outcome := map[string]any{"outcome": "cancelled"}
			for _, o := range r.Options {
				if o.Kind == want {
					outcome = map[string]any{"outcome": "selected", "optionId": o.ID}
				}
			}
			c.p.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": map[string]any{"outcome": outcome}})
		}()
	default:
		if len(m.ID) > 0 {
			c.p.send(map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "not supported"}})
		}
	}
}

func (c *acpConn) update(u acpTool) {
	switch u.Update {
	case "agent_message_chunk":
		var ct struct {
			Text string `json:"text"`
		}
		json.Unmarshal(u.Content, &ct)
		// every message starts on a new line; only the last one is the result
		if u.Msg != c.msg {
			c.msg = u.Msg
			c.text.Reset()
			c.ev(Event{Type: EvText, Text: "\n"})
		}
		t := Clean(ct.Text)
		c.text.WriteString(t)
		c.ev(Event{Type: EvText, Text: t})
	case "agent_thought_chunk":
		var ct struct {
			Text string `json:"text"`
		}
		json.Unmarshal(u.Content, &ct)
		c.ev(Event{Type: EvThink, Text: ct.Text})
	case "tool_call", "tool_call_update":
		if c.tools[u.ID] == "" {
			c.tools[u.ID] = "running"
			st := geminiStep(u)
			c.ev(Event{Type: EvToolStart, ToolID: u.ID, Tool: u.Name, Detail: st.title, Sub: st.sub})
		}
		if u.Status == "completed" || u.Status == "failed" {
			cmd := ""
			if u.Kind == "execute" {
				cmd = u.detail()
			}
			res, ok := outcome(cmd, toolDetail(u.RawOut, "output"), u.Status == "completed")
			c.ev(Event{Type: EvToolEnd, ToolID: u.ID, OK: ok, Detail: res})
		}
	case "usage_update":
		if u.Used > 0 {
			c.used = u.Used
		}
		if t := u.Meta.A.Usage; t != nil {
			c.usage = *t
			c.ev(Event{Type: EvTokens, Tokens: t.total(), Wrote: t.Output})
		}
	}
}

func (g GeminiCLI) Run(ctx context.Context, r Request, ev OnEvent, perm OnPerm) (Result, error) {
	p, err := start(ctx, r.Dir, r.Temp, g.bin(), "acp")
	if err != nil {
		return Result{}, err
	}
	defer p.stop()
	c := &acpConn{p: p, ev: ev, perm: perm, tools: map[string]string{}}
	if err := c.call(ctx, "initialize", map[string]any{"protocolVersion": 1, "clientCapabilities": map[string]any{}}, nil); err != nil {
		return Result{}, err
	}
	sess := map[string]any{"cwd": r.Dir, "mcpServers": []any{}}
	sid := r.Session
	if sid != "" {
		sess["sessionId"] = sid
		err = c.call(ctx, "session/resume", sess, nil)
	} else {
		var s struct {
			ID string `json:"sessionId"`
		}
		err = c.call(ctx, "session/new", sess, &s)
		sid = s.ID
	}
	if err != nil {
		return Result{}, err
	}
	if r.Model != "" {
		if err := c.call(ctx, "session/set_model", map[string]any{"sessionId": sid, "modelId": r.Model}, nil); err != nil {
			return Result{}, fmt.Errorf("cannot set model %s: %w", r.Model, err)
		}
	}
	mode := "default"
	if r.Edit && !r.Ask {
		mode = "accept-edits"
	}
	if err := c.call(ctx, "session/set_mode", map[string]any{"sessionId": sid, "modeId": mode}, nil); err != nil {
		return Result{}, err
	}
	c.text.Reset()
	c.ev(Event{Type: EvSession, Text: sid})
	var res struct {
		Stop  string   `json:"stopReason"`
		Usage acpUsage `json:"usage"`
	}
	err = c.call(ctx, "session/prompt", map[string]any{"sessionId": sid,
		"prompt": []any{map[string]any{"type": "text", "text": r.Prompt}}}, &res)
	if res.Usage.total() > 0 {
		c.usage = res.Usage
	}
	out := Result{Text: strings.TrimSpace(c.text.String()), Session: sid, Tokens: c.usage.total(), Wrote: c.usage.Output, Context: c.used}
	if err == nil && res.Stop != "end_turn" {
		err = fmt.Errorf("Gemini stopped early: %s", res.Stop)
	}
	return out, err
}

func (g GeminiCLI) output(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, g.bin(), args...)
	cmd.Env = childEnv()
	return cmd.Output()
}

func (g GeminiCLI) Limits(ctx context.Context) (Limits, error) {
	b, err := g.output(ctx, "usage", "--json")
	if err != nil {
		return Limits{}, err
	}
	return parseGeminiLimits(b)
}

func parseGeminiLimits(b []byte) (Limits, error) {
	var r struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID        string   `json:"id"`
						Remaining *float64 `json:"remaining_fraction"`
						Reset     string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return Limits{}, err
	}
	var l Limits
	for _, gr := range r.Command.Data.Groups {
		for _, bk := range gr.Buckets {
			w := Window{Known: true, Used: 1}
			if bk.Remaining != nil {
				w.Used = 1 - *bk.Remaining
			}
			w.Reset, _ = time.Parse(time.RFC3339, bk.Reset)
			switch bk.ID {
			case "gemini-5h":
				l.FiveHour = w
			case "gemini-weekly":
				l.Week = w
			}
		}
	}
	return l, nil
}

func (g GeminiCLI) Models(ctx context.Context) ([]string, error) {
	b, err := g.output(ctx, "models")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if id, _, ok := strings.Cut(l, "\t"); ok {
			out = append(out, strings.TrimSpace(id))
		}
	}
	return out, nil
}
