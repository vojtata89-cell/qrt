# qrt

A quartet of models, Opus, Neon, Sonnet and Helium, working together in one terminal, built on Claude Code and the Antigravity CLI. It uses the installed `claude` and `agy` apps with your own login, no API keys needed.

## Start

```
./install.sh     # needs Go, builds the app and adds the command qrt
qrt              # or qrt project-folder
```

Run `./install.sh` again after an update. An open window tells you when it still runs the old version.

1. `/new name` creates a project in `~/projects`, `/open` opens an existing one.
2. `/plan idea` starts the questions. Meanwhile another model searches the web and the project.
3. `/execute` carries out the plan. Agents work in separate copies and review each other.

`/help` shows the other commands.

## Screen

- **Columns**, one per model: what it is doing step by step, which tests it runs and how they ended. Never source code.
- **Updates** below: everything the models write to you and to each other.
- **Top right**: 5-hour and weekly limits of both apps.

Keyboard:

| Keys | What they do |
|---|---|
| `tab`, `alt+←/→`, `alt+1…9` | pick the model you talk to |
| `alt+↑/↓`, `ctrl+f` | scroll or enlarge its column |
| `pgup/pgdn`, `ctrl+home/end` | scroll the updates |
| `alt+c` | copy a message: `↑↓` choose, `enter` copy |
| `ctrl+y` | copy the last message |
| `alt+o` or `/status` | tasks of the plan and spent tokens |
| `alt+p` | pause and resume |
| `alt+enter`, `ctrl+j` | new line in the message |
| `esc` | close a view, clear the text |

Dragging the mouse marks text and copies it when you let go. `ctrl+←/→` jumps over words in the text you write.

The app itself is in English. The models answer in the language you write in.

## Team

| Member | Job |
|---|---|
| Opus | the main planner: asks, plans, does the most complex tasks, approves the work of Neon and adjusts it a little, checks the final result |
| Neon | writes the biggest code, checks Sonnet, deeper research |
| Sonnet | medium code: features and fixes in a few files, finishing what others started, tests; checks Helium |
| Helium | web search and research, searching in the project, small edits, running tests |

When a task fails review twice, a stronger model takes over. When an app has less than 10% of its limit left, the other one gets the work. `/team opus neon` picks who works and `/team all` brings everyone back, `/model` changes the models, `/effort helium high` how much each one thinks, `/orchestrator` the lead.

Work runs at the same time where it can. Opus decides in the plan what does not depend on each other, and the order is shown under the plan. When one part only needs to know what another will provide, both tasks get the same agreement and start together instead of waiting. The model that checks the plan also looks for needless waiting. By itself qrt runs at most two Claude agents (Opus beside Sonnet, never two of the same) and two Gemini agents, and only one of an app that has used 75% of its limit. Every task has its own copy of the project and tasks that change the same files wait for each other. `/swarm claude 2 gemini 3` sets the numbers by hand, `/swarm auto` returns to this.

### Pictures

Ask for proposals, for example `@opus show me 3 proposals of a new menu`. The models send pictures, which appear right in the updates in kitty and Ghostty, a click enlarges one. The app numbers and keeps them (the last 100 of each project), `/images` opens them side by side in the browser and `/images 2` a single one. In other terminals only this way works. Then write which number you like. `/plan` with a wish for proposals goes straight to one model too, a whole plan would cost several times more. Taking and looking at pictures costs tokens, so they do it only when you want to see something.

### How they talk to each other

- All models share one conversation. It includes planning, chat and work on tasks, so what you told Opus in `/plan` is known to Sonnet in the chat. It is kept after you close the app, `/clear` starts a new one.
- Every model knows which app and project it is in, who is on the team, who leads and who is writing to it.
- They write to each other, for example `Sonnet → Opus`. The one who is asked can ask someone else. During `/execute` they can ask for advice too.
- Sonnet checks Helium and Neon checks Sonnet. Neon also checks code and changes before commits for Opus, and Opus approves from its verdict instead of reading the code itself. Checks stay small: only what the work is about.
- Opus decides the approach for bigger work and gets called when tests keep failing.
- Ask "what is Neon doing?" (or "co dělá Neon?") while they work and the app answers itself, right away and without tokens.
- You can write while they work, the message waits for the next step. With `!` at the beginning it interrupts the working model right away, for example `! do not push yet`. `@all hello` asks everyone.
- Publishing and deleting needs your clear yes. This is an instruction for the models. To be asked by the app itself, set it in `/permissions`.

### When something goes wrong

- A model that repeats the same text, or says nothing for 15 minutes with no step running, is stopped and starts once more.
- A plan or an idea that belongs to another project is recognized before any work. The app offers to switch there and takes the plan and your answers along.
- A task that cannot be done, or one where no file changed, is not reviewed again and again and no stronger model takes it over. Everybody waits and the app asks you. `enter` stops the plan.
- A review may use about 80k tokens with Claude and 120k with Gemini, then the app stops it and asks for the verdict. A second review of the same task gets only the reported problems and what changed since, and less than half of that.
- The app itself sees which tests passed and on exactly which code. Reviewers and the final check are told not to run them again. When anything changed after the tests, they are run again.
- A task gets at most 6 reviews. After every 500k tokens in one job the app asks whether to go on. It asks between steps, so a step that already runs is finished first.
- `/stop`, `/quit` or closing the window keeps the work. `/plan` without an idea continues interrupted planning, `/execute` continues unfinished tasks, and a model you talk to remembers what it was doing.
- A task finished in the conversation instead of `/execute` is marked as done in the plan by the models.

### Saving the limit

- The app keeps a map of the code: every function and type and the lines where it is. It is made without a model and only changed files are read again. A task comes with the places it talks about, and the models look into the code with `qrt code show NAME`, `qrt code find TEXT` and `qrt code map FILE`, which print only that part. You can use them too.
- Whoever changes files leaves short notes: which file and function, what it does now, how to check it. Research during planning leaves them too. Colleagues get them, and so does the same model in a new conversation, instead of reading the code again. When the file changes later, the note is marked as old.
- The models are told to start from those places and to look only at the parts they need instead of reading whole files, and to hand over big work in parts.
- A conversation longer than 200k tokens, or 60k after an hour of silence, is replaced by a new one. The model gets a summary of what was said, so it does not pay for the whole history with every step.
- Gemini forgets a loaded conversation within minutes, so one over 100k tokens is replaced after 2 minutes of silence, and every research during planning starts a new one.
- The column shows how much a model read and how much it wrote, and for how long it has been thinking. Long thinking shows nothing else, that is normal. `/status` also shows what everyone is doing now. `/status` says which limit it comes from.

The team does not pay off for small things. It is cheaper to give those to one model, for example `@sonnet fix the typo`.

## Where things are

- `.qrt/plan.md`: the plan, can be edited by hand
- `.qrt/roles/*.md`: your own roles, the header can set `agent` and `model`
- `.qrt/commands/*.md`: your own commands, `$ARGS` is replaced by the text after the command
- `~/.config/qrt/`: models, permissions, the conversation and notes of each project and spent tokens
- `~/.cache/qrt/`: temporary working copies and temporary files of the models, cleaned after a day

The permissions you choose apply to projects you open for the first time too. Unfinished work stays in a branch named `qrt/<task>-<number>` until the task is done.

## Tests

```
go test -race ./...
```
