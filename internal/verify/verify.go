// Package verify 是四层验证的公共层（#111 建骨架）：定义判定结果、层标识、证据结构，
// 以及按顺序串联各层的 Chain。
//
// 四层顺序：self_review（本票实现）→ review（#113）→ gate（#114）→ human（#120）。
// 各层实现不同的 Validator 注册进 Chain；Chain 只负责按序执行与「是否阻断」的收集，
// 不关心每层怎么判。自审层永不算阻断（软失败不阻断，票继续往下一层走）。
//
// 判定语义参考 Sortie internal/orchestrator/self_review.go 与
// LoopForge internal/engine/artifacts.go（只读形状，Apache-2.0 §4）。
package verify

import (
	"context"
	"time"
)

// Verdict 是一层的判定结论。
type Verdict string

const (
	// VerdictPass 通过。
	VerdictPass Verdict = "pass"
	// VerdictFail 不通过。
	VerdictFail Verdict = "fail"
	// VerdictSoftFail 软失败：记录问题但不阻断流程。
	VerdictSoftFail Verdict = "soft_fail"
)

// String 便于日志与证据落库。
func (v Verdict) String() string { return string(v) }

// Layer 是验证层的标识。
type Layer string

const (
	LayerSelfReview Layer = "self_review"
	LayerReview     Layer = "review"
	LayerGate       Layer = "gate"
	LayerHuman      Layer = "human"
)

// ArtifactRef 指向一条已落库的证据产物（artifacts 表一行）。
type ArtifactRef struct {
	Kind    string `json:"kind"`
	ID      int64  `json:"id"`
	RunID   string `json:"run_id"`
	Command string `json:"command,omitempty"`
}

// CommandResult 是一条「关键命令」的真实执行结果（stdout / stderr 分开、退出码真实）。
// 原样进证据与自审提示词，不做二次摘要。
type CommandResult struct {
	Command  string
	ExitCode int
	Stdout   string
	Stderr   string
}

// Input 是一次验证链运行的输入。Diff 与 Commands 由调度侧（verify_flow）真跑后原样传入，
// 各层按需取用；不在本包内做 git / 进程调用，保持 verify 包纯粹。
type Input struct {
	IssueID       string
	RunID         string
	ThreadID      string
	WorkspacePath string
	Title         string
	Body          string
	Diff          string
	Commands      []CommandResult
}

// Result 是一层验证的产出：结论 + 判定者 + 证据 + 是否阻断。
type Result struct {
	Layer    Layer
	Verdict  Verdict
	Judge    string // 判定者标识（线程 ID / 角色名）
	Duration time.Duration
	TurnSeq  int
	RunID    string
	Evidence []ArtifactRef
	Message  string
	// Blocking 为真表示该层的非通过结论应阻断流程（如门禁硬失败）。
	// 自审层恒为假：软失败不阻断。
	Blocking bool
}

// Validator 是一层可插拔的验证实现。
type Validator interface {
	Layer() Layer
	Verify(ctx context.Context, in Input) (Result, error)
}

// Chain 按注册顺序串联多层验证。
type Chain struct {
	layers []Validator
}

// NewChain 按顺序构造验证链。
func NewChain(layers ...Validator) *Chain {
	return &Chain{layers: layers}
}

// Run 依次执行各层，收集结果；遇到 Blocking 为非通过结论时提前停止并返回已收集结果。
// ctx 取消或某层返回错误时，返回已收集结果与错误。
func (c *Chain) Run(ctx context.Context, in Input) ([]Result, error) {
	results := make([]Result, 0, len(c.layers))
	for _, v := range c.layers {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, err := v.Verify(ctx, in)
		if err != nil {
			return results, err
		}
		results = append(results, res)
		if res.Blocking && res.Verdict != VerdictPass {
			break
		}
	}
	return results, nil
}

// Layers 返回注册的层标识，便于调试与测试断言。
func (c *Chain) Layers() []Layer {
	out := make([]Layer, 0, len(c.layers))
	for _, v := range c.layers {
		out = append(out, v.Layer())
	}
	return out
}
