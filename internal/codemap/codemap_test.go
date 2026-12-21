package codemap

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The map must agree with the real Go parser on the code of qrt itself.
func TestAgreesWithGo(t *testing.T) {
	files, _ := filepath.Glob("../*/*.go")
	total := 0
	for _, p := range files {
		b, _ := os.ReadFile(p)
		set := token.NewFileSet()
		tree, err := parser.ParseFile(set, p, b, 0)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]Symbol{}
		for _, s := range Parse(p, string(b)).Symbols {
			got[s.Name+":"+strconv.Itoa(s.Line)] = s
		}
		for _, d := range tree.Decls {
			f, ok := d.(*ast.FuncDecl)
			if !ok || f.Body == nil {
				continue
			}
			total++
			from, to := set.Position(f.Pos()), set.Position(f.End())
			if s, ok := got[f.Name.Name+":"+strconv.Itoa(from.Line)]; !ok || s.Last != to.Line || s.End != to.Offset {
				t.Errorf("%s: %s %d-%d, the map has %+v", p, f.Name.Name, from.Line, to.Line, s)
			}
		}
	}
	if total < 300 {
		t.Fatal("too little was compared", total)
	}
}

func TestLanguages(t *testing.T) {
	for _, c := range []struct{ path, text, name, want string }{
		{"a.rs", "impl G {\n    pub(crate) fn hit<'a>(&'a self, c: char) -> [u8; 2] {\n        if c == '{' { \"}\" } else { r#\"}\"# }\n    }\n    fn next() {}\n}", "hit", "pub(crate) fn hit<'a>(&'a self, c: char) -> [u8; 2] {\n        if c == '{' { \"}\" } else { r#\"}\"# }\n    }"},
		{"a.rs", "pub const A: [u8; 2] = [1, 2]; // x\nstruct V(f32);", "A", "pub const A: [u8; 2] = [1, 2];"},
		{"a.js", "const lock = () => { a = `x${b({c: '}'})}`; }, unlock = (a, b = {}) => { off(); };\nfunction z() { return /[/{]/.test(q); } let y = 1;", "unlock", "unlock = (a, b = {}) => { off(); }"},
		{"a.js", "const lock = () => { a = `x${b({c: '}'})}`; }, unlock = () => 1;\nfunction z() { return /[/{]/.test(q); } let y = 1;", "z", "function z() { return /[/{]/.test(q); }"},
		{"a.js", "const tl = x => typeof x === 'string' ? x : (x?.[a()] ?? '');\nconst b = 1;", "tl", "const tl = x => typeof x === 'string' ? x : (x?.[a()] ?? '');"},
		{"a.ts", "class A {\n  async go(x: number): Promise<void> {\n    if (x) { y(); }\n  }\n}", "go", "async go(x: number): Promise<void> {\n    if (x) { y(); }\n  }"},
		{"a.py", "class A:\n    def one(self,\n            b):\n        x = 1\n\n        return x\n\n    def two(self): pass\n", "one", "def one(self,\n            b):\n        x = 1\n\n        return x"},
		{"a.py", "class A:\n    def one(self): pass\n    def two(self): pass\nb = 1\n", "one", "def one(self): pass"},
		{"a.lua", "local function f()\n  if x then\n    y()\n  end\nend\ng()", "f", "local function f()\n  if x then\n    y()\n  end\nend"},
		{"a.cpp", "static int Foo::bar(int a) const {\n  for (;;) { }\n}\nint z = bar(1);", "bar", "static int Foo::bar(int a) const {\n  for (;;) { }\n}"},
		{"a.java", "public class A {\n  @Override public void run() { go(); }\n}", "run", "@Override public void run() { go(); }"},
		{"a.sh", "run() {\n  echo \"}\" # }\n}\n", "run", "run() {\n  echo \"}\" # }\n}"},
	} {
		f := Parse(c.path, c.text)
		var got []string
		for _, s := range f.Symbols {
			if s.Name == c.name {
				got = append(got, f.text[s.Start:s.End])
			}
		}
		if len(got) != 1 || got[0] != c.want {
			t.Errorf("%s %s:\n%q\nwant %q", c.path, c.name, got, c.want)
		}
	}
	for _, s := range Parse("a.rs", "// fn no() {}\n/* fn no() {} */ const S: &str = \"\nfn no() {}\n\";").Symbols {
		if s.Name == "no" {
			t.Error("code in a comment or a text is not code")
		}
	}
}

func TestQueries(t *testing.T) {
	d := t.TempDir()
	long := "fn big() {\n    start();\n    match x {\n        A => {\n" + strings.Repeat("            deep();\n", 300) + "        }\n        B => last(),\n    }\n}\n"
	os.WriteFile(filepath.Join(d, "a.rs"), []byte("fn small() {\n    deep();\n}\n"+long), 0o600)
	os.WriteFile(filepath.Join(d, "b.js"), []byte("const one = () => { "+strings.Repeat("x();", 200)+" deep(); };\nfunction small() { one(); }\n"), 0o600)
	os.WriteFile(filepath.Join(d, "c.txt"), []byte("not code\ndeep water\n"), 0o600)
	os.WriteFile(filepath.Join(d, ".gitignore"), []byte("secret.js\n"), 0o600)
	os.WriteFile(filepath.Join(d, "secret.js"), []byte("function hidden() {}\n"), 0o600)
	if out, err := exec.Command("git", "-C", d, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	m := Build(t.Context(), d)
	has := func(s string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(s, w) {
				t.Errorf("missing %q in\n%s", w, s)
			}
		}
	}
	has(m.Show("a.rs:small", "small", "nothing", "a.rs:2-3"), "a.rs:1-3", "    deep();", "b.js:2", "nothing: not found", "a.rs:2-3")
	big := m.Show("big")
	has(big, "a.rs:4-311", "start();", "B => last()", "show a.rs:")
	if len(big) > 4000 {
		t.Error("a long function was printed whole", len(big))
	}
	found := m.Find("deep")
	has(found, "a.rs:2 in small", "a.rs:8 in big", "b.js:1 in one", "deep(); }", "more")
	if len(found) > maxShown || strings.Contains(found, strings.Repeat("x();", 100)) {
		t.Error("the search prints too much", len(found))
	}
	has(m.Outline("a.rs", "b.js"), "a.rs, 312 lines: small 1-3, big 4-311", "b.js")
	if h := m.Show("hidden") + m.Show("../../etc/passwd:1-3") + m.Outline("/etc/passwd"); strings.Contains(h, "{}") || strings.Contains(h, "root:") {
		t.Error("something outside of the project was shown", h)
	}
	if h := m.Hints("Fix `big()` and one more small thing, see one()", nil, 500); !strings.Contains(h, "a.rs:4-311 big") || strings.Contains(h, "small") || !strings.Contains(h, "b.js:1 one") {
		t.Error(h)
	}
	if !slices.IsSortedFunc(m.Files, func(a, b File) int { return strings.Compare(a.Path, b.Path) }) {
		t.Error("files are not sorted")
	}
}
