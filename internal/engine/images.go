package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"qrt/internal/project"
)

// Image is a picture a model sent to the user, such as a design proposal.
type Image struct {
	N       int       `json:"n"`
	At      time.Time `json:"at"`
	From    string    `json:"from"`
	Caption string    `json:"caption"`
	File    string    `json:"file"` // name in the folder with images
}

const (
	turnImages = 8        // from one answer
	allImages  = 100      // kept for a project
	imageBytes = 15 << 20 // the biggest one
)

// ImageRE finds lines with a picture, such as "@image: menu.png · dark menu".
var ImageRE = regexp.MustCompile(`(?mi)^[ \t>*-]*@image:?\*{0,2}:?[ \t]*(.+)$\n?`)

// imageHow is told to everyone who may make files.
const imageHow = "You can show the user pictures, for example proposals of a new look, a screen or a skin, when they want to see something. End your answer with one line for each, at most 8:\n" +
	"@image: path/to/picture.png · short name and what is special about it\n" +
	"PNG, JPEG, GIF or WebP from the project or from $TMPDIR. For a design write a small HTML page in $TMPDIR and take its picture with a headless browser under its own profile (firefox --headless --no-remote --profile DIR --window-size 1280,800 --screenshot OUT.png file://PAGE), or use what the project itself draws. Look at the picture before you send it. " +
	"When the user wants proposals, send 2 to 4 that really differ, in the same size, and ask which one they like. Do not change the project before they choose. The app shows the pictures right in the conversation, keeps them and numbers them, so they need no folder of their own; the user then says for example \"number 2\", and you find the file of that number in the conversation."

var imageTypes = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

func (e *Engine) imageDir() string { return e.P.StatePath("images") }

func (e *Engine) images() []Image {
	var l []Image
	if b, err := os.ReadFile(filepath.Join(e.imageDir(), "images.json")); err == nil {
		json.Unmarshal(b, &l)
	}
	return l
}

// ownNumber is a number the model gave its proposal, only ours counts.
var ownNumber = regexp.MustCompile(`(?i)^(?:n[áa]vrh|varianta|proposal|design|option|variant)\s*\d+\s*[:,.·–-]\s*`)

// ImageFileRE finds the lines that tell models where the pictures are.
var ImageFileRE = regexp.MustCompile(`(?m)^\[image \d+: .*, file .*\]$\n?`)

// nextImage tells a model what number its next picture gets, so that the text,
// the pictures and /images all speak about the same one.
func (e *Engine) nextImage() string {
	e.imageMu.Lock()
	defer e.imageMu.Unlock()
	n := 1
	if l := e.images(); len(l) > 0 {
		n = l[len(l)-1].N + 1
	}
	return fmt.Sprintf("If you send pictures now, the first one gets number %d and the others follow. Call them by these numbers and do not number them in any other way.", n)
}

// picturesHead begins the message that brings pictures.
const picturesHead = "pictures, /images shows them side by side:"

var pictureRE = regexp.MustCompile(`(?m)^- (\d+) `)

// Picture is an image ready to be drawn in the terminal.
type Picture struct {
	N       int
	Caption string
	File    string // what was sent
	PNG     string // the same for the terminal, empty when it cannot be drawn
	W, H    int
}

// Pictures finds the images a message in the updates brought.
func (e *Engine) Pictures(text string) []Picture {
	if !strings.HasPrefix(text, picturesHead) {
		return nil
	}
	e.imageMu.Lock()
	defer e.imageMu.Unlock()
	l := e.images()
	var out []Picture
	for _, m := range pictureRE.FindAllStringSubmatch(text, -1) {
		for _, im := range l {
			if strconv.Itoa(im.N) == m[1] {
				p := Picture{N: im.N, Caption: im.Caption, File: filepath.Join(e.imageDir(), filepath.Base(im.File))}
				p.PNG, p.W, p.H = drawable(p.File)
				out = append(out, p)
			}
		}
	}
	return out
}

// drawable returns a PNG with the picture, the only format terminals read.
func drawable(file string) (string, int, int) {
	f, err := os.Open(file)
	if err != nil {
		return "", 0, 0
	}
	defer f.Close()
	c, kind, err := image.DecodeConfig(f)
	if err != nil || c.Width < 1 || c.Height < 1 || c.Width*c.Height > 50_000_000 {
		return "", 0, 0
	}
	if kind == "png" {
		return file, c.Width, c.Height
	}
	out := file + ".png"
	if _, err := os.Stat(out); err == nil {
		return out, c.Width, c.Height
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", 0, 0
	}
	m, _, err := image.Decode(f)
	if err != nil {
		return "", 0, 0
	}
	var b bytes.Buffer
	if png.Encode(&b, m) != nil || os.WriteFile(out, b.Bytes(), 0o600) != nil {
		return "", 0, 0
	}
	return out, c.Width, c.Height
}

// takeImages stores the pictures of an answer, because temporary files and
// working copies disappear, and puts their numbers and files into the text.
func (e *Engine) takeImages(t turn, text string) string {
	n := 0
	var sent []string
	text = ImageRE.ReplaceAllStringFunc(text, func(line string) string {
		n++
		file, caption, _ := strings.Cut(strings.TrimSpace(ImageRE.FindStringSubmatch(line)[1]), " · ")
		if n > turnImages {
			return ""
		}
		im, err := e.keepImage(t, strings.Trim(strings.TrimSpace(file), "`*\"'"), strings.TrimSpace(caption))
		if err != nil {
			e.bad("qrt", "a picture from %s did not arrive: %v", t.who.Label(), err)
			return fmt.Sprintf("(the picture %s did not arrive: %v)\n", filepath.Base(file), err)
		}
		sent = append(sent, fmt.Sprintf("%d %s", im.N, im.Caption))
		return fmt.Sprintf("[image %d: %s, file %s]\n", im.N, im.Caption, filepath.Join(e.imageDir(), im.File))
	})
	if len(sent) > 0 {
		e.log(t.who.Label(), "You", "%s\n- %s", picturesHead, strings.Join(sent, "\n- "))
	}
	return text
}

// keepImage copies one picture. Only the project, the current folder and the
// temporary folder are allowed, so that nothing private gets out by mistake.
func (e *Engine) keepImage(t turn, file, caption string) (Image, error) {
	if !filepath.IsAbs(file) {
		file = filepath.Join(t.dir, file)
	}
	real, err := filepath.EvalSymlinks(file)
	if err != nil {
		return Image{}, errors.New("the file does not exist")
	}
	allowed := false
	for _, d := range []string{t.dir, e.P.Dir, e.P.CacheDir()} {
		if d, err := filepath.EvalSymlinks(d); err == nil {
			rel, err := filepath.Rel(d, real)
			allowed = allowed || (err == nil && filepath.IsLocal(rel))
		}
	}
	if !allowed {
		return Image{}, errors.New("it is outside the project and the temporary folder")
	}
	st, err := os.Stat(real)
	if err != nil || !st.Mode().IsRegular() {
		return Image{}, errors.New("it is not a file")
	}
	if st.Size() > imageBytes {
		return Image{}, errors.New("it is bigger than 15 MB")
	}
	f, err := os.Open(real)
	if err != nil {
		return Image{}, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, imageBytes))
	if err != nil {
		return Image{}, err
	}
	ext := imageTypes[http.DetectContentType(b)]
	if ext == "" {
		return Image{}, errors.New("it is not a PNG, JPEG, GIF or WebP picture")
	}
	if c := ownNumber.ReplaceAllString(caption, ""); c != "" {
		caption = c
	}
	if caption == "" {
		caption = strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))
	}

	e.imageMu.Lock()
	defer e.imageMu.Unlock()
	if err := os.MkdirAll(e.imageDir(), 0o700); err != nil {
		return Image{}, err
	}
	l := e.images()
	im := Image{N: 1, At: time.Now(), From: t.who.Label(), Caption: clip(caption, 200)}
	if len(l) > 0 {
		im.N = l[len(l)-1].N + 1
	}
	im.File = strconv.Itoa(im.N) + ext
	if err := os.WriteFile(filepath.Join(e.imageDir(), im.File), b, 0o600); err != nil {
		return Image{}, err
	}
	l = append(l, im)
	for len(l) > allImages {
		old := filepath.Join(e.imageDir(), filepath.Base(l[0].File))
		os.Remove(old)
		if filepath.Ext(old) != ".png" {
			os.Remove(old + ".png")
		}
		l = l[1:]
	}
	j, err := json.Marshal(l)
	if err != nil {
		return Image{}, err
	}
	return im, project.WriteFile(filepath.Join(e.imageDir(), "images.json"), j)
}

// Gallery returns a page with all pictures side by side, the newest first, or
// the file of a single one.
func (e *Engine) Gallery(number string) (string, error) {
	e.imageMu.Lock()
	defer e.imageMu.Unlock()
	l := e.images()
	if len(l) == 0 {
		return "", errors.New("no pictures yet, ask for them, for example: @opus show me 3 proposals of a new menu")
	}
	if number != "" {
		for _, im := range l {
			if strconv.Itoa(im.N) == number {
				return filepath.Join(e.imageDir(), im.File), nil
			}
		}
		return "", fmt.Errorf("there is no picture %s", number)
	}
	var b strings.Builder
	b.WriteString(`<!doctype html><meta charset="utf-8"><title>` + html.EscapeString(e.P.Name()) + ` · pictures</title><style>
body{margin:0;padding:24px;background:#0b0b0d;color:#e8e6e1;font:15px/1.5 monospace}h1{font-size:18px;margin:0 0 20px}
main{display:grid;grid-template-columns:repeat(auto-fit,minmax(min(100%,560px),1fr));gap:24px}figure{margin:0}
img{width:100%;max-height:80vh;object-fit:contain;background:#000;border:1px solid #333}b{font-size:22px;margin-right:8px}small{color:#999}
</style><h1>` + html.EscapeString(e.P.Name()) + `</h1><main>`)
	for i := len(l) - 1; i >= 0; i-- {
		im := l[i]
		f := html.EscapeString(im.File)
		fmt.Fprintf(&b, `<figure><a href="%s"><img src="%s" alt=""></a><figcaption><b>%d</b>%s<br><small>%s · %s</small></figcaption></figure>`,
			f, f, im.N, html.EscapeString(im.Caption), html.EscapeString(im.From), im.At.Format("2 Jan 15:04"))
	}
	b.WriteString("</main>\n")
	path := filepath.Join(e.imageDir(), "index.html")
	return path, os.WriteFile(path, []byte(b.String()), 0o600)
}
