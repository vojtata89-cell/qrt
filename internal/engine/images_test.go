package engine

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qrt/internal/agent"
	"qrt/internal/project"
)

func picture(t *testing.T) string {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Pictures are kept with a number, the next message knows their files and the
// gallery shows them. Private files and other content do not get in.
func TestImages(t *testing.T) {
	r := setup(t)
	outside := t.TempDir()
	put(outside, "secret.png", picture(t))
	first := true
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if first {
			first = false
			put(q.Temp, "a.png", picture(t))
			put(q.Temp, "b.png", picture(t))
			put(q.Temp, "c.png", "not a picture")
			os.Symlink(filepath.Join(outside, "secret.png"), filepath.Join(q.Temp, "link.png"))
			return "Which one?\n@image: " + q.Temp + "/a.png · dark <menu>\n@image: `" + q.Temp + "/b.png` · light\n@image: " + q.Temp + "/c.png · text\n@image: " +
				q.Temp + "/link.png · link\n@image: " + outside + "/secret.png · secret", nil
		}
		return "ok", nil
	}
	if _, err := r.e.Gallery(""); err == nil {
		t.Error("an empty gallery opened")
	}
	r.e.Chat([]agent.Worker{agent.Opus}, "", "show me proposals")
	if err := r.wait(); err != nil {
		t.Fatal(err)
	}
	l := r.e.images()
	if len(l) != 2 || l[0].Caption != "dark <menu>" || l[1].N != 2 || l[1].From != "Opus" {
		t.Fatalf("%+v", l)
	}
	os.RemoveAll(r.p.TempDir())
	page, err := r.e.Gallery("")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(page)
	if s := string(b); !strings.Contains(s, "dark &lt;menu&gt;") || !strings.Contains(s, `src="2.png"`) {
		t.Error(s)
	}
	f, err := r.e.Gallery("2")
	if b, _ := os.ReadFile(f); err != nil || string(b) != picture(t) {
		t.Error("the picture is not kept", err)
	}
	if _, err := r.e.Gallery("../2"); err == nil {
		t.Error("a wrong number opened something")
	}
	talk := ""
	for _, s := range r.e.talk {
		talk += s.Text + "\n"
	}
	if !strings.Contains(talk, "[image 2: light, file "+f+"]") || strings.Contains(talk, "@image") {
		t.Error(talk)
	}
}

// Drafts made outside the project are a result too, git just does not see them.
func TestTaskOutsideProject(t *testing.T) {
	r := setup(t)
	drafts := filepath.Join(r.p.CacheDir(), "drafts")
	make := true
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if q.Edit && make {
			os.MkdirAll(drafts, 0o700)
			put(drafts, "a.png", picture(t))
			return "done\n@image: " + drafts + "/a.png · draft", nil
		}
		return `{"ok":true,"issues":[],"report":"fine"}`, nil
	}
	r.g.f = r.c.f
	r.answer = func(*Dialog) Reply { return pick(optSkip) }
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet, Files: []string{drafts + "/"}})
	r.e.Execute()
	if err := r.wait(); err != nil {
		t.Fatal(err, r.titles)
	}
	if p := r.e.Pictures(picturesHead + "\n- 1 draft"); len(p) != 1 || p[0].W != 4 || p[0].PNG == "" {
		t.Errorf("%+v", p)
	}
	// nothing made there is still an obstacle
	make = false
	os.RemoveAll(drafts)
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet, Files: []string{drafts + "/"}})
	r.e.Execute()
	if r.wait() == nil {
		t.Error("a task without any result passed")
	}
}
