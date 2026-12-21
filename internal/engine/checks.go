package engine

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"qrt/internal/agent"
	"qrt/internal/codemap"
	"qrt/internal/project"
)

// limitError stops a step that has cost enough. A request to be brief is not
// enough, a careful model reads everything anyway.
type limitError struct{ n int }

func (l limitError) Error() string { return fmt.Sprintf("used more than %dk tokens", l.n/1000) }

// lastWords is what a stopped model may use for its answer.
const lastWords = 15_000

// checkLimit says how many tokens a review may cost. A Claude token is worth
// more of the limit than a Gemini one.
func checkLimit(w agent.Worker, again bool) int {
	n := 120_000
	if w.Kind() == agent.Claude {
		n = 80_000
	}
	if again {
		n = n * 2 / 5
	}
	return n
}

func limitNote(n int) string {
	return fmt.Sprintf("You may use about %dk tokens, then the app asks for your verdict. So start with what is most likely wrong and what tests cannot show: how it looks, how it feels to use, what happens at the edges.", n/1000)
}

// proof is a run of tests the app itself saw succeed, and on which code.
type proof struct {
	cmd, result, tree string
	who               agent.Worker
}

// witness watches the tests of whoever does a task.
type witness struct {
	t    turn
	mu   sync.Mutex
	cmds map[string]string
}

func newWitness(t turn) *witness { return &witness{t: t, cmds: map[string]string{}} }

var (
	allPassed = regexp.MustCompile(`^all \d+ (tests|packages) passed$`)
	goesTo    = regexp.MustCompile(`\bcd\s+["']?([^\s"';&|]+)`)
)

func (w *witness) event(ctx context.Context, e *Engine, ev agent.Event) {
	if !w.t.edit || w.t.id == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	switch ev.Type {
	case agent.EvToolStart:
		w.cmds[ev.ToolID] = ev.Sub
	case agent.EvToolEnd:
		cmd := w.cmds[ev.ToolID]
		delete(w.cmds, ev.ToolID)
		if !ev.OK || cmd == "" || !allPassed.MatchString(ev.Detail) || !w.here(cmd) {
			return
		}
		// a tree is compared later, so whatever changes afterwards spoils it
		if tree := project.Snapshot(ctx, w.t.dir); tree != "" {
			e.mu.Lock()
			e.proofs = append(e.proofs, proof{strings.ReplaceAll(cmd, w.t.dir+"/", ""), ev.Detail, tree, w.t.who})
			e.mu.Unlock()
		}
	}
}

// here says whether a command tested the working copy and not another one.
func (w *witness) here(cmd string) bool {
	if strings.Contains(cmd, "TMPDIR") || strings.HasPrefix(cmd, "inline ") {
		return false
	}
	for _, m := range goesTo.FindAllStringSubmatch(cmd, -1) {
		to := m[1]
		if !filepath.IsAbs(to) {
			to = filepath.Join(w.t.dir, to)
		}
		if rel, err := filepath.Rel(w.t.dir, to); err != nil || !filepath.IsLocal(rel) || strings.HasPrefix(m[1], "~") || strings.HasPrefix(m[1], "$") {
			return false
		}
	}
	return true
}

// passed tells a reviewer which tests need not run again.
func (e *Engine) passed(tree string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	seen := map[string]bool{}
	var b strings.Builder
	for i := len(e.proofs) - 1; i >= 0; i-- {
		if p := e.proofs[i]; p.tree == tree && !seen[p.cmd] {
			seen[p.cmd] = true
			fmt.Fprintf(&b, "\n- %s · %s", p.cmd, p.result)
		}
	}
	if b.Len() == 0 {
		return "The app has not seen the tests pass on exactly this code. If there are any, run them once."
	}
	return "The app itself saw these tests pass on exactly this code, so do not run them again. If they are not all of them, run only the rest:" + b.String()
}

// codeBin is the command with which the models look into the code.
var codeBin = func() string {
	p, err := os.Executable()
	if err != nil {
		return "qrt"
	}
	if strings.ContainsAny(p, " '\"$`\\()&;|<>*?") {
		return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
	return p
}()

var looks = regexp.MustCompile(`^ code (show|find|map)( [\w./:$-]+| "[^"$` + "`" + `\\]*"| '[^']*')+$`)

// onlyLooks recognizes a single command of the code map, which only reads.
func onlyLooks(cmd string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(cmd), codeBin)
	return ok && !strings.Contains(rest, "\n") && looks.MatchString(rest)
}

// codeText says how to look into the code cheaply and where things are. The
// map is made by the app, so it costs only the tokens of these lines.
func (e *Engine) codeText(dir, about string, files []string, wide bool) string {
	const rule = "Reading is what costs the most. Start from the places and notes you were given. "
	m := codemap.Build(context.Background(), dir)
	if len(m.Files) == 0 {
		return rule + "Find the rest with grep and open only the lines around it. Read a whole file only when you rewrite most of it."
	}
	s := rule + "The app keeps a map of the code. In the terminal, with several names in one call:\n" + strings.ReplaceAll(codemap.Usage, "BIN", codeBin) +
		"\nUse it instead of grep and instead of opening source files one after another: first find or map, then one show with all the functions and lines you need, usually under 80 lines each. Every opened file is one more expensive step. For files that are not code use grep. Read a whole file only when you rewrite most of it.\n"
	if h := m.Hints(about, files, 3000); h != "" {
		s += "Where the code for this is, with line numbers:\n" + h
	}
	if wide {
		s += "The biggest source files:\n" + m.Overview(1500)
	}
	return s
}
