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

// Proposals need no plan: one model makes them in the conversation, without
// research, and the number it is told is the one the picture gets.
func TestProposalsWithoutPlan(t *testing.T) {
	r := setup(t)
	research, asked := false, ""
	r.g.f = func(context.Context, agent.Request, agent.OnPerm) (string, error) {
		research = true
		return `{"understanding":"u"}`, nil
	}
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		if q.Model == agent.DefaultModels[agent.Opus] {
			return `{"understanding":"wants to see","questions":[],"direct":"sonnet"}`, nil
		}
		asked = q.Prompt
		put(q.Temp, "a.png", picture(t))
		return "Which one?\n@image: " + q.Temp + "/a.png · Návrh 8: tiché menu", nil
	}
	r.e.Plan("pošli mi 4 návrhy menu")
	if err := r.wait(); err != nil {
		t.Fatal(err, r.logs)
	}
	if research || !strings.Contains(asked, "4 návrhy menu") || !strings.Contains(asked, "gets number 1 ") {
		t.Errorf("research %v, %q", research, asked)
	}
	if l := r.e.images(); len(l) != 1 || l[0].Caption != "tiché menu" {
		t.Errorf("%+v", l)
	}
	if r.e.Unfinished() != "" || !strings.Contains(r.e.nextImage(), "number 2 ") {
		t.Error("the planning stayed open or the number is wrong")
	}
}

// Drafts outside the project are judged by the user, not by a final check.
func TestNoFinalCheckOfDrafts(t *testing.T) {
	r := setup(t)
	dir := filepath.Join(r.p.CacheDir(), "drafts")
	final := false
	r.c.f = func(_ context.Context, q agent.Request, _ agent.OnPerm) (string, error) {
		final = final || strings.Contains(q.Prompt, "All tasks of the plan are done")
		if q.Edit {
			os.MkdirAll(dir, 0o700)
			put(dir, "a.png", picture(t))
		}
		return `{"ok":true,"issues":[],"report":"fine"}`, nil
	}
	r.g.f = r.c.f
	r.plan(project.Task{ID: "T1", Title: "a", Agent: agent.Sonnet, Files: []string{dir}}, project.Task{ID: "T2", Title: "b", Agent: agent.Opus, Files: []string{dir}, Deps: []string{"T1"}})
	r.e.Execute()
	if err := r.wait(); err != nil || final {
		t.Error(err, "final check:", final)
	}
}

// Without Neon a big change from the conversation goes to the lead.
func TestBigChangeWithoutNeon(t *testing.T) {
	r := setup(t)
	const rule = "ask Opus for a short check"
	if strings.Contains(checking(r.e.config(), agent.Sonnet), rule) {
		t.Error("two checks at once")
	}
	r.p.Config.Off = []agent.Worker{agent.Neon}
	r.e.Reload()
	if !strings.Contains(checking(r.e.config(), agent.Sonnet), rule) || strings.Contains(checking(r.e.config(), agent.Helium), rule) {
		t.Error("nobody checks Sonnet, or Helium is checked twice")
	}
	if s := ImageFileRE.ReplaceAllString("Which?\n[image 3: a, b, file /x/3.png]\nend", ""); s != "Which?\nend" {
		t.Errorf("%q", s)
	}
}
