<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/banner-en-dark.svg">
  <img alt="museloop: an agent scheduling layer" src="images/banner-en.svg" width="100%">
</picture>

# museloop

An Agent scheduling layer: it watches the board, picks up tasks,
hands them to the Codex CLI inside isolated git worktrees, then verifies the result,
opens the pull request, handles the feedback, and moves on to the next task.

中文版：[README.md](README.md)

## Architecture

![museloop architecture](images/architecture.svg)

## Highlights

- **Single binary, no container dependency**: no Docker, no always-on database server;
  uses git, codex CLI and ssh/gh.
- **Real isolation**: one `git worktree` per issue, with four lifecycle hooks for external actions.
- **Feedback-driven**: a red CI run, an unfinished review or a merge conflict sends the agent
  back on its own — nobody has to nudge it.
- **Traceable**: SQLite (WAL) records the whole chain: who claimed what, what ran, what it cost.
- **Clear human boundary**: agents never block waiting for input; anything needing you lands
  in the review inbox.

## Commands

| Command | Purpose | Phase |
|---|---|---|
| `musey init` | Generate the two-layer configuration skeleton | 1 |
| `musey serve` | Start the engine | 1 |
| `musey doctor` | Health check | 1 |
| `musey status` | Engine status | 1 |
| `musey project list\|show\|add\|archive` | Projects | 1 |
| `musey issue list\|show\|add\|claim\|release` | Issues | 1 |
| `musey dispatch <issue-id>` | Dispatch one issue manually | 1 |
| `musey run list\|show\|watch` | Runs | 1 |
| `musey role list\|show` | Roles | 2 |
| `musey inbox list\|approve\|reject\|rerun` | Review inbox | 2 |
| `musey workspace list\|clean` | Workspaces | 1 |
| `musey version` | Version | 1 |
| `musey say "<one sentence>"` | Start a task conversationally | 4 |
| `musey flow list\|show\|run` | Flow templates | 4 |
| `musey schedule list\|add\|rm` | Scheduled jobs | 4 |
| `musey cost report` | Cost report | 3 |
| `musey pricing update\|show` | Price table | 3 |
| `musey upgrade` | Check for a new release | 5 |

## License

[MIT](LICENSE) © musey
