package reaction

import "testing"

// 七类齐全且顺序固定：状态分布与演练计划都按这个顺序展示。
func TestKindsCoverSeven(t *testing.T) {
	want := []Kind{
		KindLabelCommand, KindCIFailure, KindReviewComments, KindBotReview,
		KindMergeConflicts, KindAutoMerge, KindMergeCompletion,
	}
	if len(Kinds) != len(want) {
		t.Fatalf("反应类别应有 %d 类，得到 %d", len(want), len(Kinds))
	}
	for i, k := range want {
		if Kinds[i] != k {
			t.Fatalf("第 %d 类应为 %q，得到 %q", i, k, Kinds[i])
		}
	}
	if !ValidKind(KindAutoMerge) || !ValidKind(KindMergeCompletion) {
		t.Fatal("auto_merge 与 merge_completion 必须是合法类别（它们的状态也要能查）")
	}
	if ValidKind("ci") {
		t.Fatal("未知类别不该判为合法")
	}
}

// 按交付类型开关（ADR 0020）：code 七类全开；research / ops 只保留标签派单。
func TestEnabledByWorkType(t *testing.T) {
	for _, wt := range []string{"", "code"} {
		for _, k := range Kinds {
			if !Enabled(wt, k) {
				t.Errorf("交付类型 %q 的反应 %q 应默认开启", wt, k)
			}
		}
	}
	for _, wt := range []string{"research", "ops"} {
		got := EnabledKinds(wt)
		if len(got) != 1 || got[0] != KindLabelCommand {
			t.Errorf("交付类型 %q 默认只应保留标签派单，得到 %v", wt, got)
		}
	}
}
