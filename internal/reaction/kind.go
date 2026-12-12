// Package reaction 是七类反馈反应的运行时：各类一个探测器 + 一份状态记录，
// 各自独立轮询、独立退避，命中才触发续跑，同票同类有冷却，可按票关停。
//
// 状态机形状参考 Sortie internal/orchestrator/（Apache-2.0 §4）：
// reaction_status.go（等待原因与重排）、ci_reconcile.go（指数退避与观察窗口）、
// reconcile.go（每类各自 pass、指纹去重）、reaction_escalation.go（用尽后升级）。
// 状态落 museloop 自己的 reactions 表（docs/规格-数据表.md），不复用参考实现的内存表。
package reaction

// Kind 是一类反馈反应的标识，取值与规格-架构「反馈回灌时序」一致。
type Kind string

const (
	KindLabelCommand    Kind = "label_commands"
	KindCIFailure       Kind = "ci_failure"
	KindReviewComments  Kind = "review_comments"
	KindBotReview       Kind = "bot_review"
	KindMergeConflicts  Kind = "merge_conflicts"
	KindAutoMerge       Kind = "auto_merge"
	KindMergeCompletion Kind = "merge_completion"
)

// Kinds 是全部反应类别，顺序固定，供轮询、状态分布与演练计划稳定展示。
var Kinds = []Kind{
	KindLabelCommand, KindCIFailure, KindReviewComments, KindBotReview,
	KindMergeConflicts, KindAutoMerge, KindMergeCompletion,
}

// ValidKind 判定是否为已知类别；未知类别在注册探测器时就拒绝，不留到轮询才发现。
func ValidKind(k Kind) bool {
	for _, known := range Kinds {
		if k == known {
			return true
		}
	}
	return false
}

// Enabled 判定某交付类型默认是否开启某类反应（ADR 0020）：
// code 七类全开；research / ops 只保留标签派单，其余外部事实反应默认关，
// 避免调研/事务票被 CI 失败、评审评论、合并冲突反复拉起。
func Enabled(workType string, kind Kind) bool {
	switch workType {
	case "", "code":
		return true
	default:
		return kind == KindLabelCommand
	}
}

// EnabledKinds 返回某交付类型默认开启的反应类别列表。
func EnabledKinds(workType string) []Kind {
	out := make([]Kind, 0, len(Kinds))
	for _, k := range Kinds {
		if Enabled(workType, k) {
			out = append(out, k)
		}
	}
	return out
}
