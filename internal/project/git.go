package project

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Git runs git in a folder and returns its output.
func Git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitIn(ctx, dir, "", args...)
}

func gitIn(ctx context.Context, dir, stdin string, args ...string) (string, error) {
	return gitEnv(ctx, dir, stdin, nil, args...)
}

func gitEnv(ctx context.Context, dir, stdin string, env []string, args ...string) (string, error) {
	base := []string{"-c", "commit.gpgsign=false", "-c", "core.quotepath=false",
		// the output is read by the app, so the user's own look of it must not apply
		"-c", "color.ui=false", "-c", "diff.noprefix=false", "-c", "diff.mnemonicPrefix=false"}
	if f := ignorePath(); fileExists(f) {
		base = append(base, "-c", "core.excludesFile="+f)
	}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_EDITOR=true", "LC_ALL=C")
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return out.String(), fmt.Errorf("git %s: %s", args[0], msg)
	}
	return out.String(), nil
}

// junk are by-products that never belong in a project.
const junk = "__pycache__/\n*.pyc\n.pytest_cache/\nnode_modules/\n.venv/\n.DS_Store\n"

func ignorePath() string {
	d, _ := os.UserCacheDir()
	return filepath.Join(d, "qrt", "ignore")
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// writeIgnores joins the user's global gitignore with the junk list.
func writeIgnores() error {
	var own []byte
	b, _ := exec.Command("git", "config", "--global", "--type=path", "--get", "core.excludesFile").Output()
	if path := strings.TrimSpace(string(b)); path != "" {
		own, _ = os.ReadFile(path)
	} else if d, err := os.UserConfigDir(); err == nil {
		own, _ = os.ReadFile(filepath.Join(d, "git", "ignore"))
	}
	if err := os.MkdirAll(filepath.Dir(ignorePath()), 0o700); err != nil {
		return err
	}
	return WriteFile(ignorePath(), append([]byte(junk), own...))
}

func gitTrim(ctx context.Context, dir string, args ...string) (string, error) {
	s, err := Git(ctx, dir, args...)
	return strings.TrimSpace(s), err
}

func hasIdentity(dir string) bool {
	_, err := Git(context.Background(), dir, "var", "GIT_COMMITTER_IDENT")
	return err == nil
}

// InitGit creates a repository if needed, with an empty first commit.
func InitGit(dir string) error {
	ctx := context.Background()
	if !IsRepoRoot(dir) {
		if _, err := Git(ctx, dir, "init"); err != nil {
			return err
		}
	}
	if !hasIdentity(dir) {
		return errors.New("git does not know your name, set user.name and user.email")
	}
	if _, err := Git(ctx, dir, "rev-parse", "--verify", "HEAD"); err != nil {
		if _, err := Git(ctx, dir, "commit", "--allow-empty", "-m", "Start project"); err != nil {
			return err
		}
	}
	return nil
}

// IsRepoRoot says whether the folder is the root of a repository.
func IsRepoRoot(dir string) bool {
	top, err := gitTrim(context.Background(), dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}
	real, err := filepath.EvalSymlinks(dir)
	return err == nil && top == real
}

func HasCommit(dir string) bool {
	_, err := Git(context.Background(), dir, "rev-parse", "--verify", "HEAD")
	return err == nil
}

const notData = ":(exclude).qrt"

// Dirty lists uncommitted files outside .qrt.
func (p *Project) Dirty(ctx context.Context) ([]string, error) {
	s, err := Git(ctx, p.Dir, "status", "--porcelain", "--", ".", notData)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if len(l) > 3 {
			out = append(out, l[3:])
		}
	}
	return out, nil
}

// ChangedSince lists files in a folder that are not committed and were written
// after the given time.
func ChangedSince(ctx context.Context, dir string, t time.Time) []string {
	s, err := Git(ctx, dir, "status", "--porcelain", "-z", "--no-renames", "--untracked-files=all", "--", ".", notData)
	if err != nil {
		return nil
	}
	t = t.Add(-20 * time.Millisecond) // file systems keep a slightly older time
	var out []string
	for _, l := range strings.Split(s, "\x00") {
		if len(l) <= 3 {
			continue
		}
		if st, err := os.Stat(filepath.Join(dir, l[3:])); err == nil && st.Mode().IsRegular() && !st.ModTime().Before(t) {
			out = append(out, l[3:])
		}
	}
	return out
}

func (p *Project) CommitAll(ctx context.Context, msg string) error {
	if _, err := Git(ctx, p.Dir, "add", "-A", "--", ".", notData); err != nil {
		return err
	}
	_, err := Git(ctx, p.Dir, "commit", "-m", msg)
	return err
}

func (p *Project) Head(ctx context.Context) (string, error) {
	return gitTrim(ctx, p.Dir, "rev-parse", "HEAD")
}

func (p *Project) Branch(ctx context.Context) string {
	s, _ := gitTrim(ctx, p.Dir, "rev-parse", "--abbrev-ref", "HEAD")
	return s
}

// Worktree is a separate copy of the project for one agent.
type Worktree struct {
	p    *Project
	Dir  string
	Base string
	tip  string // our last commit, the base when there is none
}

// NewWorktree copies the last commit. An old copy with the same name is dropped.
func (p *Project) NewWorktree(ctx context.Context, name string) (*Worktree, error) {
	if !ValidName(name) {
		return nil, errors.New("invalid working copy name")
	}
	head, err := p.Head(ctx)
	if err != nil {
		return nil, err
	}
	w := &Worktree{p: p, Dir: filepath.Join(p.CacheDir(), "wt", name), Base: head, tip: head}
	w.Remove()
	if err := os.MkdirAll(filepath.Dir(w.Dir), 0o700); err != nil {
		return nil, err
	}
	if _, err := Git(ctx, p.Dir, "worktree", "add", "--detach", w.Dir, head); err != nil {
		return nil, err
	}
	return w, nil
}

func (w *Worktree) Remove() {
	ctx := context.Background()
	Git(ctx, w.p.Dir, "worktree", "remove", "--force", w.Dir)
	os.RemoveAll(w.Dir)
	Git(ctx, w.p.Dir, "worktree", "prune")
}

// Commit squashes all changes since the base into one commit. It returns false
// when nothing changed.
func (w *Worktree) Commit(ctx context.Context, msg string) (bool, error) {
	if _, err := Git(ctx, w.Dir, "add", "-A"); err != nil {
		return false, err
	}
	if _, err := Git(ctx, w.Dir, "reset", "--soft", w.Base); err != nil {
		return false, err
	}
	// agents do not change qrt settings
	if _, err := Git(ctx, w.Dir, "reset", "-q", w.Base, "--", ".qrt"); err != nil && !strings.Contains(err.Error(), "did not match") {
		return false, err
	}
	if _, err := Git(ctx, w.Dir, "diff", "--cached", "--quiet"); err == nil {
		w.tip = w.Base // earlier work was taken back, a reset must not return it
		return false, nil
	}
	if _, err := Git(ctx, w.Dir, "commit", "--no-verify", "-m", msg); err != nil {
		return false, err
	}
	var err error
	w.tip, err = gitTrim(ctx, w.Dir, "rev-parse", "HEAD")
	return err == nil, err
}

// Tree names the content of the last commit, the same content has the same name.
func (w *Worktree) Tree(ctx context.Context) string {
	s, _ := gitTrim(ctx, w.Dir, "rev-parse", "HEAD^{tree}")
	return s
}

// Reset returns the copy to the last commit, for example after a review.
func (w *Worktree) Reset(ctx context.Context) error {
	if _, err := Git(ctx, w.Dir, "reset", "--hard", w.tip); err != nil {
		return err
	}
	_, err := Git(ctx, w.Dir, "clean", "-fd")
	return err
}

func (w *Worktree) Diff(ctx context.Context) (string, error) {
	return Git(ctx, w.Dir, "diff", "--no-ext-diff", w.Base, "HEAD")
}

func (w *Worktree) Stat(ctx context.Context) string {
	s, _ := gitTrim(ctx, w.Dir, "diff", "--no-ext-diff", "--shortstat", w.Base, "HEAD")
	return s
}

// Sizes lists the changed files with the number of lines.
func (w *Worktree) Sizes(ctx context.Context) string {
	s, _ := gitTrim(ctx, w.Dir, "diff", "--no-ext-diff", "--stat=100", w.Base, "HEAD")
	return s
}

// Tip is the last commit of the work.
func (w *Worktree) Tip() string { return w.tip }

// Since returns what changed after an earlier Tip.
func (w *Worktree) Since(ctx context.Context, tip string) (string, error) {
	return Git(ctx, w.Dir, "diff", "--no-ext-diff", tip, "HEAD")
}

// Snapshot names the content of a folder as it is right now, not committed.
// It is the same name that Tree gives once exactly this gets committed.
func Snapshot(ctx context.Context, dir string) string {
	index, err := gitTrim(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return ""
	}
	tmp, err := os.CreateTemp("", "qrt-index-")
	if err != nil {
		return ""
	}
	defer os.Remove(tmp.Name())
	b, err := os.ReadFile(index) // the real one knows the files already, which is faster
	if err == nil {
		_, err = tmp.Write(b)
	}
	tmp.Close()
	if err != nil {
		return ""
	}
	env := "GIT_INDEX_FILE=" + tmp.Name()
	if _, err := gitEnv(ctx, dir, "", []string{env}, "add", "-A"); err != nil {
		return ""
	}
	s, _ := gitEnv(ctx, dir, "", []string{env}, "write-tree")
	return strings.TrimSpace(s)
}

// Take brings unfinished work from a branch into the copy, not committed. It
// returns false when the work no longer fits the project.
func (w *Worktree) Take(ctx context.Context, branch string) bool {
	if _, err := Git(ctx, w.Dir, "rev-parse", "--verify", "refs/heads/"+branch); err != nil {
		return false
	}
	if _, err := Git(ctx, w.Dir, "merge", "--squash", branch); err != nil {
		w.Reset(ctx)
		return false
	}
	_, err := Git(ctx, w.Dir, "diff", "--cached", "--quiet")
	return err != nil // there is something to continue from
}

// DropBranch removes a branch with unfinished work that is no longer needed.
func (p *Project) DropBranch(name string) {
	if strings.HasPrefix(name, "qrt/") {
		Git(context.Background(), p.Dir, "branch", "-D", name)
	}
}

// Keep stores the work in a branch so a failure does not lose it.
func (w *Worktree) Keep(name string) (string, error) {
	ctx := context.Background()
	for i := 1; ; i++ {
		b := fmt.Sprintf("qrt/%s-%d", name, i)
		if _, err := Git(ctx, w.Dir, "rev-parse", "--verify", "refs/heads/"+b); err == nil {
			continue
		}
		_, err := Git(ctx, w.Dir, "branch", b, "HEAD")
		return b, err
	}
}

// Update moves the work onto the current project state. It returns conflicting files.
func (w *Worktree) Update(ctx context.Context) ([]string, error) {
	head, err := w.p.Head(ctx)
	if err != nil || head == w.Base {
		return nil, err
	}
	_, merr := Git(ctx, w.Dir, "merge", "--no-verify", "--no-edit", head)
	s, err := Git(ctx, w.Dir, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	conflicts := strings.FieldsFunc(s, func(r rune) bool { return r == 0 })
	if merr != nil && len(conflicts) == 0 {
		return nil, merr
	}
	w.Base = head
	return conflicts, nil
}

// Resolved finishes the merge if no conflict markers are left.
func (w *Worktree) Resolved(ctx context.Context, files []string) error {
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(w.Dir, f))
		if err == nil && (strings.Contains(string(b), "\n<<<<<<< ") || strings.HasPrefix(string(b), "<<<<<<< ")) {
			return fmt.Errorf("%s still has a conflict", f)
		}
	}
	if _, err := Git(ctx, w.Dir, "add", "-A"); err != nil {
		return err
	}
	if _, err := Git(ctx, w.Dir, "rev-parse", "--verify", "MERGE_HEAD"); err != nil {
		return nil // the agent already committed the merge
	}
	_, err := Git(ctx, w.Dir, "commit", "--no-verify", "--no-edit")
	return err
}

// Land moves the project branch to the finished commit. It never overwrites by force.
func (w *Worktree) Land(ctx context.Context) error {
	c, err := gitTrim(ctx, w.Dir, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	_, err = Git(ctx, w.p.Dir, "merge", "--ff-only", c)
	return err
}

// Apply carries the changes into the project without a commit.
func (w *Worktree) Apply(ctx context.Context) error {
	d, err := Git(ctx, w.Dir, "diff", "--no-ext-diff", "--binary", w.Base, "HEAD")
	if err != nil {
		return err
	}
	_, err = gitIn(ctx, w.p.Dir, d, "apply", "--whitespace=nowarn")
	return err
}
