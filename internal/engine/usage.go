package engine

import (
	"bufio"
	"encoding/json"
	"os"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

// use is one record of spent tokens, stored for all projects together.
type use struct {
	At      time.Time    `json:"at"`
	Project string       `json:"project"`
	Plan    string       `json:"plan,omitempty"`
	Task    string       `json:"task,omitempty"`
	Who     agent.Worker `json:"who"`
	Tokens  int          `json:"tokens"`
	Wrote   int          `json:"wrote,omitempty"` // the rest of the tokens was reading
}

func loadUsage() []use {
	f, err := os.Open(project.UsagePath())
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []use
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var u use
		if json.Unmarshal(sc.Bytes(), &u) == nil {
			out = append(out, u)
		}
	}
	return out
}

func (e *Engine) spend(t turn, res agent.Result) {
	tokens := res.Tokens
	if tokens == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.used[t.who] += tokens
	u := use{At: time.Now(), Project: e.P.Dir, Who: t.who, Tokens: tokens, Wrote: res.Wrote, Task: t.id}
	if t.id != "" {
		u.Plan = e.planName
	}
	e.uses = append(e.uses, u)
	appendJSON(project.UsagePath(), u)
}

// TaskView is one task of the plan for the overview.
type TaskView struct {
	ID, Title string
	Who       agent.Worker
	Status    string // "waiting", "working", "in review", "done", "failed"
	WaitsFor  []string
	Tokens    int
}

// Overview is the state of the plan and of the spending.
type Overview struct {
	Title string // empty without a plan
	Tasks []TaskView
	Done  int
	// tokens of each member for this plan, today and in the last seven days
	Plan, Today, Week map[agent.Worker]int
}

func (e *Engine) setTask(id, status string, who agent.Worker) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tasks[id] = TaskView{Who: who, Status: status}
}

func (e *Engine) Overview() Overview {
	o := Overview{Plan: map[agent.Worker]int{}, Today: map[agent.Worker]int{}, Week: map[agent.Worker]int{}}
	pl, err := e.P.LoadPlan()
	e.mu.Lock()
	defer e.mu.Unlock()
	byTask := map[string]int{}
	now := time.Now()
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	for _, u := range e.uses {
		if u.At.After(today) {
			o.Today[u.Who] += u.Tokens
		}
		if now.Sub(u.At) < 7*24*time.Hour {
			o.Week[u.Who] += u.Tokens
		}
		if err == nil && u.Project == e.P.Dir && u.Plan == pl.Title && u.Plan != "" {
			o.Plan[u.Who] += u.Tokens
			byTask[u.Task] += u.Tokens
		}
	}
	if err != nil {
		return o
	}
	o.Title = pl.Title
	done := map[string]bool{}
	for _, t := range pl.Tasks {
		done[t.ID] = t.Done
	}
	for _, t := range pl.Tasks {
		v := TaskView{ID: t.ID, Title: t.Title, Who: t.Agent, Status: "waiting", Tokens: byTask[t.ID]}
		if live, ok := e.tasks[t.ID]; ok && e.planName == pl.Title {
			v.Status, v.Who = live.Status, live.Who
		}
		if t.Done {
			v.Status = "done"
			o.Done++
		}
		if v.Status == "waiting" {
			for _, d := range t.Deps {
				if !done[d] {
					v.WaitsFor = append(v.WaitsFor, d)
				}
			}
		}
		o.Tasks = append(o.Tasks, v)
	}
	return o
}
