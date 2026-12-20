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

`tab` or a click selects the model you talk to, `ctrl+f` enlarges its column, the mouse wheel scrolls what is under it.

The app itself is in English. The models answer in the language you write in.

## Team

| Member | Job |
|---|---|
| Opus | leads, asks questions, writes the plan, checks the final result, does the hardest tasks |
| Neon | heavy coding and deeper research |
| Sonnet | lighter tasks, small things, tests, reviews Neon |
| Helium | demanding coding, web search and research |

When a task fails review twice, a stronger model takes over. When an app has less than 10% of its limit left, the other one gets the work. `/team opus neon` picks who works and `/team all` brings everyone back, `/model` changes the models, `/effort helium high` how much each one thinks, `/orchestrator` the lead.

In a conversation the models know each other: `@all hello` asks everyone, and `ask Helium to look it up` makes the model write to Helium and use the reply.

The team does not pay off for small things. It is cheaper to give those to one model, for example `@sonnet fix the typo`.

## Where things are

- `.qrt/plan.md`: the plan, can be edited by hand
- `.qrt/roles/*.md`: your own roles, the header can set `agent` and `model`
- `.qrt/commands/*.md`: your own commands, `$ARGS` is replaced by the text after the command
- `~/.config/qrt/`: models, permissions and swarm of each project
- `~/.cache/qrt/`: temporary working copies

Unfinished work stays in a branch named `qrt/<task>-<number>`.

## Tests

```
go test -race ./...
```
