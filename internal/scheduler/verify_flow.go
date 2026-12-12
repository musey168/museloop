// 本文件落地 #111「四层串联骨架」并把第一层自审接进链里。
// 四层顺序：self_review（本票实现）→ review（#113）→ gate（#114）→ human（#120）。
// 本票只接自审层；评审/门禁/人工层先用占位层占住位置（软通过、不阻断），
// 由 #113/#114/#120 各自替换实现，最终接线（把本链挂进派工主流程）归 #114。
//
// 自审要「把本次 diff 与关键命令输出原样交给干活的同一 agent、同一线程」：
//   - diff 由 gitDiffRaw 在工单工作区真跑 git 取原文；
//   - 关键命令由 collectKeyCommandOutputs 真跑并原样捕获 stdout/stderr/退出码；
//   - 评审回合由 selfReviewTurn 复用 #110 的 continueTurn 在原线程续跑，绝不新开线程。
//
// 证据落 artifacts(kind=self_review) + run_events，不新增迁移。
package scheduler

import (
	"context"
	"fmt"
	"log"
	"os/exec"
	"strings"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
)

// selfReviewTurn 把 #110 的通用续跑入口 continueTurn 适配成 verify.TurnRunner：
// 在干活的同一线程上跑一个「评审回合」，返回该回合的运行 ID 与回合序号。
type selfReviewTurn struct {
	cfg    RunOneConfig
	drv    harness.Driver
	d      store.IssueDetail
	wsPath string
	thread harness.Thread
}

func (r *selfReviewTurn) RunReviewTurn(ctx context.Context, prompt string) (string, int, error) {
	runID, _, err := r.cfg.continueTurn(ctx, r.drv, r.d, r.wsPath, r.thread, prompt)
	if err != nil {
		return runID, 0, err
	}
	run, gerr := r.cfg.Store.GetRun(ctx, runID)
	if gerr != nil {
		return runID, 0, fmt.Errorf("读自审回合运行失败：%w", gerr)
	}
	return runID, run.TurnSeq, nil
}

// storeRecorder 把自审证据与事件落到 store（artifacts + run_events），不新增迁移。
type storeRecorder struct{ st *store.Store }

func (s storeRecorder) RecordArtifact(ctx context.Context, a verify.ArtifactInput) (int64, error) {
	return s.st.RecordArtifact(ctx, store.Artifact{
		RunID: a.RunID, IssueID: a.IssueID, Kind: a.Kind, Command: a.Command,
		ExitCode: a.ExitCode, Stdout: a.Stdout, Stderr: a.Stderr,
	})
}

func (s storeRecorder) AppendRunEvent(ctx context.Context, runID, issueID, kind, message string, data map[string]any) error {
	return s.st.AppendRunEventForRun(ctx, runID, issueID, kind, message, data)
}

// placeholderLayer 是尚未接线的验证层占位（评审/门禁/人工）：软通过、不阻断，
// 只用来占住四层顺序里的位置，由 #113/#114/#120 替换。
type placeholderLayer struct{ layer verify.Layer }

func (p placeholderLayer) Layer() verify.Layer { return p.layer }

func (p placeholderLayer) Verify(context.Context, verify.Input) (verify.Result, error) {
	return verify.Result{
		Layer: p.layer, Verdict: verify.VerdictSoftFail,
		Message: "该层尚未接线（后续票实现）", Blocking: false,
	}, nil
}

// gitDiffRaw 取工作区相对 baseRef 的原始差异：含已提交与未提交的已跟踪改动，
// 以及 intent-to-add 的新文件；排除 .museloop 控制目录（判定文件/私有 HOME 不该进 diff）。
func gitDiffRaw(ctx context.Context, wsPath, baseRef string) string {
	if strings.TrimSpace(baseRef) == "" {
		baseRef = "HEAD"
	}
	// intent-to-add：让新建文件也出现在 diff 里（不影响内容暂存）；排除 .museloop 控制目录
	// （私有 CODEX_HOME 里可能有 git 拒绝纳入的文件，且判定文件也不该进 diff）。
	addCmd := exec.CommandContext(ctx, "git", "-C", wsPath, "add", "-N", "--", ".", ":(exclude).museloop")
	if out, err := addCmd.CombinedOutput(); err != nil {
		log.Printf("自审取 diff：git add -N 失败（忽略，继续取 diff）：%v %s", err, strings.TrimSpace(string(out)))
	}
	diffCmd := exec.CommandContext(ctx, "git", "-C", wsPath, "diff", "--no-color", baseRef, "--", ".", ":(exclude).museloop")
	out, err := diffCmd.CombinedOutput()
	if err != nil {
		log.Printf("自审取 diff 失败（按空 diff 处理）：%v %s", err, strings.TrimSpace(string(out)))
		return ""
	}
	return string(out)
}

// collectKeyCommandOutputs 逐条真跑「关键命令」，原样捕获 stdout / stderr / 退出码作为自审证据。
// 复用 #77 的 runGateCommand：这里只为采证，不落 gate 产物（门禁层由 #114/#77 负责）。
func collectKeyCommandOutputs(ctx context.Context, wsPath string, commands []string) []verify.CommandResult {
	out := make([]verify.CommandResult, 0, len(commands))
	for _, command := range commands {
		if err := ctx.Err(); err != nil {
			break
		}
		res := runGateCommand(ctx, wsPath, command)
		out = append(out, verify.CommandResult{Command: command, ExitCode: res.Exit, Stdout: res.Stdout, Stderr: res.Stderr})
	}
	return out
}

// buildVerifyInput 组装四层验证输入（本票：任务 + 原始 diff + 原始关键命令输出）。
func (cfg RunOneConfig) buildVerifyInput(ctx context.Context, d store.IssueDetail, wsPath, baseRef, firstRunID string, thread harness.Thread) verify.Input {
	commands, err := resolveGateCommands(d, cfg.GateCommands)
	if err != nil {
		log.Printf("工单 %s：自审解析关键命令失败（按无命令继续）：%v", d.ID, err)
		commands = nil
	}
	return verify.Input{
		IssueID:       d.ID,
		RunID:         firstRunID,
		ThreadID:      thread.ID,
		WorkspacePath: wsPath,
		Title:         d.Title,
		Body:          d.Body,
		Diff:          gitDiffRaw(ctx, wsPath, baseRef),
		Commands:      collectKeyCommandOutputs(ctx, wsPath, commands),
	}
}

// buildVerifyChain 组装四层验证链：本票接自审层，其余三层占位（后续票替换）。
func (cfg RunOneConfig) buildVerifyChain(drv harness.Driver, d store.IssueDetail, wsPath string, thread harness.Thread) *verify.Chain {
	selfReview := &verify.SelfReview{
		Turn:     &selfReviewTurn{cfg: cfg, drv: drv, d: d, wsPath: wsPath, thread: thread},
		Evidence: storeRecorder{st: cfg.Store},
	}
	return verify.NewChain(
		selfReview,
		placeholderLayer{layer: verify.LayerReview},
		placeholderLayer{layer: verify.LayerGate},
		placeholderLayer{layer: verify.LayerHuman},
	)
}

// runVerifyChain 跑四层验证链并返回各层结果。自审层软失败不阻断，链会继续到后续层。
// 最终接线（把本链挂进 dispatchClaimed）由 #114 负责；本票只提供可单独驱动的跑链入口。
func (cfg RunOneConfig) runVerifyChain(ctx context.Context, drv harness.Driver, d store.IssueDetail, wsPath, baseRef, firstRunID string, thread harness.Thread) ([]verify.Result, error) {
	in := cfg.buildVerifyInput(ctx, d, wsPath, baseRef, firstRunID, thread)
	chain := cfg.buildVerifyChain(drv, d, wsPath, thread)
	return chain.Run(ctx, in)
}
