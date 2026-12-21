// Package project holds settings, roles, commands, the plan and git work.
package project

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"qrt/internal/agent"
)

type Permissions string

const (
	PermAsk  Permissions = "ask"
	PermEdit Permissions = "edit"
	PermAll  Permissions = "all"
)

// Config lives outside the project so agents cannot widen their own
// permissions and a downloaded project cannot set them.
type Config struct {
	Permissions Permissions             `json:"permissions"`
	Allow       []string                `json:"allow"`
	Team        map[agent.Worker]string `json:"team"` // model of each team member
	Off         []agent.Worker          `json:"off"`  // members taken off the team
	// thinking levels of Claude models, Gemini has the level in the model name
	Efforts   map[agent.Worker]string `json:"efforts"`
	OldEffort string                  `json:"effort,omitempty"` // one level for both, from the first version
	Lead      agent.Worker            `json:"lead"`
	// how many agents of each app work at once, nil = the app decides
	Lanes    map[agent.Kind]int `json:"lanes"`
	LanesSet bool               `json:"lanesSet,omitempty"` // the user chose the numbers
	Roles    []string           `json:"roles"`              // empty = all
}

func defaultConfig() Config {
	return Config{
		Permissions: PermEdit,
		Team:        maps.Clone(agent.DefaultModels),
		Lead:        agent.Opus,
	}
}

// On says whether the member is on the team.
func (c Config) On(w agent.Worker) bool { return !slices.Contains(c.Off, w) }

// Members are the models on the team, there is always at least one.
func (c Config) Members() []agent.Worker {
	var out []agent.Worker
	for _, w := range agent.Workers {
		if c.On(w) {
			out = append(out, w)
		}
	}
	return out
}

// Auto says that the user did not set how many agents work at once.
func (c Config) Auto() bool { return c.Lanes == nil }

// Limit is how many agents of an app may work at once. On its own the app lets
// two of each work, see also Engine.room.
func (c Config) Limit(k agent.Kind) int {
	if c.Auto() {
		return 2
	}
	return max(1, c.Lanes[k])
}

// Level is the thinking level of a member, "default" when the app decides.
func (c Config) Level(w agent.Worker) string {
	level := c.Efforts[w]
	if w.Kind() == agent.Gemini {
		_, level = agent.SplitLevel(c.Team[w])
	}
	if level == "" {
		return "default"
	}
	return level
}

// Shown is the model as written in its column, with the level.
func (c Config) Shown(w agent.Worker) string {
	if l := c.Efforts[w]; l != "" && w.Kind() == agent.Claude {
		return c.Team[w] + " · " + l
	}
	return c.Team[w]
}

type Project struct {
	Dir    string
	Config Config
	lock   *os.File
}

func (p *Project) Name() string { return filepath.Base(p.Dir) }

func (p *Project) key() string {
	h := sha256.Sum256([]byte(p.Dir))
	return fmt.Sprintf("%s-%x", p.Name(), h[:5])
}

func (p *Project) configPath() string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "qrt", "projects", p.key()+".json")
}

// StatePath is a file with what the app remembers about the project, such as
// the shared conversation. It is outside the project, so agents cannot change
// it by accident and it never gets into git.
func (p *Project) StatePath(name string) string {
	return strings.TrimSuffix(p.configPath(), ".json") + "." + name
}

// UsagePath is the record of spent tokens in all projects.
func UsagePath() string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "qrt", "usage.jsonl")
}

// CacheDir is where working copies of the project live.
func (p *Project) CacheDir() string {
	d, _ := os.UserCacheDir()
	return filepath.Join(d, "qrt", p.key())
}

// TempDir is for temporary files of the agents. Opening the project cleans it.
func (p *Project) TempDir() string { return filepath.Join(p.CacheDir(), "tmp") }

func (p *Project) cleanTemp() error {
	ents, _ := os.ReadDir(p.TempDir())
	for _, x := range ents {
		if i, err := x.Info(); err == nil && time.Since(i.ModTime()) > 24*time.Hour {
			os.RemoveAll(filepath.Join(p.TempDir(), x.Name()))
		}
	}
	return os.MkdirAll(p.TempDir(), 0o700)
}

func (p *Project) DataDir() string  { return filepath.Join(p.Dir, ".qrt") }
func (p *Project) PlanPath() string { return filepath.Join(p.DataDir(), "plan.md") }

func defaultsPath() string {
	d, _ := os.UserConfigDir()
	return filepath.Join(d, "qrt", "defaults.json")
}

// SaveDefault makes the permissions the user chose apply to new projects too.
func SaveDefault(p Permissions) error {
	b, err := json.Marshal(map[string]Permissions{"permissions": p})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(defaultsPath()), 0o700); err != nil {
		return err
	}
	return WriteFile(defaultsPath(), b)
}

func (p *Project) Save() error {
	b, err := json.MarshalIndent(p.Config, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.configPath()), 0o700); err != nil {
		return err
	}
	return WriteFile(p.configPath(), b)
}

// WriteFile replaces a file at once, so that a crash never leaves half of it.
func WriteFile(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func expand(path string) string {
	home, _ := os.UserHomeDir()
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

// ResolveNew turns a project name into a path, a bare name goes to ~/projects.
func ResolveNew(name string) string {
	name = expand(name)
	if !strings.ContainsRune(name, filepath.Separator) {
		name = expand("~/projects/" + name)
	}
	abs, _ := filepath.Abs(name)
	return abs
}

// ResolveOpen tries a path first, then a name in ~/projects.
func ResolveOpen(name string) string {
	abs, _ := filepath.Abs(expand(name))
	if st, err := os.Stat(abs); err == nil && st.IsDir() {
		return abs
	}
	return ResolveNew(name)
}

// Create starts a new project with git and a first commit.
func Create(dir string) (*Project, error) {
	if ents, err := os.ReadDir(dir); err == nil && len(ents) > 0 {
		return nil, fmt.Errorf("%s already exists and is not empty, use /open", dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := InitGit(dir); err != nil {
		return nil, err
	}
	return Open(dir)
}

// Open opens a folder that is already the root of a git repository.
func Open(dir string) (*Project, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, fmt.Errorf("folder %s does not exist", dir)
	}
	p := &Project{Dir: real, Config: defaultConfig()}
	if b, err := os.ReadFile(p.configPath()); err == nil {
		if err := json.Unmarshal(b, &p.Config); err != nil {
			return nil, fmt.Errorf("cannot read settings %s: %w", p.configPath(), err)
		}
	} else if b, err := os.ReadFile(defaultsPath()); err == nil {
		json.Unmarshal(b, &p.Config) // a project opened for the first time
	}
	p.fix()
	if err := writeIgnores(); err != nil {
		return nil, err
	}
	// the folder had another name in the first version
	if _, err := os.Stat(p.DataDir()); err != nil {
		os.Rename(filepath.Join(p.Dir, ".bridge"), p.DataDir())
	}
	for _, d := range []string{"roles", "commands"} {
		if err := os.MkdirAll(filepath.Join(p.DataDir(), d), 0o755); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(p.configPath()), 0o700); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(p.CacheDir(), 0o700); err != nil {
		return nil, err
	}
	p.lock, err = os.OpenFile(filepath.Join(p.CacheDir(), "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if syscall.Flock(int(p.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		p.lock.Close()
		return nil, errors.New("the project is already open in another qrt window")
	}
	if err := p.cleanTemp(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *Project) Close() {
	if p.lock != nil {
		p.lock.Close()
		p.lock = nil
	}
}

func (p *Project) fix() {
	d := defaultConfig()
	c := &p.Config
	if c.Team == nil {
		c.Team = d.Team
	}
	for w, m := range d.Team {
		if c.Team[w] == "" {
			c.Team[w] = m
		}
	}
	// older settings held the alias without a version
	for _, w := range []agent.Worker{agent.Opus, agent.Sonnet} {
		if c.Team[w] == string(w) {
			c.Team[w] = d.Team[w]
		}
	}
	// these numbers used to be the default and nobody chose them
	if !c.LanesSet && c.Lanes[agent.Claude] == 1 && c.Lanes[agent.Gemini] == 2 {
		c.Lanes = nil
	}
	if c.Efforts == nil {
		c.Efforts = map[agent.Worker]string{}
		if c.OldEffort != "" {
			c.Efforts[agent.Opus], c.Efforts[agent.Sonnet] = c.OldEffort, c.OldEffort
		}
	}
	c.OldEffort = ""
	if len(c.Members()) == 0 {
		c.Off = nil
	}
	// older settings held only the app name
	switch lead, ok := agent.ParseWorker(string(c.Lead)); {
	case !ok || c.Lead == "claude":
		c.Lead = d.Lead
	default:
		c.Lead = lead
	}
	// names used by the first, Czech version
	switch c.Permissions {
	case "ptat":
		c.Permissions = PermAsk
	case "vse":
		c.Permissions = PermAll
	}
	switch c.Permissions {
	case PermAsk, PermEdit, PermAll:
	default:
		c.Permissions = d.Permissions
	}
}

// Doc is a role or a custom command stored in a file with a header.
type Doc struct {
	Name string
	Meta map[string]string
	Body string
}

func (d Doc) Agent() (agent.Worker, bool) { return agent.ParseWorker(d.Meta["agent"]) }

var nameRE = regexp.MustCompile(`^[\p{L}\p{N}_-]+$`)

func ValidName(s string) bool { return nameRE.MatchString(s) }

func parseDoc(name, s string) Doc {
	d := Doc{Name: name, Meta: map[string]string{}}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if rest, ok := strings.CutPrefix(s, "---\n"); ok {
		if head, body, ok := strings.Cut(rest, "\n---"); ok {
			for _, l := range strings.Split(head, "\n") {
				if k, v, ok := strings.Cut(l, ":"); ok {
					d.Meta[strings.TrimSpace(k)] = strings.TrimSpace(v)
				}
			}
			s = body
		}
	}
	d.Body = strings.TrimSpace(s)
	return d
}

func (p *Project) docs(sub string) []Doc {
	files, _ := filepath.Glob(filepath.Join(p.DataDir(), sub, "*.md"))
	sort.Strings(files)
	var out []Doc
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".md")
		if b, err := os.ReadFile(f); err == nil && ValidName(name) {
			out = append(out, parseDoc(name, string(b)))
		}
	}
	return out
}

func (p *Project) Roles() []Doc    { return p.docs("roles") }
func (p *Project) Commands() []Doc { return p.docs("commands") }

// ActiveRoles are the roles planning may use. An empty choice means all.
func (p *Project) ActiveRoles(only []string) []Doc {
	if len(only) == 0 {
		return p.Roles()
	}
	var out []Doc
	for _, r := range p.Roles() {
		if slices.Contains(only, r.Name) {
			out = append(out, r)
		}
	}
	return out
}

func (p *Project) Role(name string) (Doc, bool) {
	for _, r := range p.Roles() {
		if r.Name == name {
			return r, true
		}
	}
	return Doc{}, false
}

func (p *Project) DocPath(sub, name string) string {
	return filepath.Join(p.DataDir(), sub, name+".md")
}

// CreateDoc creates a role or command and never overwrites one.
func (p *Project) CreateDoc(sub, name, body string) (string, error) {
	if !ValidName(name) {
		return "", errors.New("a name can only have letters, digits, dashes and underscores")
	}
	path := p.DocPath(sub, name)
	head := "---\nagent:\nmodel:\n---\n"
	if sub == "commands" {
		head = "---\nagent: sonnet\n---\n"
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return path, fmt.Errorf("%s already exists, change it with /edit", name)
		}
		return path, err
	}
	defer f.Close()
	_, err = f.WriteString(head + strings.TrimSpace(body) + "\n")
	return path, err
}
