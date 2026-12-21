package ui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/atotto/clipboard"
	"github.com/charmbracelet/x/ansi"
)

// selection is text marked with the mouse. Like in Claude Code it is copied
// to the clipboard as soon as the button is released. The screen stands still
// while the mouse is dragged, so new messages cannot move the text away.
type selection struct {
	on             bool
	ax, ay, bx, by int // anchor and the current end, in screen cells
	left, right    int // the selection stays inside the column where it began
	moved          bool
	screen         []string // what was on the screen when the drag began
}

// ordered gives the start and the end of the selection in reading order.
func (s selection) ordered() (x0, y0, x1, y1 int) {
	x0, y0, x1, y1 = s.ax, s.ay, s.bx, s.by
	if y1 < y0 || (y1 == y0 && x1 < x0) {
		x0, y0, x1, y1 = x1, y1, x0, y0
	}
	return
}

// span is the part of line y that is selected, as a range of cells.
func (s selection) span(y, w int) (from, to int, ok bool) {
	if !s.on || !s.moved {
		return 0, 0, false
	}
	x0, y0, x1, y1 := s.ordered()
	if y < y0 || y > y1 {
		return 0, 0, false
	}
	from, to = s.left, s.right
	if y == y0 {
		from = max(from, x0)
	}
	if y == y1 {
		to = min(to, x1+1)
	}
	to = min(to, w)
	return from, to, from < to
}

// region is the area a drag that starts at x, y is bound to.
func (a *App) region(x, y int) (left, right int) {
	if l := a.laneAt(x, y); l != nil && len(a.dialogs) == 0 {
		for _, c := range a.cells {
			if c.l == l {
				return c.x, c.x + c.w
			}
		}
	}
	// in the updates only the text, without the time and the name
	if y > a.feedAt && y < a.feedAt+a.feedH && x >= feedText {
		return feedText, a.w
	}
	return 0, a.w
}

func (a *App) selStart(m tea.Mouse) {
	l, r := a.region(m.X, m.Y)
	a.sel = selection{on: true, ax: m.X, ay: m.Y, bx: m.X, by: m.Y, left: l, right: r, screen: a.screen}
}

func (a *App) selDrag(m tea.Mouse) {
	if !a.sel.on {
		return
	}
	a.sel.bx = min(max(m.X, a.sel.left), a.sel.right-1)
	a.sel.by = min(max(m.Y, 0), max(0, len(a.sel.screen)-1))
	a.sel.moved = a.sel.moved || a.sel.bx != a.sel.ax || a.sel.by != a.sel.ay
}

// selEnd finishes the drag, copies the text and lets the screen go on.
func (a *App) selEnd(m tea.Mouse) tea.Cmd {
	if !a.sel.on {
		return nil
	}
	a.selDrag(m)
	if !a.sel.moved && len(a.dialogs) == 0 {
		if file := a.pictureAt(m.X, m.Y); file != "" {
			a.sel = selection{}
			return a.show(file)
		}
	}
	text := a.sel.text()
	a.sel = selection{}
	if text == "" {
		return nil
	}
	return a.copy(text)
}

// text is the plain text under the selection.
func (s selection) text() string {
	var out []string
	for y, ln := range s.screen {
		if from, to, ok := s.span(y, ansi.StringWidth(ln)); ok && !isPicture(ln) {
			out = append(out, strings.TrimRight(ansi.Strip(ansi.Cut(ln, from, to)), " "))
		}
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// highlight turns the colours of the selected cells around.
func (s selection) highlight() []string {
	out := make([]string, len(s.screen))
	for y, ln := range s.screen {
		w := ansi.StringWidth(ln)
		from, to, ok := s.span(y, w)
		if !ok || isPicture(ln) {
			out[y] = ln
			continue
		}
		out[y] = ansi.Cut(ln, 0, from) + "\x1b[7m" + ansi.Strip(ansi.Cut(ln, from, to)) + "\x1b[27m" + ansi.Cut(ln, to, w)
	}
	return out
}

// copy uses OSC 52, which also works over ssh, and the system clipboard.
func (a *App) copy(s string) tea.Cmd {
	a.say(fmt.Sprintf("copied %d characters", len([]rune(s))))
	return tea.Batch(tea.SetClipboard(s), func() tea.Msg {
		_ = clipboard.WriteAll(s) // no clipboard tool installed is fine, OSC 52 may still work
		return nil
	})
}

// say shows a short notice in the bottom line. It stays out of the updates,
// so it neither moves them nor gets copied.
func (a *App) say(s string) { a.flash, a.flashAt = s, time.Now() }

// startCopy opens choosing a message with the keyboard.
func (a *App) startCopy() {
	a.zoom, a.status = false, false
	a.feed.mark = nil
	a.moveCopy(-1)
	if a.feed.mark == nil {
		a.say("nothing to copy yet")
	}
}

// moveCopy goes to the previous or next message. Notes of the app are skipped.
func (a *App) moveCopy(d int) {
	es := a.feed.entries
	i := len(es)
	for j, e := range es {
		if e == a.feed.mark {
			i = j
		}
	}
	for i += d; i >= 0 && i < len(es); i += d {
		if es[i].from != "qrt" && strings.TrimSpace(es[i].text) != "" {
			a.feed.mark = es[i]
			return
		}
	}
}

func (a *App) copyKey(s string) tea.Cmd {
	switch s {
	case "up", "k", "left":
		a.moveCopy(-1)
	case "down", "j", "right":
		a.moveCopy(1)
	case "pgup":
		for range 5 {
			a.moveCopy(-1)
		}
	case "pgdown":
		for range 5 {
			a.moveCopy(1)
		}
	case "enter", "y", "c", "space":
		text := strings.TrimSpace(a.feed.mark.text)
		a.feed.mark, a.feed.scroll = nil, 0
		return a.copy(text)
	case "esc", "q", "alt+c":
		a.feed.mark, a.feed.scroll = nil, 0
	}
	return nil
}

// navKey is the keyboard control of the columns and the updates. It returns
// false when the key is not one of them.
func (a *App) navKey(s string) (tea.Cmd, bool) {
	n := len(a.lanes)
	if n == 0 {
		return nil, false
	}
	switch s {
	case "alt+left", "alt+h":
		a.focus = (a.focus + n - 1) % n
	case "alt+right", "alt+l":
		a.focus = (a.focus + 1) % n
	case "alt+up", "alt+k":
		a.scrollLane(3)
	case "alt+down", "alt+j":
		a.scrollLane(-3)
	case "alt+pgup":
		a.scrollLane(10)
	case "alt+pgdown":
		a.scrollLane(-10)
	case "ctrl+home":
		a.feed.scroll = 1 << 30
	case "ctrl+end":
		a.feed.scroll = 0
		a.scrollLane(-1 << 30)
	case "ctrl+y":
		a.startCopy()
		if a.feed.mark == nil {
			return nil, true
		}
		return a.copyKey("enter"), true
	case "ctrl+f", "alt+z":
		a.zoom, a.status = !a.zoom, false
	case "alt+o":
		a.status, a.statusAt = !a.status, 0
	case "alt+p":
		a.togglePause()
	default:
		if len(s) == 5 && s[:4] == "alt+" && s[4] >= '1' && s[4] <= '9' {
			if i := int(s[4] - '1'); i < n {
				a.focus = i
			}
			return nil, true
		}
		return nil, false
	}
	return nil, true
}

func (a *App) togglePause() {
	switch {
	case a.paused:
		a.resume()
	case a.busy():
		a.pause()
	default:
		a.say("nothing is running")
	}
}

// scrollLane moves the focused column.
func (a *App) scrollLane(d int) {
	l := a.lanes[a.focus]
	l.scroll = max(0, l.scroll+d)
}

// keys is the list for /help.
const keys = `tab, alt+←/→, alt+1…9            pick the model you talk to
alt+↑/↓, alt+pgup/pgdn            scroll its column
ctrl+f                            enlarge its column
pgup/pgdn, ctrl+home/end          scroll the updates
alt+c                             copy a message: ↑↓ choose, enter copy
ctrl+y                            copy the last message
alt+o                             tasks of the plan and spent tokens
alt+p                             pause and resume
alt+enter, ctrl+j                 new line in the message
! before a message                interrupts the working model right away
↑/↓                               earlier messages you wrote
ctrl+←/→                          jump over words
esc                               close or clear
ctrl+c                            quit
Mouse: dragging marks text and copies it when you let go, a click enlarges a picture.
`

// footer shows as many hints as fit, the way out always.
func (a *App) footer() string {
	if time.Since(a.flashAt) < 3*time.Second {
		return fit(" "+green.Render(a.flash), a.w)
	}
	hints := []string{"tab model", "alt+c copy", "alt+o status", "pgup/pgdn updates", "ctrl+f enlarge", "alt+p pause", "alt+↑↓ column"}
	switch {
	case a.feed.mark != nil:
		hints = []string{"↑↓ choose a message", "enter copy", "esc back"}
	case a.status:
		hints = []string{"esc back", "pgup/pgdn scroll"}
	}
	const end = "ctrl+c quit"
	s := ""
	for _, h := range hints {
		if width(s)+width(h)+len(end)+7 > a.w {
			break
		}
		s += h + " · "
	}
	return fit(" "+dim.Render(s+end), a.w)
}
