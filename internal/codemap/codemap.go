// Package codemap finds out which functions and types are where, without any
// model. The answer is approximate on purpose: it reads the text, it does not
// compile it, so it works for every project at once.
package codemap

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// Symbol is one named piece of code. Start and End are bytes of the file, a
// single line may hold many of them.
type Symbol struct {
	Name  string
	Line  int // the first and the last line, from 1
	Last  int
	Start int
	End   int
	Fn    bool
}

// File is a source file with its symbols in the order of the text.
type File struct {
	Path    string // relative to the project
	Lines   int
	Symbols []Symbol
	text    string
}

// Map is what is where in one folder.
type Map struct{ Files []File }

const maxSource = 1 << 20 // bigger files are data or generated

type def struct {
	re *regexp.Regexp // the group "n" is the name
	fn bool
}

type lang struct {
	defs   []def
	indent bool // blocks end with the indentation
	ends   bool // blocks end with the word end
	line   string
	asi    bool // a declaration may end with the line
	rust   bool
	tick   bool // `...` is a text
}

func rx(s string) *regexp.Regexp { return regexp.MustCompile("(?m)" + s) }

var (
	rust = &lang{line: "//", rust: true, defs: []def{
		{rx(`^[ \t]*(?:pub(?:\([^)\n]*\))?[ \t]+)?(?:(?:default|async|const|unsafe|extern(?:[ \t]+"[^"\n]*")?)[ \t]+)*fn[ \t]+(?P<n>\w+)`), true},
		{rx(`^[ \t]*(?:pub(?:\([^)\n]*\))?[ \t]+)?(?:unsafe[ \t]+)?(?:struct|enum|trait|union|mod|type|const|static|macro_rules!)[ \t]+(?:mut[ \t]+)?(?P<n>[A-Za-z]\w*)[ \t]*[^\w \t]`), false},
	}}
	golang = &lang{line: "//", asi: true, tick: true, defs: []def{
		{rx(`^func[ \t]+(?:\([^)\n]*\)[ \t]*)?(?P<n>\w+)`), true},
		{rx(`^(?:type|var|const)[ \t]+(?P<n>\w+)`), false},
	}}
	script = &lang{line: "//", asi: true, tick: true, defs: []def{
		{rx(`\bfunction\*?[ \t]+(?P<n>[\w$]+)[ \t]*\(`), true},
		{rx(`(?:\b(?:const|let|var)[ \t]+|,[ \t\n]*)(?P<n>[\w$]+)[ \t]*=[ \t]*(?:async[ \t]*)?(?:function\b|(?:\((?:[^()\n]|\([^()\n]*\))*\)(?:[ \t]*:[ \t]*[\w<>\[\]|. ]+)?|[\w$]+)[ \t]*=>)`), true},
		{rx(`^[ \t]+(?:(?:async|static|get|set|public|private|protected|readonly|override)[ \t]+)*(?P<n>[\w$#]+)[ \t]*\((?:[^()\n]|\([^()\n]*\))*\)(?:[ \t]*:[ \t]*[\w<>\[\]|. ]+)?[ \t]*\{`), true},
		{rx(`^(?:export[ \t]+)?(?:default[ \t]+)?(?:abstract[ \t]+)?(?:class|interface|enum|type|const|let|var)[ \t]+(?P<n>[\w$]+)`), false},
	}}
	python = &lang{line: "#", indent: true, defs: []def{
		{rx(`^[ \t]*(?:async[ \t]+)?def[ \t]+(?P<n>\w+)`), true},
		{rx(`^[ \t]*class[ \t]+(?P<n>\w+)`), false},
	}}
	gd = &lang{line: "#", indent: true, defs: []def{
		{rx(`^[ \t]*(?:static[ \t]+)?func[ \t]+(?P<n>\w+)`), true},
		{rx(`^(?:class|class_name)[ \t]+(?P<n>\w+)`), false},
	}}
	ruby = &lang{line: "#", ends: true, defs: []def{
		{rx(`^[ \t]*def[ \t]+(?:self\.)?(?P<n>\w+[?!]?)`), true},
		{rx(`^[ \t]*(?:class|module)[ \t]+(?P<n>\w+)`), false},
	}}
	lua = &lang{line: "--", ends: true, defs: []def{
		{rx(`^[ \t]*(?:local[ \t]+)?function[ \t]+(?:\w+[.:])*(?P<n>\w+)`), true},
	}}
	shell = &lang{line: "#", asi: true, tick: true, defs: []def{
		{rx(`^[ \t]*(?:function[ \t]+)?(?P<n>[\w-]+)[ \t]*\(\)[ \t]*\{`), true},
	}}
	// everything with braces that has types in front of names
	braces = &lang{line: "//", defs: []def{
		{rx(`^[ \t]*(?:[\w@]+[ \t]+)*(?:class|struct|enum|interface|union|namespace|object|record|protocol|extension)[ \t]+(?P<n>[A-Za-z_]\w*)`), false},
		{rx(`^[ \t]*(?:[\w@]+[ \t]+)*(?:fun|func|function)[ \t]+(?:<[^>\n]*>[ \t]*)?(?:\w+\.)*(?P<n>\w+)[ \t]*\(`), true},
		{rx(`^[ \t]*(?:[\w@:<>,*&~\[\]?]+[ \t*&]+)+(?:\w+::)*(?P<n>~?[A-Za-z_]\w*)[ \t]*\([^;{}()]*(?:\([^()]*\)[^;{}()]*)*\)[^;{}()=]*\{`), true},
	}}

	langs = map[string]*lang{
		".rs": rust, ".go": golang, ".py": python, ".gd": gd, ".rb": ruby, ".lua": lua, ".sh": shell, ".bash": shell,
		".js": script, ".mjs": script, ".cjs": script, ".jsx": script, ".ts": script, ".tsx": script, ".mts": script,
		".c": braces, ".h": braces, ".cc": braces, ".cpp": braces, ".cxx": braces, ".hpp": braces, ".ino": braces, ".java": braces,
		".cs": braces, ".kt": braces, ".kts": braces, ".swift": braces, ".php": braces, ".dart": braces, ".scala": braces, ".glsl": braces,
	}
	keywords = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "return": true, "else": true,
		"function": true, "with": true, "do": true, "new": true, "throw": true, "sizeof": true, "match": true, "when": true, "using": true, "lock": true, "foreach": true}
)

// scan walks over code and skips texts and comments.
type scan struct {
	s string
	l *lang
}

func (c scan) has(i int, p string) bool { return strings.HasPrefix(c.s[i:], p) }

// skip returns the index behind the text or comment that begins at i, or i
// when none does.
func (c scan) skip(i int) int {
	s, n := c.s, len(c.s)
	until := func(from int, end string) int {
		if k := strings.Index(s[from:], end); k >= 0 {
			return from + k + len(end)
		}
		return n
	}
	quoted := func(q byte) int {
		for j := i + 1; j < n; j++ {
			switch {
			case s[j] == '\\':
				j++
			case s[j] == q:
				return j + 1
			case s[j] == '\n' && !c.l.rust && q != '`':
				return j // not closed, better to go on
			}
		}
		return n
	}
	switch ch := s[i]; {
	case c.has(i, c.l.line) && (c.l.line != "#" || i == 0 || strings.IndexByte(" \t\n;", s[i-1]) >= 0):
		return max(i+1, until(i, "\n")-1)
	case c.l.line == "//" && c.has(i, "/*"):
		return until(i+2, "*/")
	case ch == '"':
		return quoted('"')
	case c.l.rust && ch == 'r' && (i == 0 || !word(s[i-1])) && (c.has(i, `r"`) || c.has(i, "r#")):
		j := i + 1
		for j < n && s[j] == '#' {
			j++
		}
		if j < n && s[j] == '"' {
			return until(j+1, `"`+s[i+1:j])
		}
	case ch == '\'' && c.l.rust: // a character, or a lifetime
		if c.has(i, `'\`) {
			return min(n, until(i+3, "'"))
		}
		if k := strings.IndexByte(s[i+1:min(n, i+6)], '\''); k > 0 {
			if r := []rune(s[i+1 : i+1+k]); len(r) == 1 {
				return i + k + 2
			}
		}
	case ch == '\'':
		return quoted('\'')
	case ch == '`' && c.l == script:
		for j := i + 1; j < n; j++ {
			switch {
			case s[j] == '\\':
				j++
			case s[j] == '`':
				return j + 1
			case c.has(j, "${"):
				j = c.close(j+1) - 1
			}
		}
		return n
	case ch == '`' && c.l == golang:
		return until(i+1, "`")
	case ch == '/' && c.l == script:
		k := i - 1
		for k >= 0 && (s[k] == ' ' || s[k] == '\t') {
			k--
		}
		if k >= 0 && strings.IndexByte("(,=:[!&|?{};+\n>", s[k]) < 0 && !strings.HasSuffix(s[:k+1], "return") {
			return i
		}
		class := false
		for j := i + 1; j < n && s[j] != '\n'; j++ {
			switch {
			case s[j] == '\\':
				j++
			case s[j] == '[':
				class = true
			case s[j] == ']':
				class = false
			case s[j] == '/' && !class:
				return j + 1
			}
		}
	}
	return i
}

func word(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// close returns the index behind the bracket that belongs to the one at i.
func (c scan) close(i int) int {
	depth := 0
	for j := i; j < len(c.s); {
		if k := c.skip(j); k > j {
			j = k
			continue
		}
		switch c.s[j] {
		case '{', '(', '[':
			depth++
		case '}', ')', ']':
			if depth--; depth <= 0 {
				return j + 1
			}
		}
		j++
	}
	return len(c.s)
}

// end finds where the definition that begins at from ends, its name is at at.
func (c scan) end(from, at int, fn bool) int {
	s, n := c.s, len(c.s)
	if c.l.indent || c.l.ends {
		return c.block(from)
	}
	arrow := false
	for j := at; j < n; {
		if k := c.skip(j); k > j {
			j = k
			continue
		}
		switch s[j] {
		case '(', '[':
			j = c.close(j)
			continue
		case '{':
			if c.l == golang && c.has(j, "{}") && (strings.HasSuffix(s[:j], "struct") || strings.HasSuffix(s[:j], "interface")) {
				j += 2 // a type, not the body
				continue
			}
			return c.close(j)
		case ';':
			return j + 1
		case ',', ')', '}':
			if arrow || !fn { // the next name of the same declaration
				return j
			}
		case '=':
			if c.has(j, "=>") {
				arrow = true
				j += 2
				for j < n && strings.IndexByte(" \t\n", s[j]) >= 0 {
					j++
				}
				continue
			}
		case '\n':
			if c.l.asi && (arrow || !fn || c.l == golang) {
				return j
			}
		}
		j++
	}
	return n
}

// block ends where a line is indented as little as the first one.
func (c scan) block(from int) int {
	width := func(l string) int { return len(l) - len(strings.TrimLeft(l, " \t")) }
	line, rest, _ := strings.Cut(c.s[from:], "\n")
	base, at, end := width(line), from+len(line), from+len(line)
	open := func(l string) int {
		return strings.Count(l, "(") + strings.Count(l, "[") - strings.Count(l, ")") - strings.Count(l, "]")
	}
	head := open(line) // brackets of the arguments that go on
	for rest != "" && at < len(c.s) {
		at++
		line, rest, _ = strings.Cut(rest, "\n")
		if t := strings.TrimSpace(line); t != "" {
			switch {
			case head > 0 && c.l.indent:
				head += open(t)
			case width(line) <= base:
				if c.l.ends && strings.HasPrefix(t, "end") {
					return at + len(line)
				}
				return end
			}
			end = at + len(line)
		}
		at += len(line)
	}
	return end
}

// Parse finds the symbols of one file.
func Parse(path, text string) File {
	f := File{Path: path, Lines: strings.Count(text, "\n") + 1, text: text}
	l := langs[strings.ToLower(filepath.Ext(path))]
	if l == nil {
		return f
	}
	c := scan{text, l}
	// what looks like code inside a text or a comment is not code
	var dead [][2]int
	for i := 0; i < len(text); {
		if k := c.skip(i); k > i {
			dead = append(dead, [2]int{i, k})
			i = k
		} else {
			i++
		}
	}
	isDead := func(i int) bool {
		k := sort.Search(len(dead), func(k int) bool { return dead[k][1] > i })
		return k < len(dead) && dead[k][0] <= i
	}
	seen := map[int]bool{}
	for _, d := range l.defs {
		g := 2 * d.re.SubexpIndex("n")
		for at := 0; at < len(text); {
			m := d.re.FindStringSubmatchIndex(text[at:])
			if m == nil {
				break
			}
			from, name, stop := at+m[0], at+m[g], at+m[g+1]
			at = stop // several of them may share a line
			for from < name && strings.IndexByte(" \t\n,", text[from]) >= 0 {
				from++
			}
			if d.re == braces.defs[2].re && strings.HasPrefix(text[from:], "return ") {
				continue
			}
			if keywords[text[name:stop]] || seen[name] || isDead(name) {
				continue
			}
			seen[name] = true
			begin := from
			if l.indent || l.ends { // the indentation counts
				begin = strings.LastIndexByte(text[:from], '\n') + 1
			}
			f.Symbols = append(f.Symbols, Symbol{Name: text[name:stop], Start: from, End: max(stop, c.end(begin, stop, d.fn)), Fn: d.fn})
		}
	}
	slices.SortFunc(f.Symbols, func(a, b Symbol) int { return a.Start - b.Start })
	line, pos := 1, 0
	for i := range f.Symbols {
		s := &f.Symbols[i]
		line += strings.Count(text[pos:s.Start], "\n")
		pos = s.Start
		s.Line = line
		s.Last = line + strings.Count(text[s.Start:s.End], "\n")
	}
	return f
}

type stamp struct {
	at   time.Time
	size int64
}

type cached struct {
	stamp
	f File
}

var (
	mu    sync.Mutex
	cache = map[string]cached{} // only a file that changed is read again
)

func load(dir, path string) (File, bool) {
	full := filepath.Join(dir, path)
	st, err := os.Lstat(full)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxSource {
		return File{}, false
	}
	now := stamp{st.ModTime(), st.Size()}
	mu.Lock()
	c, ok := cache[full]
	mu.Unlock()
	if ok && c.stamp == now {
		return c.f, true
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return File{}, false
	}
	f := Parse(path, string(b))
	mu.Lock()
	if len(cache) > 5000 {
		clear(cache)
	}
	cache[full] = cached{now, f}
	mu.Unlock()
	return f, true
}

// Build reads the source files git knows about, or could know.
func Build(ctx context.Context, dir string) Map {
	cmd := exec.CommandContext(ctx, "git", "-c", "core.quotepath=false", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return Map{}
	}
	paths := strings.Split(string(out), "\x00")
	slices.Sort(paths)
	var m Map
	for _, p := range slices.Compact(paths) {
		if langs[strings.ToLower(filepath.Ext(p))] == nil || strings.Contains(p, ".min.") {
			continue
		}
		if f, ok := load(dir, p); ok {
			m.Files = append(m.Files, f)
		}
	}
	return m
}
