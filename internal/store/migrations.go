package store

import _ "embed" // 启用 //go:embed 加载 .sql 迁移

// migration 是一条按 version 升序、启动幂等执行的 schema 迁移。
// SQL 可含多条分号分隔语句。
type migration struct {
	version     int
	description string
	sql         string
}

//go:embed sql/001_initial.sql
var migration001SQL string

//go:embed sql/002_workspaces.sql
var migration002SQL string

//go:embed sql/003_issues.sql
var migration003SQL string

//go:embed sql/004_leases.sql
var migration004SQL string

//go:embed sql/005_issue_sync.sql
var migration005SQL string

//go:embed sql/006_run_events.sql
var migration006SQL string

//go:embed sql/007_projects.sql
var migration007SQL string

//go:embed sql/008_sessions.sql
var migration008SQL string

//go:embed sql/009_runs.sql
var migration009SQL string

//go:embed sql/010_costs.sql
var migration010SQL string

//go:embed sql/011_artifacts.sql
var migration011SQL string

//go:embed sql/012_writeback_outbox.sql
var migration012SQL string

//go:embed sql/013_runs_turn_seq.sql
var migration013SQL string

//go:embed sql/014_reactions.sql
var migration014SQL string

//go:embed sql/015_inbox.sql
var migration015SQL string

// migrations 必须按 version 严格升序。
var migrations = []migration{
	{version: 1, description: "初始建表：settings 键值表", sql: migration001SQL},
	{version: 2, description: "工作区登记表 workspaces", sql: migration002SQL},
	{version: 3, description: "统一工单表 + 全文检索虚表", sql: migration003SQL},
	{version: 4, description: "认领租约表 leases", sql: migration004SQL},
	{version: 5, description: "工单同步基线（保护本地已改字段）", sql: migration005SQL},
	{version: 6, description: "运行事件表 run_events（租约回收最小落库）", sql: migration006SQL},
	{version: 7, description: "项目实体：projects + project_repos（#175）", sql: migration007SQL},
	{version: 8, description: "codex 线程↔工单映射：sessions（#73）", sql: migration008SQL},
	{version: 9, description: "运行历史表 runs + run_events.run_id（#91）", sql: migration009SQL},
	{version: 10, description: "成本账本表 costs（#89）", sql: migration010SQL},
	{version: 11, description: "产物快照索引 artifacts（#77）", sql: migration011SQL},
	{version: 12, description: "写回 outbox（#81 P2 崩溃补偿）", sql: migration012SQL},
	{version: 13, description: "运行历史回合序号 runs.turn_seq（#110）", sql: migration013SQL},
	{version: 14, description: "反应状态机 reactions（#123）", sql: migration014SQL},
	{version: 15, description: "待确认收件箱 inbox（#119）", sql: migration015SQL},
}
