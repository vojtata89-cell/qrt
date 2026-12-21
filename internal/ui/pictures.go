package ui

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi/kitty"

	"qrt/internal/engine"
)

// Pictures are drawn with the graphics protocol of kitty: the terminal gets
// the file once and then draws it wherever placeholder characters with its
// number are, so pictures scroll and get covered like any other text.

// graphics says whether the terminal can do that. The terminal reads the files
// itself, so it has to run on the same computer.
var graphics = canDraw(os.Getenv)

func canDraw(env func(string) string) bool {
	if env("TMUX") != "" || env("SSH_CONNECTION") != "" {
		return false
	}
	return env("KITTY_WINDOW_ID") != "" || env("TERM") == "xterm-kitty" || env("TERM") == "xterm-ghostty"
}

const (
	tileMin     = 28 // room for the name under a small picture
	tileFit     = 36
	tileMax     = 72
	tileHigh    = 24
	tileGap     = 2
	maxPictures = 30 // big ones the terminal keeps in memory at once
	pictureBase = 0x510000
)

// spot is one line of a picture on the screen.
type spot struct {
	y, from, to int
	file        string
}

func isPicture(s string) bool { return strings.ContainsRune(s, kitty.Placeholder) }

// tile is the size of a picture in characters, about twice as high as wide.
func tile(p engine.Picture, room, high int) (w, h int) {
	w = min(room, tileMax)
	h = max(1, (w*p.H+p.W)/(2*p.W))
	if h > high {
		h = high
		w = min(w, max(1, 2*h*p.W/p.H))
	}
	return w, h
}

// layout is how many pictures stand side by side and how wide each may be.
func layout(ps []engine.Picture, room, high int) (int, int) {
	want := tileMin
	for _, p := range ps {
		if p.PNG != "" {
			w, _ := tile(p, tileMax, high)
			want = max(want, w)
		}
	}
	k := min(len(ps), max(1, (room+tileGap)/(want+tileGap)))
	// a slightly smaller size is better than a single picture on the next line
	if all := (room - k*tileGap) / (k + 1); len(ps) == k+1 && all >= tileFit {
		return k + 1, all
	}
	return k, min(want, (room-(k-1)*tileGap)/k)
}

// tileRoom keeps a whole picture with its name visible in the updates.
func tileRoom(h int) int { return min(tileHigh, max(6, (h-12)*3/5-4)) }

// drawPictures adds rows of pictures with their numbers under the message.
func (e *entry) drawPictures(w, left, high int) {
	room := w - left - 1
	if len(e.pics) == 0 || !graphics || room < 10 {
		return
	}
	k, tw := layout(e.pics, room, high)
	for i := 0; i < len(e.pics); i += k {
		row := e.pics[i:min(len(e.pics), i+k)]
		rows := 0
		for _, p := range row {
			if p.PNG != "" {
				_, h := tile(p, tw, high)
				rows = max(rows, h)
			}
		}
		for y := range rows {
			var b strings.Builder
			b.WriteString(strings.Repeat(" ", left))
			for x, p := range row {
				pw, ph := 0, 0
				if p.PNG != "" {
					pw, ph = tile(p, tw, high)
				}
				if y >= ph {
					pw = 0
				}
				if pw > 0 {
					at := left + x*(tw+tileGap)
					e.spots = append(e.spots, spot{len(e.lines), at, at + pw, p.File})
					id := pictureBase + p.N
					fmt.Fprintf(&b, "\x1b[38;2;%d;%d;%dm", id>>16&255, id>>8&255, id&255)
					for c := range pw {
						b.WriteRune(kitty.Placeholder)
						b.WriteRune(kitty.Diacritic(y))
						b.WriteRune(kitty.Diacritic(c))
					}
					b.WriteString("\x1b[39m")
				}
				b.WriteString(strings.Repeat(" ", tw-pw))
				if x < len(row)-1 {
					b.WriteString(strings.Repeat(" ", tileGap))
				}
			}
			e.lines = append(e.lines, fit(b.String(), w))
		}
		line := strings.Repeat(" ", left)
		for x, p := range row {
			if x > 0 {
				line += strings.Repeat(" ", tileGap)
			}
			line += fit(bold.Render(fmt.Sprint(p.N))+" "+fg.Render(p.Caption), tw)
		}
		e.lines = append(e.lines, fit(line, w), strings.Repeat(" ", w))
	}
}

// sendPictures gives the terminal the pictures it does not have yet, or not in
// this size.
func (a *App) sendPictures() string {
	if !graphics || !a.drawn || a.w == 0 {
		return ""
	}
	var b strings.Builder
	left := 0
	for i := len(a.feed.entries) - 1; i >= 0; i-- {
		e := a.feed.entries[i]
		if len(e.pics) == 0 {
			continue
		}
		if left += len(e.pics); left > maxPictures {
			e.pics, e.lines = nil, nil // an old message keeps its text and numbers
			continue
		}
		_, tw := layout(e.pics, a.w-feedText-1, a.feed.high)
		for _, p := range e.pics {
			if p.PNG == "" || tw < 1 {
				continue
			}
			w, h := tile(p, tw, a.feed.high)
			size := fmt.Sprintf("c=%d,r=%d", w, h)
			if a.sent[p.N] == size {
				continue
			}
			if a.sent == nil {
				a.sent = map[int]string{}
			}
			if a.sent[p.N] == "" {
				fmt.Fprintf(&b, "\x1b_Ga=T,U=1,q=2,f=100,t=f,i=%d,p=1,%s;%s\x1b\\", pictureBase+p.N, size, base64.StdEncoding.EncodeToString([]byte(p.PNG)))
			} else {
				fmt.Fprintf(&b, "\x1b_Ga=p,U=1,q=2,i=%d,p=1,%s\x1b\\", pictureBase+p.N, size)
			}
			a.sent[p.N] = size
		}
	}
	return b.String()
}

// pictureAt is the file of the picture under the mouse.
func (a *App) pictureAt(x, y int) string {
	if a.feedH == 0 || y <= a.feedAt || y >= a.feedAt+a.feedH {
		return ""
	}
	for _, s := range a.feed.hits {
		if s.y == y-a.feedAt-1 && x >= s.from && x < s.to {
			return s.file
		}
	}
	return ""
}

// show opens a file in its app.
func (a *App) show(path string) tea.Cmd {
	return func() tea.Msg {
		if err := openFile(path); err != nil {
			return BatchMsg{engine.LogMsg{From: "qrt", Text: "could not open the pictures: " + err.Error(), Bad: true}}
		}
		return nil
	}
}
