# qrt

A quartet of models, Opus, Neon, Sonnet and Helium, working together in one terminal, built on Claude Code and the Antigravity CLI. It uses the installed `claude` and `agy` apps with your own login, no API keys needed.

## Start

```
go build -o qrt .
./qrt            # or ./qrt project-folder
```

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
| `esc` | close a view, clear the text |

Dragging the mouse marks text and copies it when you let go. `ctrl+←/→` jumps over words in the text you write.

The app itself is in English. The models answer in the language you write in.

## Team

| Member | Job |
|---|---|
| Opus | the main planner: asks, plans, approves the work of Neon and adjusts it a little, checks the final result |
| Neon | writes and checks the biggest code, deeper research |
| Sonnet | with Helium: searching, smaller code, tests; checks Helium |
| Helium | with Sonnet: web search and research, smaller code, tests; checks Sonnet |

When a task fails review twice, a stronger model takes over. When an app has less than 10% of its limit left, the other one gets the work. `/team opus neon` picks who works and `/team all` brings everyone back, `/model` changes the models, `/effort helium high` how much each one thinks, `/orchestrator` the lead.

### How they talk to each other

- All models share one conversation. It includes planning, chat and work on tasks, so what you told Opus in `/plan` is known to Sonnet in the chat. It is kept after you close the app, `/clear` starts a new one.
- Every model knows which app and project it is in, who is on the team, who leads and who is writing to it.
- They write to each other, for example `Sonnet → Opus`. The one who is asked can ask someone else. During `/execute` they can ask for advice too.
- Sonnet and Helium check each other, Opus approves what Neon writes. Checks stay small: only what the work is about.
- Opus decides the approach for bigger work and gets called when tests keep failing.
- You can write while they work, the message waits for the next step. `@all hello` asks everyone.

The team does not pay off for small things. It is cheaper to give those to one model, for example `@sonnet fix the typo`.

## Where things are

- `.qrt/plan.md`: the plan, can be edited by hand
- `.qrt/roles/*.md`: your own roles, the header can set `agent` and `model`
- `.qrt/commands/*.md`: your own commands, `$ARGS` is replaced by the text after the command
- `~/.config/qrt/`: models, permissions, the conversation of each project and spent tokens
- `~/.cache/qrt/`: temporary working copies

Unfinished work stays in a branch named `qrt/<task>-<number>`.

## Tests

```
go test -race ./...
```
