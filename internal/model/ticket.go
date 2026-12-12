// Package model 定义编排核心只认的统一工单模型。
//
// 七种任务源（GitHub / GitLab / Gitea / Linear / Jira / 文件型 / 内建需求板）
// 字段各不相同，归一后都落成这里的 [Ticket]：最小字段集 + Extra 兜底平台原始数据
// （ADR 0008）。编排器（认领、派工、筛选、反应）只面对这一份结构，写一次就够。
package model

// Ticket 是一张归一后的工单。
type Ticket struct {
	// ID 是工单号。文件型任务取自文件名（不含扩展名），不在文件里重写（ADR 0013）。
	ID string

	// Title 是标题。
	Title string

	// Body 是正文。
	Body string

	// State 是当前状态。保留原始大小写，编排器比较时两边统一小写。
	State string

	// WorkType 是交付类型：code / research / ops，空按 code 处理（ADR 0020）。
	WorkType string

	// Labels 是标签，非 nil 空切片表示无标签。
	Labels []string

	// Priority 是数字优先级，越小越优先；缺失或非数字时为 nil。
	Priority *int

	// Assignee 是负责人的身份字符串，缺失为空串。
	Assignee string

	// RepoURL 是仓库地址，用于按 remote 匹配节点 checkout（F14）。
	RepoURL string

	// URL 是平台上的原始链接，缺失为空串。
	URL string

	// CreatedAt / UpdatedAt 是 ISO-8601 时间串，缺失为空串。
	CreatedAt string
	UpdatedAt string

	// Comments 是评论列表，非 nil 空切片表示已取但无评论。
	Comments []Comment

	// Extra 存平台特有字段的原始数据，原样保留、不进核心逻辑（ADR 0008）。
	Extra map[string]any
}

// Comment 是工单下的一条评论。
type Comment struct {
	ID        string
	Author    string
	Body      string
	CreatedAt string
}
