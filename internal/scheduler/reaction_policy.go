// 反应类别与「按交付类型开关」的判定已上移到 internal/reaction（#123），
// 本文件只留薄壳别名，让派工/演练的既有调用与测试不动。规则本体见 reaction.Enabled（ADR 0020）。
package scheduler

import "github.com/musey168/museloop/internal/reaction"

// ReactionKind 是反应类别标识，与 reaction.Kind 同一类型（别名，不是新类型）。
type ReactionKind = reaction.Kind

const (
	ReactionLabelCommand    = reaction.KindLabelCommand
	ReactionCIFailure       = reaction.KindCIFailure
	ReactionReviewComments  = reaction.KindReviewComments
	ReactionBotReview       = reaction.KindBotReview
	ReactionMergeConflicts  = reaction.KindMergeConflicts
	ReactionAutoMerge       = reaction.KindAutoMerge
	ReactionMergeCompletion = reaction.KindMergeCompletion
)

// allReactionKinds 是全部反应类别，顺序固定，供演练计划稳定展示。
var allReactionKinds = reaction.Kinds

// reactionEnabled 判定某交付类型默认是否开启某类反应（ADR 0020）。
func reactionEnabled(workType string, kind ReactionKind) bool {
	return reaction.Enabled(workType, kind)
}

// enabledReactions 返回某交付类型默认开启的反应类别列表（供演练计划展示）。
func enabledReactions(workType string) []string {
	kinds := reaction.EnabledKinds(workType)
	out := make([]string, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, string(k))
	}
	return out
}
