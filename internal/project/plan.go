package project

import (
	"errors"
	"fmt"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"

	"qrt/internal/agent"
)

type Task struct {
	ID    string       `json:"id"`
	Title string       `json:"title"`
	Agent agent.Worker `json:"agent"`
	Role  string       `json:"role"`
	Deps  []string     `json:"deps"`
	Files []string     `json:"files"`
	Body  string       `json:"body"`
	Done  bool         `json:"-"`
}

type Plan struct {
	Title   string `json:"title"`
	Summary string `json:"summary"`
	Tasks   []Task `json:"tasks"`
}

func (p Plan) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n\n%s\n", strings.TrimSpace(p.Title), demote(p.Summary))
	for _, t := range p.Tasks {
		fmt.Fprintf(&b, "\n## %s: %s\n- agent: %s\n", t.ID, strings.TrimSpace(t.Title), t.Agent)
		if t.Role != "" {
			fmt.Fprintf(&b, "- role: %s\n", t.Role)
		}
		if len(t.Deps) > 0 {
			fmt.Fprintf(&b, "- depends on: %s\n", strings.Join(t.Deps, ", "))
		}
		if len(t.Files) > 0 {
			fmt.Fprintf(&b, "- files: %s\n", strings.Join(t.Files, ", "))
		}
		if t.Done {
			b.WriteString("- status: done\n")
		}
		fmt.Fprintf(&b, "\n%s\n", demote(t.Body))
	}
	return b.String()
}

// place is a planned path in one form. A pattern stands for its whole folder.
func place(file string) string {
	if i := strings.IndexAny(file, "*?["); i >= 0 {
		file = file[:strings.LastIndexByte(file[:i], '/')+1]
	}
	return path.Clean(file)
}

// Overlaps says whether two tasks change the same files.
func (t Task) Overlaps(o Task) bool {
	for _, a := range t.Files {
		for _, b := range o.Files {
			if a, b := place(a), place(b); a == b || a == "." || b == "." || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/") {
				return true
			}
		}
	}
	return false
}

// Steps groups the tasks by when they can run: those in one step do not wait
// for each other and do not change the same files. Fits says whether there is a
// free agent for one more task in a step.
func (p Plan) Steps(fits func(step []Task, t Task) bool) [][]Task {
	var out [][]Task
	at := map[string]int{}
	left := p.Tasks
	for len(left) > 0 {
		var later []Task
		for _, t := range left {
			n, ready := 0, true
			for _, d := range t.Deps {
				s, ok := at[d]
				ready = ready && ok
				n = max(n, s+1)
			}
			if !ready {
				later = append(later, t)
				continue
			}
			for n < len(out) && (slices.ContainsFunc(out[n], t.Overlaps) || !fits(out[n], t)) {
				n++
			}
			for n >= len(out) {
				out = append(out, nil)
			}
			out[n] = append(out[n], t)
			at[t.ID] = n
		}
		if len(later) == len(left) { // an unknown task or a circle
			return append(out, later)
		}
		left = later
	}
	return out
}

// demote lowers headings in text so they do not look like task headings.
func demote(s string) string {
	ls := strings.Split(strings.TrimSpace(s), "\n")
	for i, l := range ls {
		if strings.HasPrefix(l, "# ") || strings.HasPrefix(l, "## ") {
			ls[i] = "###" + strings.TrimLeft(l, "#")
		}
	}
	return strings.Join(ls, "\n")
}

var taskRE = regexp.MustCompile(`^## +([\p{L}\p{N}_-]+): *(.*)$`)

func list(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.Trim(strings.TrimSpace(x), "`"); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// ParsePlan reads a plan, also after manual edits.
func ParsePlan(s string) (Plan, error) {
	var p Plan
	var cur *Task
	meta := false
	var body []string
	flush := func() {
		txt := strings.TrimSpace(strings.Join(body, "\n"))
		if cur == nil {
			p.Summary = txt
		} else {
			cur.Body = txt
			p.Tasks = append(p.Tasks, *cur)
		}
		body = nil
	}
	for _, l := range strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n") {
		if m := taskRE.FindStringSubmatch(l); m != nil {
			flush()
			cur, meta = &Task{ID: m[1], Title: m[2]}, true
			continue
		}
		if cur == nil && p.Title == "" && strings.HasPrefix(l, "# ") {
			p.Title = strings.TrimSpace(l[2:])
			continue
		}
		if meta && strings.TrimSpace(l) != "" {
			if kv, ok := strings.CutPrefix(strings.TrimSpace(l), "- "); ok {
				if k, v, ok := strings.Cut(kv, ":"); ok {
					v = strings.TrimSpace(v)
					known := true
					switch strings.ToLower(strings.TrimSpace(k)) {
					case "agent":
						a, ok := agent.ParseWorker(v)
						if !ok {
							return p, fmt.Errorf("task %s has an unknown agent \"%s\"", cur.ID, v)
						}
						cur.Agent = a
					case "role":
						cur.Role = v
					case "depends on", "depends", "závisí", "zavisi":
						cur.Deps = list(v)
					case "files", "soubory":
						cur.Files = list(v)
					case "status", "stav":
						cur.Done = v == "done" || v == "hotovo"
					default:
						known = false
					}
					if known {
						continue
					}
				}
			}
			meta = false
		}
		body = append(body, l)
	}
	flush()
	return p, p.Validate()
}

// Validate checks the tasks and their dependencies.
func (p Plan) Validate() error {
	if len(p.Tasks) == 0 {
		return errors.New("the plan has no tasks")
	}
	by := map[string]Task{}
	for _, t := range p.Tasks {
		if !ValidName(t.ID) {
			return fmt.Errorf("invalid task id \"%s\"", t.ID)
		}
		if _, dup := by[t.ID]; dup {
			return fmt.Errorf("task %s is in the plan twice", t.ID)
		}
		if w, ok := agent.ParseWorker(string(t.Agent)); !ok || w != t.Agent {
			return fmt.Errorf("task %s has no agent", t.ID)
		}
		by[t.ID] = t
	}
	state := map[string]int{}
	var visit func(string) error
	visit = func(id string) error {
		if state[id] == 1 {
			return fmt.Errorf("tasks depend on each other in a circle (%s)", id)
		}
		if state[id] == 2 {
			return nil
		}
		state[id] = 1
		for _, d := range by[id].Deps {
			if _, ok := by[d]; !ok {
				return fmt.Errorf("task %s depends on missing task %s", id, d)
			}
			if err := visit(d); err != nil {
				return err
			}
		}
		state[id] = 2
		return nil
	}
	for _, t := range p.Tasks {
		if err := visit(t.ID); err != nil {
			return err
		}
	}
	return nil
}

func (p *Project) LoadPlan() (Plan, error) {
	b, err := os.ReadFile(p.PlanPath())
	if err != nil {
		return Plan{}, errors.New("the project has no plan yet, start with /plan")
	}
	return ParsePlan(string(b))
}

func (p *Project) SavePlan(pl Plan) error {
	return WriteFile(p.PlanPath(), []byte(pl.Markdown()))
}

// MarkDone marks a task as done and leaves the rest of the file alone.
func (p *Project) MarkDone(id string) error {
	b, err := os.ReadFile(p.PlanPath())
	if err != nil {
		return err
	}
	already := map[string]bool{}
	if pl, err := ParsePlan(string(b)); err == nil {
		for _, t := range pl.Tasks {
			already[t.ID] = t.Done
		}
	}
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		out = append(out, l)
		if m := taskRE.FindStringSubmatch(l); m != nil && m[1] == id && !already[id] {
			out = append(out, "- status: done")
		}
	}
	return WriteFile(p.PlanPath(), []byte(strings.Join(out, "\n")))
}
