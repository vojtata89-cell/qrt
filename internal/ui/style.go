package ui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"qrt/internal/agent"
)

var (
	fg     = lipgloss.NewStyle().Foreground(lipgloss.Color("#c9d4f2"))
	dim    = lipgloss.NewStyle().Foreground(lipgloss.Color("#7384ad"))
	line   = lipgloss.NewStyle().Foreground(lipgloss.Color("#2b4480"))
	blue   = lipgloss.NewStyle().Foreground(lipgloss.Color("#6f98ee"))
	bold   = lipgloss.NewStyle().Foreground(lipgloss.Color("#ffffff")).Bold(true)
	warn   = lipgloss.NewStyle().Foreground(lipgloss.Color("#e8c268"))
	bad    = lipgloss.NewStyle().Foreground(lipgloss.Color("#e87a7a"))
	green  = lipgloss.NewStyle().Foreground(lipgloss.Color("#8fd6a8"))
	picked = lipgloss.NewStyle().Foreground(lipgloss.Color("#ffffff")).Background(lipgloss.Color("#10244e"))
)

// workerStyle gives every model its own colour.
func workerStyle(w agent.Worker) lipgloss.Style {
	c := map[agent.Worker]string{agent.Opus: "#c9a6ff", agent.Neon: "#6fd0ee", agent.Sonnet: "#e8b08a", agent.Helium: "#8fd6a8"}[w]
	return lipgloss.NewStyle().Foreground(lipgloss.Color(c)).Bold(true)
}

func width(s string) int { return ansi.StringWidth(s) }

func cut(s string, w int) string {
	if w <= 0 {
		return ""
	}
	return ansi.Truncate(s, w, "…")
}

// fit cuts or pads a line to exactly the width w.
func fit(s string, w int) string {
	s = cut(s, w)
	return s + strings.Repeat(" ", max(0, w-width(s)))
}

func wrap(s string, w int) []string {
	if w < 1 {
		return nil
	}
	return strings.Split(ansi.Wrap(s, w, "/"), "\n")
}

func rule(title string, w int) string {
	if title == "" {
		return line.Render(strings.Repeat("─", max(0, w)))
	}
	t := cut(title, w-4)
	return line.Render("─ ") + t + " " + line.Render(strings.Repeat("─", max(0, w-3-width(t))))
}

func bar(used float64, w int) string {
	n := int(used*float64(w) + 0.5)
	if used > 0 && n == 0 {
		n = 1
	}
	n = min(max(n, 0), w)
	st := blue
	if used >= 0.9 {
		st = bad
	} else if used >= 0.7 {
		st = warn
	}
	return st.Render(strings.Repeat("━", n)) + line.Render(strings.Repeat("━", w-n))
}

func window(w agent.Window, now time.Time) string {
	if !w.Known {
		return dim.Render(fit("checking", 13))
	}
	used := w.Used
	if !w.Reset.IsZero() && now.After(w.Reset) {
		used = 0
	}
	return bar(used, 8) + fg.Render(fmt.Sprintf("%3.0f %%", used*100))
}

func tokens(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d tokens", n)
	}
	return fmt.Sprintf("%dk tokens", (n+500)/1000)
}

func clock(d time.Duration) string {
	s := int(d.Seconds())
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%02d:%02d", s/60, s%60)
}
