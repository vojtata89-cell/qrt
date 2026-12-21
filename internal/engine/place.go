package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"qrt/internal/project"
)

// SwitchMsg asks the screen to open another project once the job has ended
// and to go on there: with the plan or with the planning that moved over.
type SwitchMsg struct {
	Dir     string
	Execute bool
}

const (
	optHere   = "Stay here"
	optSwitch = "Switch to "
)

func isEmpty(dir string) bool {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, x := range ents {
		if x.Name() != ".git" && x.Name() != ".qrt" {
			return false
		}
	}
	return true
}

// siblings are the other projects next to the open one.
func (e *Engine) siblings() []string {
	parent := filepath.Dir(e.P.Dir)
	if home, _ := os.UserHomeDir(); parent == home {
		return nil
	}
	var out []string
	ents, _ := os.ReadDir(parent)
	for _, x := range ents {
		if x.IsDir() && x.Name() != e.P.Name() && !strings.HasPrefix(x.Name(), ".") {
			out = append(out, filepath.Join(parent, x.Name()))
		}
	}
	return out
}

// plain leaves only lowercase letters and digits, people write
// "deadbylarp" for dead-by-larp.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return unicode.ToLower(r)
		}
		return -1
	}, s)
}

// meant finds another project that the idea names while the open one is empty.
func (e *Engine) meant(idea string) string {
	if !isEmpty(e.P.Dir) {
		return ""
	}
	best, text := "", plain(idea)
	for _, d := range e.siblings() {
		if n := plain(filepath.Base(d)); len(n) >= 4 && strings.Contains(text, n) && !isEmpty(d) && len(d) > len(best) {
			best = d
		}
	}
	return best
}

// sibling finds another project by the name a model gave.
func (e *Engine) sibling(name string) string {
	n := plain(filepath.Base(strings.TrimSpace(name)))
	for _, d := range e.siblings() {
		if n != "" && plain(filepath.Base(d)) == n {
			return d
		}
	}
	return ""
}

// belongs finds the project a plan was really written for: the plan names it
// and has more of the planned files than the open one.
func (e *Engine) belongs(pl project.Plan) string {
	text := pl.Title + "\n" + pl.Summary
	var files []string
	for _, t := range pl.Tasks {
		text += "\n" + t.Body
		files = append(files, t.Files...)
	}
	count := func(dir string) (n int) {
		for _, f := range files {
			if !filepath.IsAbs(f) {
				f = filepath.Join(dir, f)
			} else if !strings.HasPrefix(f, dir+"/") {
				continue
			}
			if _, err := os.Stat(f); err == nil {
				n++
			}
		}
		return n
	}
	here, best, most := count(e.P.Dir), "", 0
	for _, d := range e.siblings() {
		end := `(?:[^\p{L}\p{N}_-]|$)`
		opens := regexp.MustCompile(`/open +` + regexp.QuoteMeta(filepath.Base(d)) + end).MatchString(text)
		if !opens && !regexp.MustCompile(regexp.QuoteMeta(d)+end).MatchString(text+strings.Join(files, "\n")) {
			continue
		}
		n := count(d)
		if opens && isEmpty(e.P.Dir) {
			n++
		}
		if n > here && n > most {
			best, most = d, n
		}
	}
	return best
}

// rightPlace checks before any work that the plan runs where its code is.
// It returns false when the plan does not run here.
func (e *Engine) rightPlace(ctx context.Context, pl project.Plan) (bool, error) {
	dir := e.belongs(pl)
	if dir == "" {
		return true, nil
	}
	name := filepath.Base(dir)
	a, err := e.choose(ctx, "qrt", "This plan belongs to "+name,
		fmt.Sprintf("The open project is %s, but the files of the plan are in %s. Here the models would find nothing to work on.", e.P.Name(), dir),
		Option{optSwitch + name, "moves the plan there and runs it, an older plan is kept"},
		Option{optHere, "runs the plan in " + e.P.Name()}, Option{"Cancel", "nothing will run"})
	if err != nil || a == optHere {
		return a == optHere, err
	}
	if a != optSwitch+name {
		return false, nil
	}
	to := &project.Project{Dir: dir}
	if err := setAside(to.PlanPath()); err != nil {
		return false, err
	}
	if err := os.MkdirAll(to.DataDir(), 0o755); err != nil {
		return false, err
	}
	for i := range pl.Tasks { // whatever was marked as done here was not done there
		if pl.Tasks[i].Done {
			pl.Tasks[i].Done = false
			e.log("qrt", "", "%s counts as not done, nothing of it is in %s", pl.Tasks[i].ID, name)
		}
	}
	if err := to.SavePlan(pl); err != nil {
		return false, err
	}
	os.Remove(e.P.PlanPath())
	e.log("qrt", "", "the plan moved to %s", name)
	e.emit(SwitchMsg{Dir: dir, Execute: true})
	return false, nil
}

// setAside renames a file that is about to be replaced.
func setAside(path string) error {
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	ext := filepath.Ext(path)
	return os.Rename(path, strings.TrimSuffix(path, ext)+".old-"+time.Now().Format("20060102-150405")+ext)
}

// elsewhere offers to plan in the project where the code is. It returns true
// when the planning goes on there.
func (p *planner) elsewhere(ctx context.Context, dir string) (bool, error) {
	e, name := p.e, filepath.Base(dir)
	p.stayed = true // ask only once
	a, err := e.choose(ctx, "qrt", "The code is in another project",
		fmt.Sprintf("The open project is %s, but this is about %s. A plan works only in the open project.", e.P.Name(), name),
		Option{optSwitch + name, "the planning goes on there, with your answers so far"}, Option{optHere, "plans in " + e.P.Name()})
	if err != nil || a != optSwitch+name {
		return false, err
	}
	b, err := json.Marshal(savedPlanning{p.idea, p.transcript.String(), p.last, p.round, p.ready})
	if err != nil {
		return false, err
	}
	path := (&project.Project{Dir: dir}).StatePath("planning.json")
	if err := setAside(path); err != nil {
		return false, err
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return false, err
	}
	e.emit(SwitchMsg{Dir: dir})
	return true, nil
}
