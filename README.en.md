# museloop

An Agent scheduling layer: it watches the board, picks up tasks,
hands them to the Codex CLI inside isolated git worktrees, then verifies the result,
opens the pull request, handles the feedback, and moves on to the next task.

中文版：[README.md](README.md)

## The goal

**Thousands of agents running on one or more projects at the same time, each doing its own thing.**

That is the endgame: the engine owns the queue, a worker pool scales out horizontally, and
agents run in parallel across execution nodes. Scale comes from the number of nodes, not from
the thickness of any single one.

Every agent takes one issue and works inside its own worktree: its own thread, its own context,
its own cost ledger. The engine is the driver — it claims, isolates, dispatches, verifies and
feeds feedback back. A human only steps in at the end to approve.

Quota is split per project (ADR 0019), so scale is not about overloading one node: each
project has its own repository, gates, roles, budget and concurrency allowance, and none
starves another. See [ADR 0022](docs/adr/0022-终局规模与多机执行池.md).

## Architecture

![museloop architecture](docs/architecture.svg)

The scheduling kernel sits in the middle: task sources are synced in, the kernel gives every
issue its own isolated worktree and Codex session, the execution layer does the work, four
verification layers and the feedback loop send problems back to the original thread, and every
action is traced into the observation surface.

## Current status

The specification is final and the code is being built in five delivery phases.
**Phase one (core loop) and most of phase two (verification & feedback) are merged into `dev`.**

| Phase | Content | Status |
|---|---|---|
| Specification | Scope and acceptance for the five phases | Done, see [docs/规格-总览.md](docs/规格-总览.md) |
| 1. Core loop | Storage, issue model, GitHub/GitLab adapters, claiming & leases, dispatch, worktree isolation, app-server driver | Mostly done (GitLab live write-back awaits credentials) |
| 2. Verification & feedback | Four verification layers, seven reaction kinds, human gates, review inbox | Mostly done (reaction detectors and retry escalation in progress) |
| 3. UI & ledger | Dashboard, JSON API, Prometheus, cost ledger | API contract unified; UI in progress |
| 4. Orchestration | Soft dispatch, scheduled jobs, roles, conditional routing, conversational start, LOOP templates | Not started |
| 5. Completion & production | Remaining five task sources, crash recovery, packaging & docs | Not started |

Acceptance entry point: `scripts/acceptance.sh` (static checks, unit and contract tests,
deliberate-failure counterexamples, real closed-loop e2e, GitLab policy — one command).
Per-ticket mapping: [docs/验收对照表.md](docs/验收对照表.md).

## Highlights

- **Local-first, single binary**: no Docker, no always-on database server; uses the git,
  codex CLI and ssh/gh already on your machine.
- **Real isolation**: one `git worktree` per issue, with four lifecycle hooks for external actions.
- **Feedback-driven**: a red CI run, an unfinished review or a merge conflict sends the agent
  back on its own — nobody has to nudge it.
- **Traceable**: SQLite (WAL) records the whole chain: who claimed what, what ran, what it cost.
- **Clear human boundary**: agents never block waiting for input; anything needing you lands
  in the review inbox.

## Commands

The CLI is `musey` (the product is museloop; the command takes the author name).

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

The phase column says which delivery phase a command belongs to; what actually exists is
whatever is on the `dev` branch. Full table: [docs/规格-接口.md](docs/规格-接口.md).

## Documentation

| File | Content |
|---|---|
| [docs/规格-总览.md](docs/规格-总览.md) | Scope, components, five delivery phases, hard constraints, non-goals |
| [docs/功能规格.md](docs/功能规格.md) | Feature-by-feature specification and acceptance criteria |
| [docs/规格-架构.md](docs/规格-架构.md) | Components, directory layout, key sequences, concurrency model |
| [docs/规格-数据表.md](docs/规格-数据表.md) | SQLite tables and indexes |
| [docs/规格-接口.md](docs/规格-接口.md) | CLI commands, HTTP endpoints, Prometheus metrics, OpenAPI |
| [docs/规格-界面.md](docs/规格-界面.md) | Dashboard pages |
| [docs/功能选型.md](docs/功能选型.md) | Which feature came from Sortie and which from LoopForge |
| [docs/adr/](docs/adr/) | Architecture decision records |
| [docs/research/](docs/research/) | Research notes: project comparison, evidence on parallel scale |
| [GLOSSARY.md](GLOSSARY.md) | Glossary |

## Credits

The feature design draws on three open-source projects; code and specifications are handled
under their respective licenses:

- [Sortie](https://github.com/sortie-ai/sortie) (Apache-2.0) — feedback reactions, Codex
  protocol integration, cost brakes
- [LoopForge](https://github.com/Tencent/LoopForge) (MIT) — flow orchestration, roles,
  human gates, approval inbox
- [OpenAI Symphony](https://github.com/openai/symphony) (Apache-2.0) — the orchestration loop
  specification, the in-repo policy file (its `WORKFLOW.md` ↔ our repo-level `museloop.yaml`)
  and its observability requirements. It ships an Elixir reference implementation; we adopt
  it as a specification reference only, not as a feature source.

Reference checkouts live at `~/Desktop/museloop-ref/` and are read-only. Attribute any
reused specification or logic as their licenses require.

## License

MIT, see [LICENSE](LICENSE). Author: musey.
