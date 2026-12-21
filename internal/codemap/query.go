package codemap

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

const (
	// bytes of one answer. The Antigravity CLI shows a model less than 10000 of
	// what a command prints and hides the middle, so it would ask again.
	maxShown  = 9000
	maxWhole  = 220 // lines of a function that is printed whole
	maxLine   = 120 // characters of one found line
	maxHits   = 60
	maxPlaces = 4 // functions with the same name
)

// Usage explains the commands to a model, BIN stands for the program.
const Usage = `BIN code show NAME... prints just these functions or types, also FILE:NAME or lines as FILE:10-60
BIN code find WORD... finds texts and says in which function they are
BIN code map FILE... lists what is in a file and on which lines
One call prints at most 9000 characters and says what it left out.`

// Main answers one command and returns the exit code.
func Main(args []string, dir string, out io.Writer) int {
	if len(args) >= 2 {
		if top, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output(); err == nil {
			dir = strings.TrimSpace(string(top))
		}
		m := Build(context.Background(), dir)
		switch args[0] {
		case "show":
			fmt.Fprint(out, m.Show(args[1:]...))
			return 0
		case "find":
			fmt.Fprint(out, m.Find(args[1:]...))
			return 0
		case "map":
			fmt.Fprint(out, m.Outline(args[1:]...))
			return 0
		}
	}
	fmt.Fprintln(out, strings.ReplaceAll(Usage, "BIN", "qrt"))
	return 2
}

func (m Map) file(path string) (File, bool) {
	path = strings.TrimPrefix(path, "./")
	i := slices.IndexFunc(m.Files, func(f File) bool { return f.Path == path })
	if i < 0 {
		i = slices.IndexFunc(m.Files, func(f File) bool { return strings.HasSuffix(f.Path, "/"+path) })
	}
	if i < 0 {
		return File{}, false
	}
	return m.Files[i], true
}

func span(a, b int) string {
	if a == b {
		return strconv.Itoa(a)
	}
	return fmt.Sprintf("%d-%d", a, b)
}

func cut(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "") + "…"
	}
	return s
}

func (f File) lines(from, to int) string {
	l := strings.Split(f.text, "\n")
	from, to = max(1, from), min(to, len(l))
	if from > to {
		return ""
	}
	return strings.Join(l[from-1:to], "\n")
}

// body prints a function. A very long one is shortened to its skeleton, so
// that the reader can pick the part they need.
func (f File) body(s Symbol) string {
	if s.Last-s.Line < maxWhole && s.End-s.Start < maxShown*2/3 {
		return f.text[s.Start:s.End]
	}
	l := strings.Split(f.lines(s.Line, s.Last), "\n")
	width := func(x string) int { return len(x) - len(strings.TrimLeft(x, " \t")) }
	step := 0 // one level of indentation
	for _, x := range l[1:] {
		if w := width(x) - width(l[0]); strings.TrimSpace(x) != "" && w > 0 {
			step = w
			break
		}
	}
	var b strings.Builder
	n := 0
	for depth := 3; depth > 0; depth-- { // as deep as fits
		b.Reset()
		n = 0
		for i, x := range l {
			if t := strings.TrimSpace(x); len(t) > 3 && width(x) <= width(l[0])+depth*step && (i == 0 || width(x) < width(l[0])+depth*step || strings.ContainsAny(t[len(t)-1:], "{(:[")) {
				fmt.Fprintf(&b, "%d %s\n", s.Line+i, cut(x, 110))
				n++
			}
		}
		if n <= 90 {
			break
		}
	}
	return fmt.Sprintf("(%d lines, this is only the skeleton; the part you need: show %s:FROM-TO)\n%s", s.Last-s.Line+1, f.Path, cut(b.String(), maxShown/2))
}

var rangeRE = regexp.MustCompile(`^(\d+)(?:-(\d+))?$`)

// Show prints the wanted functions, types or lines.
func (m Map) Show(names ...string) string {
	var b strings.Builder
	var left []string
	add := func(head, text string) {
		if b.Len()+len(text) > maxShown-600 && b.Len() > 0 {
			left = append(left, head)
			return
		}
		fmt.Fprintf(&b, "== %s\n%s\n", head, cut(strings.TrimRight(text, "\n"), maxShown-600))
	}
	for _, name := range names {
		path, want := "", strings.TrimSuffix(name, "()")
		if i := strings.LastIndexByte(want, ':'); i > 0 {
			path, want = strings.TrimSuffix(want[:i], ":"), want[i+1:]
		}
		if r := rangeRE.FindStringSubmatch(want); r != nil && path != "" {
			f, ok := m.file(path)
			if !ok {
				fmt.Fprintf(&b, "== %s: not a source file of the project\n", path)
				continue
			}
			from, _ := strconv.Atoi(r[1])
			to := from
			if r[2] != "" {
				to, _ = strconv.Atoi(r[2])
			}
			add(fmt.Sprintf("%s:%s", f.Path, span(from, to)), f.lines(from, to))
			continue
		}
		if i := strings.LastIndexAny(want, "."); i >= 0 && path == "" {
			want = want[i+1:] // Type.method
		}
		type hit struct {
			f File
			s Symbol
		}
		var hits []hit
		for _, f := range m.Files {
			if g, ok := m.file(path); path != "" && ok && g.Path != f.Path {
				continue
			}
			for _, s := range f.Symbols {
				if s.Name == want {
					hits = append(hits, hit{f, s})
				}
			}
		}
		if len(hits) == 0 {
			fmt.Fprintf(&b, "== %s: not found as a function or type, try find\n", name)
			continue
		}
		slices.SortStableFunc(hits, func(a, b hit) int { return cmp.Compare(b.s.End-b.s.Start, a.s.End-a.s.Start) })
		for i, h := range hits {
			head := fmt.Sprintf("%s:%s %s", h.f.Path, span(h.s.Line, h.s.Last), h.s.Name)
			if i >= maxPlaces {
				fmt.Fprintf(&b, "== also in %s\n", head)
			} else {
				add(head, h.f.body(h.s))
			}
		}
	}
	if len(left) > 0 {
		b.WriteString(cut("== did not fit, ask for them in another call: "+strings.Join(left, ", "), 580) + "\n")
	}
	return b.String()
}

// around names the innermost function at a place.
func (f File) around(at int) string {
	name, size := "", len(f.text)+1
	for _, s := range f.Symbols {
		if s.Start <= at && at < s.End && s.End-s.Start < size && s.Fn {
			name, size = s.Name, s.End-s.Start
		}
	}
	return name
}

// Find searches the sources for texts, each of them separately. When there
// are too many hits, every file shows only its first ones.
func (m Map) Find(words ...string) string {
	var b strings.Builder
	limit := min(maxHits, 80/max(1, len(words))) + 1
	for _, w := range words {
		if w == "" {
			continue
		}
		hits, total := [][]string{}, 0
		for _, f := range m.Files {
			var in []string
			for at, line, last := 0, 1, 0; ; {
				k := strings.Index(f.text[at:], w)
				if k < 0 {
					break
				}
				at += k
				line += strings.Count(f.text[last:at], "\n")
				last = at
				from, to := strings.LastIndexByte(f.text[:at], '\n')+1, len(f.text)
				if e := strings.IndexByte(f.text[at:], '\n'); e >= 0 {
					to = at + e
				}
				text := f.text[from:to]
				if len(text) > maxLine { // the surroundings on a very long line
					text = "…" + strings.ToValidUTF8(f.text[max(from, at-60):min(to, at+len(w)+90)], "") + "…"
				}
				place := ""
				if a := f.around(at); a != "" {
					place = " in " + a
				}
				in = append(in, fmt.Sprintf("%s:%d%s: %s\n", f.Path, line, place, strings.TrimSpace(text)))
				at += len(w)
				if to-from <= maxLine { // one hit for a short line is enough
					at = to
				}
			}
			if len(in) > 0 {
				hits, total = append(hits, in), total+len(in)
			}
		}
		if total == 0 {
			fmt.Fprintf(&b, "%s: not found in the sources\n", w)
			continue
		}
		each := total
		if total > limit {
			each = max(3, limit/len(hits))
		}
		left := total
		for _, in := range hits {
			for _, x := range in[:min(each, len(in))] {
				b.WriteString(x)
				left--
			}
		}
		if left > 0 {
			fmt.Fprintf(&b, "%s: %d more, use a longer text\n", w, left)
		}
	}
	return cut(b.String(), maxShown-1)
}

// outer lists the symbols that are not inside of another function.
func (f File) outer() []Symbol {
	var out []Symbol
	end := 0
	for _, s := range f.Symbols {
		if s.Start < end {
			continue
		}
		out = append(out, s)
		if s.Fn {
			end = s.End
		}
	}
	return out
}

func (f File) outline(limit int) string {
	head := fmt.Sprintf("%s, %d lines", f.Path, f.Lines)
	var b strings.Builder
	all := f.outer()
	for i, s := range all {
		x := s.Name + " " + span(s.Line, s.Last)
		if b.Len()+len(x) > limit {
			fmt.Fprintf(&b, ", and %d more", len(all)-i)
			break
		}
		if b.Len() > 0 {
			b.WriteString(", ")
		}
		b.WriteString(x)
	}
	if b.Len() == 0 {
		return head
	}
	return head + ": " + strings.TrimPrefix(b.String(), ", ")
}

// Outline lists what is in the files, a folder means all files in it.
func (m Map) Outline(paths ...string) string {
	var b strings.Builder
	for _, p := range paths {
		found := false
		if f, ok := m.file(p); ok {
			b.WriteString(f.outline(maxShown/len(paths)) + "\n")
			continue
		}
		for _, f := range m.Files {
			if d := strings.TrimSuffix(strings.TrimPrefix(p, "./"), "/"); d == "." || strings.HasPrefix(f.Path, d+"/") {
				b.WriteString(f.outline(600) + "\n")
				found = true
			}
		}
		if !found {
			fmt.Fprintf(&b, "%s: not a source file of the project\n", p)
		}
	}
	return cut(b.String(), maxShown)
}

var nameRE = regexp.MustCompile(`[A-Za-z_$][\w$]*`)

// Hints says where the things are that a text talks about, and what is in the
// given files. A plain word counts only when it is written as code.
func (m Map) Hints(text string, files []string, limit int) string {
	named := map[string]bool{}
	for _, at := range nameRE.FindAllStringIndex(text, -1) {
		w := text[at[0]:at[1]]
		code := strings.ContainsAny(w[1:], "_ABCDEFGHIJKLMNOPQRSTUVWXYZ") || strings.HasPrefix(text[at[1]:], "(") ||
			at[0] > 0 && text[at[0]-1] == '`' && strings.HasPrefix(text[at[1]:], "`")
		if code && len(w) > 2 {
			named[w] = true
		}
	}
	var b strings.Builder
	count := map[string]int{}
	for _, f := range m.Files {
		for _, s := range f.outer() {
			if named[s.Name] {
				count[s.Name]++
			}
		}
	}
	for _, f := range m.Files {
		var in []string
		for _, s := range f.outer() {
			if named[s.Name] && count[s.Name] <= maxPlaces {
				in = append(in, span(s.Line, s.Last)+" "+s.Name)
			}
		}
		for i, x := range in {
			if b.Len()+len(f.Path)+len(x) > limit {
				break
			}
			if i == 0 {
				b.WriteString(f.Path + ":" + x)
			} else {
				b.WriteString(", " + x)
			}
			if i == len(in)-1 {
				b.WriteString("\n")
			}
		}
		if b.Len() > 0 && !strings.HasSuffix(b.String(), "\n") {
			b.WriteString("\n")
		}
	}
	for _, p := range files {
		f, ok := m.file(p)
		if room := limit - b.Len() - len(p) - 40; ok && room > 100 {
			b.WriteString(f.outline(min(room, 1200)) + "\n")
		}
	}
	return b.String()
}

// Overview introduces the project to someone who does not know where to look:
// the biggest files first, with as many names as fit.
func (m Map) Overview(limit int) string {
	fs := slices.Clone(m.Files)
	slices.SortStableFunc(fs, func(a, b File) int { return cmp.Compare(b.Lines, a.Lines) })
	var b strings.Builder
	for i, f := range fs {
		line := f.outline(max(80, min(500, limit/max(1, min(len(fs), 12)))))
		if b.Len()+len(line) > limit {
			fmt.Fprintf(&b, "and %d smaller files\n", len(fs)-i)
			break
		}
		b.WriteString(line + "\n")
	}
	return b.String()
}
