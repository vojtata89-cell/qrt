package agent

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// step describes a tool call in words. Title says what happens, sub adds the
// specifics. Neither ever contains source code.
type step struct{ title, sub string }

var testCommand = regexp.MustCompile(`\b(unittest|pytest|jest|vitest|playwright|ctest|tox|phpunit|rspec)\b|\b(go|cargo|npm|pnpm|yarn|bun|deno|make|mix|dotnet|gradle|mvn)( run)? test`)

func isTest(cmd string) bool { return testCommand.MatchString(cmd) }

var inline = regexp.MustCompile(`\s-(c|e)\s|<<|--eval`)

// shortCommand returns the command unless it carries a program inside.
func shortCommand(cmd string) string {
	cmd = strings.TrimSpace(Clean(cmd))
	if strings.Contains(cmd, "\n") || inline.MatchString(cmd) {
		name, _, _ := strings.Cut(strings.TrimSpace(cmd), " ")
		return "inline " + name + " script"
	}
	return cmd
}

func commandStep(cmd, about string) step {
	s := step{oneLine(about), oneLine(shortCommand(cmd))}
	if s.title == "" {
		s.title = "Running a command"
		if isTest(cmd) {
			s.title = "Running tests"
		}
	}
	return s
}

func lines(n int) string {
	if n == 1 {
		return "1 line"
	}
	return fmt.Sprintf("%d lines", n)
}

func countLines(s string) int {
	if s = strings.TrimRight(s, "\n"); s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// delta counts the added and removed lines of a change.
func delta(before, after string) string {
	seen := map[string]int{}
	for _, l := range strings.Split(before, "\n") {
		seen[l]++
	}
	plus := 0
	for _, l := range strings.Split(after, "\n") {
		if seen[l] > 0 {
			seen[l]--
		} else {
			plus++
		}
	}
	minus := 0
	for _, n := range seen {
		minus += n
	}
	return fmt.Sprintf("+%d −%d lines", plus, minus)
}

func site(raw string) string {
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		return strings.TrimPrefix(u.Host, "www.") + strings.TrimRight(u.Path, "/")
	}
	return raw
}

func (s step) clean() step { return step{oneLine(s.title), oneLine(s.sub)} }

func claudeStep(tool string, raw json.RawMessage) step {
	var in struct {
		Command     string `json:"command"`
		Description string `json:"description"`
		Path        string `json:"file_path"`
		Dir         string `json:"path"`
		Old         string `json:"old_string"`
		New         string `json:"new_string"`
		Content     string `json:"content"`
		Offset      int    `json:"offset"`
		Limit       int    `json:"limit"`
		Pattern     string `json:"pattern"`
		Query       string `json:"query"`
		URL         string `json:"url"`
	}
	json.Unmarshal(raw, &in)
	switch tool {
	case "Bash":
		return commandStep(in.Command, in.Description)
	case "Read":
		s := step{"Reading " + in.Path, ""}
		if in.Limit > 0 {
			s.sub = fmt.Sprintf("lines %d to %d", max(1, in.Offset), max(1, in.Offset)+in.Limit-1)
		}
		return s.clean()
	case "Edit":
		return step{"Editing " + in.Path, delta(in.Old, in.New)}.clean()
	case "Write":
		return step{"Writing " + in.Path, lines(countLines(in.Content))}.clean()
	case "Grep":
		return step{"Searching the project", "for \"" + in.Pattern + "\""}.clean()
	case "Glob":
		return step{"Looking for files", in.Pattern}.clean()
	case "WebSearch":
		return step{"Searching the web", in.Query}.clean()
	case "WebFetch":
		return step{"Reading a web page", site(in.URL)}.clean()
	}
	return step{tool, in.Description}.clean()
}

func geminiStep(t acpTool) step {
	var in struct {
		Command   string `json:"CommandLine"`
		Summary   string `json:"toolSummary"`
		Path      string `json:"Path"`
		Absolute  string `json:"AbsolutePath"`
		Search    string `json:"SearchPath"`
		Content   string `json:"Content"`
		Query     string `json:"Query"`
		QueryLow  string `json:"query"`
		URL       string `json:"Url"`
		StartLine int    `json:"StartLine"`
		EndLine   int    `json:"EndLine"`
	}
	json.Unmarshal(t.RawInput, &in)
	first := func(ss ...string) string {
		for _, s := range ss {
			if s != "" {
				return s
			}
		}
		return ""
	}
	path := first(in.Path, in.Absolute, in.Search)
	query := first(in.Query, in.QueryLow)
	switch {
	case t.Kind == "execute" || in.Command != "":
		return commandStep(in.Command, in.Summary)
	case t.Kind == "edit" && in.Content != "":
		return step{"Writing " + path, lines(countLines(in.Content))}.clean()
	case t.Kind == "edit":
		return step{"Editing " + first(path, t.Title), in.Summary}.clean()
	case t.Kind == "delete":
		return step{"Deleting " + first(path, t.Title), ""}.clean()
	case in.URL != "":
		return step{"Reading a web page", site(in.URL)}.clean()
	case strings.Contains(t.Name, "web"):
		return step{"Searching the web", first(query, in.Summary)}.clean()
	case t.Kind == "search":
		return step{"Searching the project", first(query, in.Summary, path)}.clean()
	case t.Kind == "read" && path != "":
		s := step{"Reading " + path, ""}
		if in.EndLine > 0 {
			s.sub = fmt.Sprintf("lines %d to %d", max(1, in.StartLine), in.EndLine)
		}
		return s.clean()
	}
	name := strings.ReplaceAll(t.Name, "_", " ")
	if name != "" {
		name = strings.ToUpper(name[:1]) + name[1:]
	}
	return step{name, first(in.Summary, query, path)}.clean()
}

var (
	ranRE      = regexp.MustCompile(`(?m)^Ran (\d+) tests?`)
	unitFailRE = regexp.MustCompile(`(?m)^FAILED \((.*)\)`)
	passedRE   = regexp.MustCompile(`(\d+) passed`)
	failedRE   = regexp.MustCompile(`(\d+) failed`)
	numberRE   = regexp.MustCompile(`(?:failures|errors)=(\d+)`)
	goOKRE     = regexp.MustCompile(`(?m)^ok\s+\S+`)
	goFailRE   = regexp.MustCompile(`(?m)^FAIL\s+\S+`)
	exitRE     = regexp.MustCompile(`(?i)(?:exit(?:ed with)? code:?|exited with code) (\d+)`)
)

func number(re *regexp.Regexp, s string) int {
	total := 0
	for _, m := range re.FindAllStringSubmatch(s, -1) {
		var n int
		fmt.Sscan(m[1], &n)
		total += n
	}
	return total
}

// outcome sums up what a command printed: test results or an exit code.
func outcome(cmd, out string, ok bool) (string, bool) {
	if isTest(cmd) {
		pass, fail, unit := 0, 0, "tests"
		switch {
		case ranRE.MatchString(out):
			pass = number(ranRE, out)
			if m := unitFailRE.FindStringSubmatch(out); m != nil {
				fail = number(numberRE, m[1])
			}
			pass -= fail
		case passedRE.MatchString(out) || failedRE.MatchString(out):
			pass, fail = number(passedRE, out), number(failedRE, out)
		default:
			pass, fail, unit = len(goOKRE.FindAllString(out, -1)), len(goFailRE.FindAllString(out, -1)), "packages"
		}
		switch {
		case fail > 0:
			return fmt.Sprintf("%d failed, %d passed", fail, max(0, pass)), false
		case pass > 0:
			return fmt.Sprintf("all %d %s passed", pass, unit), ok
		}
	}
	if m := exitRE.FindStringSubmatch(out); m != nil && m[1] != "0" {
		return "exit code " + m[1], false
	}
	if !ok {
		return "failed", false
	}
	return "", true
}
