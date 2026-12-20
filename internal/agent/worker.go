package agent

import (
	"slices"
	"strings"
)

// Worker is a team member: a specific model with its own job.
type Worker string

const (
	Opus   Worker = "opus"
	Sonnet Worker = "sonnet"
	Neon   Worker = "neon"
	Helium Worker = "helium"
)

var Workers = []Worker{Opus, Neon, Sonnet, Helium}

// DefaultModels are the default models of the team.
var DefaultModels = map[Worker]string{
	Opus: "opus", Sonnet: "sonnet", Neon: "gemini-4-neon-high", Helium: "gemini-helium-high",
}

func (w Worker) Kind() Kind {
	if w == Neon || w == Helium {
		return Gemini
	}
	return Claude
}

func (w Worker) Label() string {
	switch w {
	case Opus:
		return "Opus"
	case Sonnet:
		return "Sonnet"
	case Neon:
		return "Neon"
	}
	return "Helium"
}

// Duty says what the member is for.
func (w Worker) Duty() string {
	switch w {
	case Opus:
		return "leads, checks the final result, hardest tasks"
	case Neon:
		return "writes the bigger code: new features, larger changes, whole modules; deeper research"
	case Sonnet:
		return "lighter tasks, small things, tests, reviews Neon"
	}
	return "web search and research, smaller and medium coding, tests"
}

// Reviewer returns who checks the member's work. It is always another model,
// and Opus is saved for the final check.
func (w Worker) Reviewer() Worker {
	switch w {
	case Opus, Helium:
		return Neon
	case Neon:
		return Sonnet
	}
	return Helium
}

// Stronger returns the stronger member that takes over after failures.
func (w Worker) Stronger() Worker {
	if w == Helium {
		return Neon
	}
	return Opus
}

// Substitute returns a stand-in from the other app for a low limit or an error.
func (w Worker) Substitute() Worker {
	switch w {
	case Opus:
		return Neon
	case Sonnet:
		return Helium
	}
	return Sonnet
}

// ParseWorker recognizes a team member. An app name means its usual member.
func ParseWorker(s string) (Worker, bool) {
	w := Worker(strings.ToLower(strings.TrimSpace(s)))
	for _, x := range Workers {
		if x == w {
			return x, true
		}
	}
	if k, ok := ParseKind(s); ok {
		return k.Default(), true
	}
	return "", false
}

// Default is the app's usual member.
func (k Kind) Default() Worker {
	if k == Claude {
		return Sonnet
	}
	return Neon
}

// ClaudeLevels are the thinking levels of Claude Code, "default" leaves it to the app.
var ClaudeLevels = []string{"default", "low", "medium", "high", "xhigh", "max"}

var geminiLevels = []string{"low", "medium", "high", "xhigh"}

// SplitLevel takes the thinking level off a Gemini model name. The level is
// empty when the name has none.
func SplitLevel(model string) (base, level string) {
	for _, l := range geminiLevels {
		if b, ok := strings.CutSuffix(model, "-"+l); ok {
			return b, l
		}
	}
	return model, ""
}

// Levels returns the thinking levels a Gemini model comes in. known is the
// list of models, when it is empty all levels are offered.
func Levels(model string, known []string) []string {
	base, level := SplitLevel(model)
	if level == "" {
		return nil
	}
	if len(known) == 0 {
		return geminiLevels
	}
	var out []string
	for _, l := range geminiLevels {
		if slices.Contains(known, base+"-"+l) {
			out = append(out, l)
		}
	}
	return out
}
