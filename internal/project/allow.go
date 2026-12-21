package project

import (
	"regexp"
	"slices"
	"strings"
)

var (
	harmlessRedirect = regexp.MustCompile(`\s*(2>&1|[12]?>\s*/dev/null)([\s;|&]|$)`)
	separators       = regexp.MustCompile(`&&|\|\||;|\|`)
	versionRE        = regexp.MustCompile(`^[a-zA-Z0-9_+.-]+ (--version|-V)$`)
)

// segments splits a compound command into parts. It returns nil when anything
// in it cannot be judged safely, such as variables or writing to a file.
func segments(cmd string) []string {
	// first of all, because removing redirects could join two lines into one
	if cmd = strings.TrimSpace(cmd); strings.ContainsAny(cmd, "\n\r") {
		return nil
	}
	cmd = harmlessRedirect.ReplaceAllString(cmd, " $2")
	var out []string
	for _, s := range separators.Split(cmd, -1) {
		s = strings.Join(strings.Fields(strings.NewReplacer(`"`, "", "'", "").Replace(s)), " ")
		if s == "" || strings.ContainsAny(s, "&`$<>(){}\\") {
			return nil
		}
		out = append(out, s)
	}
	return out
}

// readOnly recognizes parts that change nothing.
func readOnly(s string) bool {
	if versionRE.MatchString(s) {
		return true
	}
	f := strings.Fields(s)
	switch f[0] {
	case "ls", "cat", "head", "tail", "wc", "pwd", "grep", "echo", "true", "which", "stat":
		return true
	case "find":
		for _, a := range f[1:] {
			if strings.HasPrefix(a, "-exec") || strings.HasPrefix(a, "-ok") || strings.HasPrefix(a, "-f") || a == "-delete" {
				return false
			}
		}
		return true
	case "git":
		if len(f) < 2 {
			return false
		}
		switch f[1] {
		case "status", "log", "show", "diff", "ls-files":
			for _, a := range f[2:] {
				if strings.HasPrefix(a, "--o") || strings.HasPrefix(a, "--ext") || strings.HasPrefix(a, "-o") {
					return false
				}
			}
			return true
		}
	}
	return false
}

// exact marks a rule that allows one command and nothing longer. Without the
// mark a rule is a prefix.
const exact = "= "

// Exactly makes the rule for just this command.
func Exactly(cmd string) string { return exact + strings.TrimSpace(cmd) }

// ShowRule writes a rule for the user.
func ShowRule(rule string) string {
	if cmd, ok := strings.CutPrefix(rule, exact); ok {
		return cmd + " (only exactly this)"
	}
	return rule + " …"
}

func (c Config) prefixAllowed(s string) bool {
	for _, a := range c.Allow {
		if s == a || s == strings.TrimPrefix(a, exact) || strings.HasPrefix(s, a+" ") {
			return true
		}
	}
	return false
}

// Allowed says whether a command passes without asking. In a compound command
// every part must be allowed or harmless.
func (c Config) Allowed(cmd string) bool {
	if cmd = strings.TrimSpace(cmd); slices.Contains(c.Allow, cmd) || slices.Contains(c.Allow, Exactly(cmd)) {
		return true
	}
	segs := segments(cmd)
	for _, s := range segs {
		if !c.prefixAllowed(s) && !(c.Permissions != PermAsk && readOnly(s)) {
			return false
		}
	}
	return len(segs) > 0
}

// programs where an allowed prefix would allow almost anything
var tooBroad = map[string]bool{"rm": true, "sudo": true, "doas": true, "sh": true, "bash": true, "zsh": true, "env": true,
	"xargs": true, "eval": true, "exec": true, "find": true, "curl": true, "wget": true, "ssh": true, "mv": true, "cp": true,
	"dd": true, "chmod": true, "chown": true, "kill": true, "pkill": true, "git": true, "npx": true, "docker": true, "sed": true, "awk": true, "tee": true}

// Similar suggests command prefixes worth allowing once and for all.
// It returns nil when only the exact command is reasonable to allow.
func (c Config) Similar(cmd string) []string {
	var out []string
	for _, s := range segments(cmd) {
		if c.prefixAllowed(s) || (c.Permissions != PermAsk && readOnly(s)) {
			continue
		}
		f := strings.Fields(s)
		n := 2
		if len(f) > 2 && (f[1] == "-m" || f[1] == "run") {
			n = 3
		}
		if strings.HasPrefix(f[0], "python") {
			i := 1
			for i < len(f)-1 && (f[i] == "-B" || f[i] == "-u") {
				i++
			}
			if i > 1 && !strings.HasPrefix(f[i], "-") {
				n = i + 1
			}
			for i, x := range f {
				if x == "-c" {
					break
				}
				if x == "-m" && strings.HasPrefix(f[1], "-") {
					n = i + 2
					break
				}
			}
		}
		if len(f) < n || tooBroad[f[0]] || strings.Contains(f[0], "=") || (n == 2 && strings.HasPrefix(f[1], "-")) || n < 2 {
			return nil
		}
		out = append(out, strings.Join(f[:n], " "))
	}
	return out
}
