package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func script(t *testing.T, body string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "app")
	if err := os.WriteFile(f, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

type record struct {
	text   strings.Builder
	tools  []string
	ended  int
	limits *Limits
}

func (r *record) on(e Event) {
	switch e.Type {
	case EvText:
		r.text.WriteString(e.Text)
	case EvToolStart:
		r.tools = append(r.tools, e.Detail)
	case EvToolEnd:
		r.ended++
	case EvLimits:
		r.limits = e.Limits
	}
}

func TestClaudeRecorded(t *testing.T) {
	fix, _ := filepath.Abs("testdata/claude.jsonl")
	var r record
	res, err := ClaudeCLI{Bin: script(t, "read x; cat "+fix)}.Run(context.Background(), Request{Dir: t.TempDir(), Prompt: "x"}, r.on, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Session != "session-1" || !strings.Contains(res.Text, "ahoj svete") || res.Tokens == 0 {
		t.Fatalf("result %+v", res)
	}
	if strings.TrimSpace(r.text.String()) != res.Text {
		t.Fatalf("live text %q is not the result %q", r.text.String(), res.Text)
	}
	if len(r.tools) != 1 || r.tools[0] != "Reading /project/a.txt" || r.ended != 1 {
		t.Fatalf("tools %v, %d ended", r.tools, r.ended)
	}
	if r.limits == nil || !r.limits.Week.Known || r.limits.Week.Used != 0.41 {
		t.Fatalf("limits %+v", r.limits)
	}
}

func TestClaudePermission(t *testing.T) {
	bin := script(t, `read x
echo '{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"rm -r x"}}}'
read a
case "$a" in *'"behavior":"deny"'*) r=denied;; *) r=allowed;; esac
echo '{"type":"result","subtype":"success","result":"'$r'","session_id":"s"}'`)
	for _, allow := range []bool{true, false} {
		var got PermRequest
		res, err := ClaudeCLI{Bin: bin}.Run(context.Background(), Request{Dir: t.TempDir()}, func(Event) {},
			func(_ context.Context, p PermRequest) bool { got = p; return allow })
		if err != nil || got.Kind != PermCommand || got.Detail != "rm -r x" || (res.Text == "allowed") != allow {
			t.Fatalf("%v %+v %+v %v", allow, res, got, err)
		}
	}
}

const fakeAgy = `
while read -r l; do
 case "$l" in
 *'"initialize"'*) echo '{"jsonrpc":"2.0","id":1,"result":{}}';;
 *'"session/new"'*) echo '{"jsonrpc":"2.0","id":2,"result":{"sessionId":"g1"}}';;
 *'"session/resume"'*) echo '{"jsonrpc":"2.0","id":2,"result":{}}';;
 *'"session/set_model"'*) echo '{"jsonrpc":"2.0","id":3,"result":{}}';;
 *'"session/set_mode"'*) echo '{"jsonrpc":"2.0","id":4,"result":{}}';;
 *'"session/prompt"'*)
  echo '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"halfway"},"messageId":"a"}}}'
  echo '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"tool_call","toolCallId":"c1","name":"run_command","kind":"execute","status":"in_progress","rawInput":{"CommandLine":"ls"}}}}'
  echo '{"jsonrpc":"2.0","id":"p1","method":"session/request_permission","params":{"toolCall":{"toolCallId":"c1","name":"run_command","kind":"execute","rawInput":{"CommandLine":"ls"}},"options":[{"optionId":"allow","kind":"allow_once"},{"optionId":"deny","kind":"reject_once"}]}}'
  read -r a
  case "$a" in *'"optionId":"deny"'*) s=failed;; *) s=completed;; esac
  echo '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"c1","name":"run_command","status":"'$s'"}}}'
  echo '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done "},"messageId":"b"}}}'
  echo '{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"'$s'"},"messageId":"b"}}}'
  echo '{"jsonrpc":"2.0","id":5,"result":{"stopReason":"end_turn","usage":{"inputTokens":10,"outputTokens":5}}}';;
 esac
done`

func TestGemini(t *testing.T) {
	bin := script(t, fakeAgy)
	for _, allow := range []bool{true, false} {
		var r record
		res, err := GeminiCLI{Bin: bin}.Run(context.Background(), Request{Dir: t.TempDir(), Model: "m"}, r.on,
			func(_ context.Context, p PermRequest) bool { return allow && p.Kind == PermCommand && p.Detail == "ls" })
		want := map[bool]string{true: "done completed", false: "done failed"}[allow]
		if err != nil || res.Text != want || res.Session != "g1" || res.Tokens != 15 {
			t.Fatalf("%+v %v", res, err)
		}
		if len(r.tools) != 1 || r.ended != 1 {
			t.Fatalf("tools %v, %d ended", r.tools, r.ended)
		}
	}
}

func TestGeminiLimits(t *testing.T) {
	l, err := parseGeminiLimits([]byte(`{"command":{"data":{"groups":[{"buckets":[{"id":"gemini-weekly","remaining_fraction":0.75,"reset_time":"2026-12-24T20:59:50Z"},{"id":"gemini-5h","reset_time":"2026-12-20T18:30:47Z"}]},{"buckets":[{"id":"3p-weekly","remaining_fraction":1}]}]}}}`))
	if err != nil || l.Week.Used != 0.25 || l.FiveHour.Used != 1 || l.Week.Reset.IsZero() {
		t.Fatalf("%+v %v", l, err)
	}
}

func TestCancelKillsChildren(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	begin := time.Now()
	_, err := ClaudeCLI{Bin: script(t, "sleep 60 & sleep 60")}.Run(ctx, Request{Dir: t.TempDir()}, func(Event) {}, nil)
	if err != context.Canceled || time.Since(begin) > 8*time.Second {
		t.Fatalf("%v after %v", err, time.Since(begin))
	}
}

func TestErrorFromStderr(t *testing.T) {
	_, err := ClaudeCLI{Bin: script(t, "read x; echo not logged in >&2; exit 1")}.Run(context.Background(), Request{Dir: t.TempDir()}, func(Event) {}, nil)
	if err == nil || err.Error() != "not logged in" {
		t.Fatal(err)
	}
}

func TestClean(t *testing.T) {
	if got := Clean("a\x1b[2Jb\x1b]0;x\x07\rc\td\n"); got != "abc d\n" {
		t.Fatalf("%q", got)
	}
}

func TestSteps(t *testing.T) {
	c := func(tool, in string) step { return claudeStep(tool, []byte(in)) }
	g := func(name, kind, in string) step {
		return geminiStep(acpTool{Name: name, Kind: kind, RawInput: []byte(in)})
	}
	for _, x := range []struct{ got, want step }{
		{c("Bash", `{"command":"python3 -m unittest -v","description":"Run the parser tests"}`), step{"Run the parser tests", "python3 -m unittest -v"}},
		{c("Bash", `{"command":"go test ./..."}`), step{"Running tests", "go test ./..."}},
		{c("Bash", `{"command":"python3 -c \"print(secret)\""}`), step{"Running a command", "inline python3 script"}},
		{c("Bash", `{"command":"cat > a.py <<'E'\nx = 1\nE"}`), step{"Running a command", "inline cat script"}},
		{c("Edit", `{"file_path":"a.py","old_string":"x\ny","new_string":"x\nz\nw"}`), step{"Editing a.py", "+2 −1 lines"}},
		{c("Write", `{"file_path":"a.py","content":"x\ny\n"}`), step{"Writing a.py", "2 lines"}},
		{c("WebFetch", `{"url":"https://www.go.dev/doc/?x=1"}`), step{"Reading a web page", "go.dev/doc"}},
		{g("run_command", "execute", `{"CommandLine":"pytest -q","toolSummary":"Check the parser"}`), step{"Check the parser", "pytest -q"}},
		{g("write_file", "edit", `{"Path":"b.py","Content":"a\nb"}`), step{"Writing b.py", "2 lines"}},
		{g("search_web", "search", `{"query":"go tui"}`), step{"Searching the web", "go tui"}},
		{g("list_things", "other", `{}`), step{"List things", ""}},
	} {
		if x.got != x.want {
			t.Errorf("got %+v, want %+v", x.got, x.want)
		}
	}
}

func TestOutcome(t *testing.T) {
	for _, x := range []struct {
		cmd, out string
		ok       bool
		want     string
		wantOK   bool
	}{
		{"python3 -m unittest", "....\nRan 19 tests in 0.01s\n\nOK", true, "all 19 tests passed", true},
		{"python3 -m unittest | tail", "Ran 5 tests in 0s\n\nFAILED (failures=1, errors=1)", true, "2 failed, 3 passed", false},
		{"pytest", "1 failed, 4 passed in 0.1s", false, "1 failed, 4 passed", false},
		{"go test ./...", "ok  \ta/b\t0.1s\nok  \ta/c\t(cached)", true, "all 2 packages passed", true},
		{"go test ./...", "ok  \ta/b\t0.1s\nFAIL\ta/c\t0.1s\nFAIL", false, "1 failed, 1 passed", false},
		{"ls x", "Command exited with code 2.", true, "exit code 2", false},
		{"ls", "19 passed", true, "", true},
		{"", "", false, "failed", false},
	} {
		if got, ok := outcome(x.cmd, x.out, x.ok); got != x.want || ok != x.wantOK {
			t.Errorf("%s: %q %v", x.cmd, got, ok)
		}
	}
}
