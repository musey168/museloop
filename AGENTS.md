# AGENTS.md

museloop 是一个新项目：Agent 调度层。盯看板捡任务 → 派给 Codex CLI 在隔离的
worktree 里执行 → 自己验证、自己提 PR、自己接反馈 → 接着干下一个。
功能清单以 `docs/功能选型.md` 为准。

**终极目标**：成千上万个 Agent 同时跑一个或多个项目，各干各的——每个 Agent 拿自己那张票、
自己那个 worktree、自己那条线程、自己那份成本账本；引擎负责认领、隔离、派工、验证、
回灌，人只在最后拍板。

路线：引擎管队列，执行机池按需横向扩，Agent 分布到多个执行节点上并行干活；
规模来自节点数量，不来自单点的资源厚度（ADR 0022）。
额度按项目切分（ADR 0019），互不拖累。
跨节点调度是**当前阶段暂不做**，不是方向排除。

当前仓库已有可运行的实现（阶段一闭环主干、阶段二验证反馈主体已合入 `dev`）：

- `cmd/musey/` —— 命令行入口（`musey`）
- `internal/` —— 引擎实现：store / tracker / scheduler / workspace / harness / server / verify / reaction / flow
- `docs/` —— 规格与验收对照
- `pricing/` —— 价格表；`scripts/` —— 验收与工具脚本

改代码前先读 `docs/规格-总览.md`；改完跑 `scripts/acceptance.sh` 验收。

## 工程铁律

**权威文件**：`/Users/csb/code.noindex/museloop/docs/agents/engineering-rules.md`

（`~/Desktop/museloop` 是同一目录的软链，仓库内路径就是 `docs/agents/engineering-rules.md`；
同目录还有 `issue-tracker.md`、`triage-labels.md`、`domain.md` 三份技能配置。）
改铁律只改这一份。

### 决策与拍板流程

不要什么都先来问用户。按这个顺序走（铁律 G1–G8）：

1. **先查铁律**：需要拍板时，先查 `docs/agents/engineering-rules.md`。
2. **能定就自己定**：铁律能回答的（粒度、命名、拆分方式、依赖边、默认值、格式），直接按铁律执行，
   在交付说明里写明依据了哪条规则编号。
3. **定不了才问**：一次把缺口讲全——缺什么、为什么缺、有哪几种选法、各自代价、推荐哪一种。
4. **技能流程里的「先确认」不是必须打断**：能用铁律或流程自身规则回答的，直接按答案做。
5. **必须先问的**：删数据、发外部请求、改别人的仓库、推别人的分支等不可回滚或对外可见的动作。

记忆写入（hindsight）已获长期授权，可主动写，不必问。

### 与 Musey 的协作方式

1. **先调研再拍板**：多条路可选时，先做深度调研；项目文档和代码、真实用户反馈、
   推特上的经验交叉核对，给出选项、代价和推荐；重大方向最后由你拍板，小事我直接定。
2. **要完整生产级**：默认一次性交付完整、能上生产的一整套，不做“先跑起来”的草稿；
   阶段划分只用于验收顺序，不用于减少功能。
3. **验收看真效果**：让 Codex CLI 自己把所有功能真跑一遍、真点一遍；
   单测、日志、截图、口头说明都不能代替真实效果。
4. **开工前问全，开工后少打断**：开工前列清需求、密钥、资源缺口，一次问完；
   开工后小事自己定，只有重大决策或不可逆、对外可见的大事才找 Musey。

## 规格在哪

| 文件 | 内容 |
|---|---|
| `docs/规格-总览.md` | 边界、组成、五段交付、硬约束、不做清单 |
| `docs/功能规格.md` | 逐条功能与验收标准 |
| `docs/规格-架构.md` | 组件、目录结构、关键时序、并发模型 |
| `docs/规格-数据表.md` | SQLite 表清单与索引 |
| `docs/规格-接口.md` | CLI 命令表、HTTP 接口表、Prometheus 指标、OpenAPI |
| `docs/规格-界面.md` | dashboard 页面清单 |
| `docs/功能选型.md` | 每条功能取自哪个参考项目 |
| `docs/adr/` | 架构决策记录 |
| `GLOSSARY.md` | 术语表 |

参考仓库在仓库外，只读，不要改：`~/Desktop/museloop-ref/{sortie,LoopForge,symphony}`。
抄用其规格或逻辑时按 Apache-2.0 §4（sortie、symphony）注明来源。

## 仓库约定

- 分支：`main` 是默认主分支，`dev` 是开发分支；日常工作在 `dev`
- 文档、注释、界面文案一律中文；代码标识符用英文
- 命令行命令名是 `musey`（产品名 museloop），默认端口 `7878`；命名规则见 ADR 0017
- 命名只能取 `museloop` 和 `musey`：不得用 `MUSE` / `muse` / `Muse` 命名任何东西

## Agent skills

### Issue tracker

问题与规格放在 GitHub Issues（`musey168/museloop`），用 `gh` CLI 操作。
见 `/Users/csb/code.noindex/museloop/docs/agents/issue-tracker.md`。

### Triage labels

默认五个 triage 标签：`needs-triage`、`needs-info`、`ready-for-agent`、`ready-for-human`、`wontfix`。
见 `/Users/csb/code.noindex/museloop/docs/agents/triage-labels.md`。

### Domain docs

单 context：根目录 `GLOSSARY.md` + `docs/adr/`。
见 `/Users/csb/code.noindex/museloop/docs/agents/domain.md`。
