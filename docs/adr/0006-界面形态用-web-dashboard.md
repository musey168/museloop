# 0006. 界面形态：Web dashboard + JSON API，不做 TUI

## 背景

功能清单要求：内置 dashboard、JSON API、变更流、健康探针、Prometheus 指标、
每模型计价与节点状态、工具轨迹、worker 日志、节点产物快照、工作区预览、
待确认收件箱、成本与效能报表、OpenAPI。

候选：纯 CLI / TUI / Web dashboard。

## 决定

**Web dashboard（`127.0.0.1` 单端口）+ JSON API 打底，CLI 只是 API 的客户端，不做 TUI。**

- 后端 Go 直接提供 JSON API 与静态资源，dashboard 是它的一个视图。
- CLI 不直接读库、不直接调内部函数，**一律走 HTTP API**——这样 CLI 和 dashboard 不会出现两套行为。
- 只绑 `127.0.0.1`，不对外暴露；启动参数可改端口。
- 前端不引构建链：沿用 LoopForge `web/` 的做法——原生 HTML/JS + Go `embed`，
  无 node、无打包步骤。需要图表时再单独评估。

## 后果

- 交互操作仍能在终端完成（`museloop` 命令），符合「终端优先」；dashboard 只负责「看」。
- 不做 TUI：TUI 与 dashboard 功能重叠，且 Rust TUI 已被明确排除。
- 变更流用 SSE 还是轮询，实现时再定；Prometheus `/metrics` 与 OpenAPI 走同一端口。

## 参考

- `docs/功能选型.md` —— 可观测性一节
- LoopForge `web/`（原生 JS + `embed.go`）
