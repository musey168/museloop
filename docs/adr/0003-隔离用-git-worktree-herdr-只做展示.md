# 0003. 隔离用 git worktree，herdr 只做展示与派工位

## 背景

museloop 的隔离层沿用 Sortie 的形态：目录 `workspace.root/<工单号>` + 四个生命周期钩子。
问题是要不要让引擎去调用 herdr 的 worktree 能力来开/收 worktree。

已核实（实测，2026-12-11）：

- herdr app 有官方 worktree mod：`~/.config/herdr-app/mods/worktree/main.js`（411 行）。
  菜单入口齐全：全局菜单 `mods/menu/main.js:67-68`「New worktree / Open worktree / Remove worktree」，
  新建菜单 `mods/new-menu/main.js:106-107` 同名入口。
- 但它是**给人点的 UI 弹窗**：内部直接跑 `git worktree add`（`worktree/main.js:217`）/
  `git worktree remove --force`（`:270`），再 `run("space.new", {folder: path, ...})`（`:222`）开 space。
- **没有可编程接口**：`herdr-app commands` 共 874 条，无任何 worktree 命令；
  socket 只接受 `do` / `ls` / `commands` / `status` 四个方法；无 HTTP API。
- space 本身就是 worktree 的展示层：`mods/menu/main.js:16` 写明 space 的 checkout 状态为
  `main`（主检出）/ `linked`（linked worktree）/ `null`（非 git）。
- herdr 的 worktree mod 默认建在 `~/.herdr/worktrees/<仓库名>/<分支名>`
  （`worktree/main.js:18` 读 `worktrees.directory`，节点的 `settings.json` 未配置），
  与现用约定 `~/Desktop/mwt/<票号>` 不同。

## 决定

**两段式：git 管 checkout，herdr 管「看得见」和派工位。**

| 环节 | 执行者 | 动作 |
|---|---|---|
| 建工作区 | museloop 引擎 | `git worktree add <workspace.root>/<工单号> -b <分支> <base>` |
| 让它可见（可选） | museloop 引擎 | `herdr-app do space.new --folder <路径> --argv '["codex"]'` |
| 收工作区 | museloop 引擎 | `git worktree remove --force <路径>` + `herdr-app do space.close` |

不试图调用 herdr 的 worktree 功能（无可编程入口），不让 herdr 参与 checkout 生命周期。

目录约定沿用现状：`workspace.root` 默认 `~/Desktop/mwt`，子目录名 = 工单号，
分支名 `feat-<工单号>-<slug>`（与 `~/Desktop/mwt/102` → `feat-102-brand-batch2` 一致）。

## 后果

- 四个生命周期钩子的内容是**一条 git 命令**，不依赖 herdr 版本，不受 herdr 升级影响。
- herdr 那一段是可选增强：没有它，引擎照样能跑，只是你在 herdr 界面里看不到这个工单。
- 引擎自己管 worktree，就必须自己管清理：worktree 会在 `.git/worktrees/` 留元数据，
  目录删了元数据还在，「删目录前」钩子要一并 `git worktree remove`。
- 派工时可用 `herdr-app do space.new --argv '["codex"]'` 把工单开成一个 space，
  让你在熟悉的界面里盯；但这不是必须的，终端内直接跑 codex 也行。

## 参考

- `~/.config/herdr-app/mods/worktree/main.js`
- `~/.config/herdr-app/mods/menu/main.js:16,67-68`
- `docs/adr/0002-参考项目复用策略.md`
