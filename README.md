<picture>
  <source media="(prefers-color-scheme: dark)" srcset="images/banner-dark.svg">
  <img alt="museloop：Agent 调度层" src="images/banner.svg" width="100%">
</picture>

# museloop

Agent 调度层：盯看板、捡任务，把活派给 Codex CLI 在隔离的 worktree 里执行，
自己验证、自己提 PR、自己接反馈，然后接着干下一个。

English version: [README.en.md](README.en.md)

## 架构

![museloop 架构图](images/architecture.svg)

## 特点

- **单二进制，不依赖容器**：不用 Docker，不依赖常驻数据库服务，直接用 git、codex CLI、ssh/gh。
- **真隔离**：每张工单一个 `git worktree`；四个生命周期钩子可接外部动作。
- **反馈驱动**：CI 红了、评审没改完、合并冲突了，agent 自己回来修，不是等人催。
- **留痕**：SQLite（WAL）记全链路：谁领的、跑了什么、花了多少钱。
- **人机边界清楚**：agent 不阻塞等人，需要人时进「待确认收件箱」。

## 命令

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

## 许可证

[MIT](LICENSE) © musey
