# museloop

Agent 调度层：盯看板、捡任务，把活派给 Codex CLI 在隔离的 worktree 里执行，
自己验证、自己提 PR、自己接反馈，然后接着干下一个。

English version: [README.en.md](README.en.md)

## 终极目标

**成千上万个 Agent 同时跑一个或多个项目，各干各的。**

这是终局：引擎管队列，执行机池按需横向扩，Agent 分布到多个执行节点上并行干活。
规模来自节点数量，不来自单点的资源厚度。

每个 Agent 拿着自己那张票，在自己那个 worktree 里干活：独立线程、独立上下文、
独立成本账本。引擎是那个「驾驶员」——它认领、隔离、派工、验证、回灌，
人只在最后拍板放行。

额度按项目切分（ADR 0019），所以规模不是把一个节点撑爆：每个项目有自己的仓库、
门禁、角色、预算与并发配额，互不拖累。详见 [ADR 0022](docs/adr/0022-终局规模与多机执行池.md)。

## 架构

![museloop 架构图](docs/architecture.svg)

调度内核在中间：任务源被同步进来，内核给每张票建一个隔离的 worktree 和一条 Codex 会话，
执行层去干活；四层验证和回灌重试把反馈自动送回原线程；所有动作留痕到观察面。

## 现在什么状态

规格已定稿，代码在按五段交付推进。**阶段一闭环主干与阶段二验证反馈的主体已合入 `dev`。**

| 阶段 | 内容 | 状态 |
|---|---|---|
| 规格 | 五段交付的边界与验收 | 完成，见 [docs/规格-总览.md](docs/规格-总览.md) |
| 一、闭环主干 | 存储、工单模型、GitHub/GitLab 适配器、认领租约、派工、worktree 隔离、app-server 驱动 | 主体完成（GitLab 真实写回待凭据） |
| 二、验证与反馈 | 四层验证、7 类反应、人工门、待确认收件箱 | 主体完成（反应探测器与重试升级在建） |
| 三、界面与账本 | dashboard、JSON API、Prometheus、成本账本 | 接口契约已定并统一，界面在建 |
| 四、编排进阶 | 软派发、定时任务、角色、条件路由、对话直启、LOOP 模板 | 待开工 |
| 五、补齐与生产化 | 其余五种任务源、崩溃恢复、安装发布 | 待开工 |

验收入口：`scripts/acceptance.sh`（一条命令跑完静态检查、单元与契约、故意失败反例、
真实闭环 e2e、GitLab 策略）。逐票对照见 [docs/验收对照表.md](docs/验收对照表.md)。

## 特点

- **单二进制，不依赖容器**：不用 Docker，不依赖常驻数据库服务，直接用 git、codex CLI、ssh/gh。
- **真隔离**：每张工单一个 `git worktree`；四个生命周期钩子可接外部动作。
- **反馈驱动**：CI 红了、评审没改完、合并冲突了，agent 自己回来修，不是等人催。
- **留痕**：SQLite（WAL）记全链路：谁领的、跑了什么、花了多少钱。
- **人机边界清楚**：agent 不阻塞等人，需要人时进「待确认收件箱」。

## 命令

命令名是 `musey`（产品名是 museloop，命令取短）。

| 命令 | 作用 | 阶段 |
|---|---|---|
| `musey init` | 生成两层配置骨架 | 一 |
| `musey serve` | 启动引擎 | 一 |
| `musey doctor` | 体检 | 一 |
| `musey status` | 引擎状态 | 一 |
| `musey project list\|show\|add\|archive` | 项目 | 一 |
| `musey issue list\|show\|add\|claim\|release` | 工单 | 一 |
| `musey dispatch <工单号>` | 手动派一张票 | 一 |
| `musey run list\|show\|watch` | 运行 | 一 |
| `musey role list\|show` | 角色 | 二 |
| `musey inbox list\|approve\|reject\|rerun` | 待确认收件箱 | 二 |
| `musey workspace list\|clean` | 工作区 | 一 |
| `musey version` | 版本 | 一 |
| `musey say "<一句话>"` | 对话直启 | 四 |
| `musey flow list\|show\|run` | 流程模板 | 四 |
| `musey schedule list\|add\|rm` | 定时任务 | 四 |
| `musey cost report` | 成本报表 | 三 |
| `musey pricing update\|show` | 价格表 | 三 |
| `musey upgrade` | 查新版 | 五 |

「阶段」列标出该命令所属的交付段；已实现范围以 `dev` 分支为准。
完整命令表见 [docs/规格-接口.md](docs/规格-接口.md)。

## 文档

| 文件 | 内容 |
|---|---|
| [docs/规格-总览.md](docs/规格-总览.md) | 边界、组成、五段交付、硬约束、不做清单 |
| [docs/功能规格.md](docs/功能规格.md) | 逐条功能与验收标准 |
| [docs/规格-架构.md](docs/规格-架构.md) | 组件、目录结构、关键时序、并发模型 |
| [docs/规格-数据表.md](docs/规格-数据表.md) | SQLite 表清单与索引 |
| [docs/规格-接口.md](docs/规格-接口.md) | CLI 命令表、HTTP 接口表、Prometheus 指标、OpenAPI |
| [docs/规格-界面.md](docs/规格-界面.md) | dashboard 页面清单 |
| [docs/功能选型.md](docs/功能选型.md) | 每条功能取自 Sortie 还是 LoopForge |
| [docs/adr/](docs/adr/) | 架构决策记录 |
| [docs/research/](docs/research/) | 调研底稿：开源项目对比、并行规模的证据 |
| [GLOSSARY.md](GLOSSARY.md) | 术语表 |

## 借鉴来源

功能设计参考了三个开源项目，代码与规格按各自许可证处理：

- [Sortie](https://github.com/sortie-ai/sortie)（Apache-2.0）—— 反馈回灌、Codex 协议接入、成本刹车
- [LoopForge](https://github.com/Tencent/LoopForge)（MIT）—— 流程编排、角色、人工门、审批收件箱
- [OpenAI Symphony](https://github.com/openai/symphony)（Apache-2.0）—— 编排循环的规格、
  仓库内策略文件（它的 `WORKFLOW.md` ↔ 我们的仓库层 `museloop.yaml`）、可观测性要求；
  它是 Elixir 参考实现，功能层面我们没有直接采用，只作规格参照

参考仓库在本机 `~/Desktop/museloop-ref/`，只读。抄用其规格或逻辑时按许可证要求注明来源。

## 许可证

MIT，见 [LICENSE](LICENSE)。作者：musey。
