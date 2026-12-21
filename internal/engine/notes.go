package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"qrt/internal/agent"
	"qrt/internal/project"
)

// Note says what is at one place of the code, so that the next model does not
// have to read whole files to find it.
type Note struct {
	At    time.Time `json:"at"`
	From  string    `json:"from"`
	File  string    `json:"file"`
	Place string    `json:"place,omitempty"` // a function or a part, empty means the whole file
	Text  string    `json:"text,omitempty"`  // empty when only the change itself is known
	Sum   string    `json:"sum"`             // the content the note was written for
}

const (
	turnNotes = 12   // from one answer
	fileNotes = 8    // kept for one file
	allNotes  = 200  // kept for a project
	noteText  = 300  // characters of one note
	shownText = 5000 // characters of notes a model gets
)

// NoteRE finds lines with a note, such as "@note: main.go · run · starts it".
var NoteRE = regexp.MustCompile(`(?mi)^[ \t>*-]*@note:?\*{0,2}:?[ \t]*(.+)$\n?`)

// noteHow is told to everyone who may change files.
const noteHow = "When you changed files, or found out where something important is, leave notes at the very end of your answer, one line for each important place, at most 8:\n" +
	"@note: path/to/file · function or part · what it does now and how to check it\n" +
	"Name functions, not line numbers, those move. The app hides these lines from the user and gives them to colleagues, and to you when you start a new conversation. They replace reading the code again, so write what the next one will need."

// noteFound is for those who only look around and answer with JSON.
const noteFound = "Whoever plans, checks and does the work after you starts without your conversation. So before the JSON leave notes about the places you found that matter for this, one line for each, at most 10:\n" +
	"@note: path/to/file · function or part · what is there and what it depends on\n" +
	"Name functions, not line numbers. The app hides these lines and hands them to colleagues. Places that already have a note and are not marked as old do not need to be opened or noted again."

// reading keeps the biggest expense down.
const reading = "Reading is what costs the most. Start from the places and notes you were given, find the rest with grep and open only the lines around it. Read a whole file only when you rewrite most of it."

// fewSteps matters because every step sends at least two thousand tokens,
// even one that only looks whether the tests have ended.
const fewSteps = "Every step costs thousands of tokens, whatever it does, so do more in one: open all the places you need at once, join commands with &&, make all edits together. Let tests and builds run to their end in one step instead of checking on them again and again."

// commands says how to use the terminal. Who approves commands by hand needs
// them simple, otherwise fewer steps are what saves the limit.
func (e *Engine) commands() string {
	if e.config().Permissions == project.PermAll {
		return fewSteps
	}
	return simpleCommands
}

var (
	noteLink = regexp.MustCompile(`\[([^\]\n]+)\]\([^)\n]*\)`)
	noteLine = regexp.MustCompile(`(:\d+(-\d+)?|#L\d+(-L?\d+)?)$`)
)

// inside returns the path relative to the folder, or an empty text when the
// file is elsewhere or does not exist.
func inside(dir, file string) string {
	file = noteLine.ReplaceAllString(strings.Trim(strings.TrimSpace(file), "`*\"'"), "")
	if file == "" {
		return ""
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	rel, err := filepath.Rel(dir, file)
	if err != nil || !filepath.IsLocal(rel) {
		return ""
	}
	if st, err := os.Stat(file); err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return rel
}

func fileSum(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:8])
}

func parseNote(dir, line string) (Note, bool) {
	parts := strings.SplitN(noteLink.ReplaceAllString(line, "$1"), "·", 3)
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	n := Note{File: inside(dir, parts[0])}
	if n.File == "" || len(parts) < 2 {
		return n, false
	}
	if len(parts) == 3 {
		n.Place = strings.Trim(parts[1], "`*")
	}
	n.Text = strings.Join(strings.Fields(agent.Clean(parts[len(parts)-1])), " ")
	if r := []rune(n.Text); len(r) > noteText {
		n.Text = string(r[:noteText]) + "…"
	}
	return n, n.Text != ""
}

// takeNotes stores the notes of an answer and returns the answer without them.
// A file that changed without a note is stored too, at least with its name.
func (e *Engine) takeNotes(ctx context.Context, t turn, began time.Time, text string) string {
	var fresh []Note
	for _, m := range NoteRE.FindAllStringSubmatch(text, -1) {
		if n, ok := parseNote(t.dir, m[1]); ok && len(fresh) < turnNotes {
			fresh = append(fresh, n)
		}
	}
	if t.edit {
		for _, f := range project.ChangedSince(ctx, t.dir, began) {
			if !slices.ContainsFunc(fresh, func(n Note) bool { return n.File == f }) {
				fresh = append(fresh, Note{File: f})
			}
		}
	}
	if len(fresh) > 0 {
		now := time.Now()
		for i := range fresh {
			fresh[i].At, fresh[i].From, fresh[i].Sum = now, t.who.Label(), fileSum(filepath.Join(t.dir, fresh[i].File))
		}
		e.mu.Lock()
		e.notes = joinNotes(e.notes, fresh)
		if b, err := json.Marshal(e.notes); err == nil {
			os.WriteFile(e.P.StatePath("notes.json"), b, 0o600)
		}
		e.mu.Unlock()
	}
	return NoteRE.ReplaceAllString(text, "")
}

// joinNotes adds new notes, a newer one about the same place wins.
func joinNotes(old, fresh []Note) []Note {
	out := slices.DeleteFunc(slices.Clone(old), func(o Note) bool {
		return slices.ContainsFunc(fresh, func(n Note) bool { return n.File == o.File && strings.EqualFold(n.Place, o.Place) })
	})
	out = append(out, fresh...)
	count := map[string]int{}
	for i := len(out) - 1; i >= 0; i-- {
		if count[out[i].File]++; count[out[i].File] > fileNotes {
			out = slices.Delete(out, i, i+1)
		}
	}
	return out[max(0, len(out)-allNotes):]
}

func (e *Engine) loadNotes() {
	if b, err := os.ReadFile(e.P.StatePath("notes.json")); err == nil {
		json.Unmarshal(b, &e.notes)
	}
}

// notesText writes down the notes a model does not know yet: those newer than
// since and not its own, or all of them when since is zero. Notes about the
// given files go first.
func (e *Engine) notesText(dir string, me agent.Worker, since time.Time, files []string) string {
	e.mu.Lock()
	all := slices.Clone(e.notes)
	e.mu.Unlock()
	slices.Reverse(all) // the newest first
	about := func(n Note) int {
		for _, f := range files {
			if n.File == f || strings.HasPrefix(n.File, strings.TrimSuffix(f, "/")+"/") {
				return 0
			}
		}
		return 1
	}
	slices.SortStableFunc(all, func(a, b Note) int { return about(a) - about(b) })
	sums := map[string]string{}
	var b strings.Builder
	for _, n := range all {
		if !since.IsZero() && (!n.At.After(since) || n.From == me.Label()) {
			continue
		}
		sum, ok := sums[n.File]
		if !ok {
			sum = fileSum(filepath.Join(dir, n.File))
			sums[n.File] = sum
		}
		if sum == "" { // the file is gone
			continue
		}
		l := "- " + n.File
		if n.Place != "" {
			l += " · " + n.Place
		}
		if n.Text != "" {
			l += " · " + n.Text
		} else {
			l += " · changed, no details"
		}
		l += fmt.Sprintf(" [%s, %s]", n.From, n.At.Format("Jan 2 15:04"))
		if sum != n.Sum {
			l += " (old: the file has changed since, check it)"
		}
		if b.Len()+len(l) > shownText {
			b.WriteString("- (more notes left out)\n")
			break
		}
		b.WriteString(l + "\n")
	}
	if b.Len() == 0 {
		return ""
	}
	return "Notes of the team about places in the code:\n" + b.String()
}
