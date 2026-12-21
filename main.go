// qrt connects Claude Code and the Antigravity CLI in one terminal.
package main

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"

	"qrt/internal/agent"
	"qrt/internal/codemap"
	"qrt/internal/project"
	"qrt/internal/ui"
)

func main() {
	// the models use it to look into the code without reading whole files
	if len(os.Args) > 2 && os.Args[1] == "code" {
		wd, _ := os.Getwd()
		os.Exit(codemap.Main(os.Args[2:], wd, os.Stdout))
	}
	if len(os.Args) > 2 || (len(os.Args) == 2 && (os.Args[1] == "-h" || os.Args[1] == "--help")) {
		fmt.Println("Usage: qrt [project folder]\n\nWithout a folder it opens the project in the current folder, if there is one.\n\nLooking into the code of a project:\n" + strings.ReplaceAll(codemap.Usage, "BIN", "qrt"))
		return
	}
	dir := ""
	if len(os.Args) == 2 {
		dir = project.ResolveOpen(os.Args[1])
		if !project.IsRepoRoot(dir) || !project.HasCommit(dir) {
			fmt.Fprintln(os.Stderr, "This folder is not a git project with history. Start qrt and use /open or /new.")
			os.Exit(1)
		}
	} else if wd, err := os.Getwd(); err == nil {
		if has(wd, ".qrt") && project.IsRepoRoot(wd) || has(wd, ".bridge") && project.IsRepoRoot(wd) {
			dir = wd
		}
	}

	events := make(chan any, 256)
	app := ui.NewApp(map[agent.Kind]agent.Agent{
		agent.Claude: agent.ClaudeCLI{},
		agent.Gemini: agent.GeminiCLI{},
	}, func(m any) { events <- m }, dir)
	for _, x := range []struct{ bin, without string }{
		{"claude", "Claude Code (claude) is not installed, so Opus and Sonnet cannot work. Install it and log in, or continue with /team neon helium."},
		{"agy", "The Antigravity CLI (agy) is not installed, so Neon and Helium cannot work. Install it and log in, or continue with /team opus sonnet."},
		{"git", "git is not installed. qrt needs it for every project."},
	} {
		if _, err := exec.LookPath(x.bin); err != nil {
			app.Notes = append(app.Notes, x.without)
		}
	}
	prog := tea.NewProgram(app, tea.WithoutSignalHandler())

	// text arrives in tiny pieces, so it is sent in batches
	go func() {
		for m := range events {
			batch := ui.BatchMsg{m}
			timer := time.After(40 * time.Millisecond)
		collect:
			for {
				select {
				case m := <-events:
					batch = append(batch, m)
				case <-timer:
					break collect
				}
			}
			prog.Send(batch)
		}
	}()
	// closing the terminal window must not lose the work of the agents
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sig
		prog.Send(ui.CloseMsg{})
	}()
	_, err := prog.Run()
	app.Shutdown()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func has(dir, name string) bool {
	st, err := os.Stat(filepath.Join(dir, name))
	return err == nil && st.IsDir()
}
