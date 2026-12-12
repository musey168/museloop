package verify

import (
	"context"
	"testing"
)

// stubValidator 是可脚本化的层替身，用于验证 Chain 的顺序与阻断语义。
type stubValidator struct {
	layer  Layer
	res    Result
	called *[]Layer
}

func (s stubValidator) Layer() Layer { return s.layer }
func (s stubValidator) Verify(context.Context, Input) (Result, error) {
	if s.called != nil {
		*s.called = append(*s.called, s.layer)
	}
	r := s.res
	r.Layer = s.layer
	return r, nil
}

func TestChainRunsInOrder(t *testing.T) {
	var order []Layer
	c := NewChain(
		stubValidator{layer: LayerSelfReview, res: Result{Verdict: VerdictPass}, called: &order},
		stubValidator{layer: LayerReview, res: Result{Verdict: VerdictPass}, called: &order},
		stubValidator{layer: LayerGate, res: Result{Verdict: VerdictPass}, called: &order},
	)
	results, err := c.Run(context.Background(), Input{})
	if err != nil {
		t.Fatalf("链运行失败：%v", err)
	}
	if len(results) != 3 {
		t.Fatalf("应收集 3 层结果，得到 %d", len(results))
	}
	want := []Layer{LayerSelfReview, LayerReview, LayerGate}
	for i, l := range want {
		if order[i] != l {
			t.Fatalf("第 %d 层应按顺序为 %s，实际 %s", i, l, order[i])
		}
	}
}

func TestChainStopsOnBlockingNonPass(t *testing.T) {
	var order []Layer
	c := NewChain(
		stubValidator{layer: LayerSelfReview, res: Result{Verdict: VerdictSoftFail, Blocking: false}, called: &order},
		stubValidator{layer: LayerGate, res: Result{Verdict: VerdictFail, Blocking: true}, called: &order},
		stubValidator{layer: LayerHuman, res: Result{Verdict: VerdictPass}, called: &order},
	)
	results, err := c.Run(context.Background(), Input{})
	if err != nil {
		t.Fatalf("链运行失败：%v", err)
	}
	if len(results) != 2 {
		t.Fatalf("硬失败应阻断后续层，应只有 2 层结果，得到 %d", len(results))
	}
	if len(order) != 2 || order[1] != LayerGate {
		t.Fatalf("应在门禁层停止，实际跑到 %v", order)
	}
}

func TestChainContinuesOnSoftFail(t *testing.T) {
	var order []Layer
	c := NewChain(
		stubValidator{layer: LayerSelfReview, res: Result{Verdict: VerdictFail, Blocking: false}, called: &order},
		stubValidator{layer: LayerReview, res: Result{Verdict: VerdictPass}, called: &order},
	)
	results, err := c.Run(context.Background(), Input{})
	if err != nil {
		t.Fatalf("链运行失败：%v", err)
	}
	if len(results) != 2 {
		t.Fatalf("软失败不应阻断，应跑完 2 层，得到 %d", len(results))
	}
	if results[0].Verdict != VerdictFail {
		t.Fatalf("自审层结论应如实记为 fail，得到 %s", results[0].Verdict)
	}
}
