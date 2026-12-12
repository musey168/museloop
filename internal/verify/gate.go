// 本文件落地 #114「第三层命令门禁」的适配层：只做判定与回灌编排，不自己起进程。
// 真跑命令、落 gate_pass/gate_fail 与 artifacts(kind=gate) 的实现在 #77
// internal/scheduler/gate.go 的 runGates（包内私有，不搬家）；调度侧用闭包实现 GateRunner 注入本层。
//
// 判定只看退出码：任一必需命令退出码非 0 即硬失败（Blocking），票不得进入待确认。
// 硬失败时把「哪条命令、退出码、输出原文」整体喂回干活的 agent，在原线程续跑一回合后重跑门禁；
// 到重试上限仍失败就如实判 fail 并阻断，绝不无限重试。
// 角色里 required:false 的命令照样真跑留痕，但失败只算软失败（不阻断）。
//
// 判定与回灌形状参考 Sortie internal/orchestrator/self_review.go:499 的 runSelfReviewLoop
// （「跑验证命令→拿结果→回灌修复回合」循环）与 internal/domain/review.go:51 的 VerificationResult；
// 必需/可选门禁语义参考 LoopForge internal/domain/workflow.go:10 的 VerificationGate.Required
// 与 internal/engine/node_execute.go:1413 的门禁逐条执行（只读形状，Sortie Apache-2.0 §4 / LoopForge MIT）。
package verify

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

const (
	// RunEventGate 是门禁层结论落 run_events 的事件类型（判定依据、结论、耗时可回查）。
	RunEventGate = "gate"
	// RunEventGateRetry 是「门禁硬失败→回灌原文→原线程续跑」落 run_events 的事件类型。
	RunEventGateRetry = "gate_retry"
	// ArtifactGateFeedback 是回灌给 agent 的门禁原文落 artifacts 的 kind，供核对喂回了什么。
	ArtifactGateFeedback = "gate_feedback"
)

// GateResult 是一轮门禁命令跑完的结果，由调度侧的真执行器给出（退出码真实）。
type GateResult struct {
	Passed      bool
	FailCommand string
	FailExit    int
	FailOutput  string // 失败命令的原始输出（stdout+stderr 原文，不做摘要）
}

// GateRunner 真跑一组门禁命令并留痕（产物快照 + 运行事件），实现由调度侧注入。
type GateRunner interface {
	Run(ctx context.Context, wsPath, runID, issueID string, commands []string) (GateResult, error)
}

// GateRetrier 把门禁失败原文回灌给干活的 agent，在原线程续跑一回合，返回该回合的运行 ID。
// 调度侧用 #110 的 continueTurn 实现（复用原线程，绝不新开线程）。
type GateRetrier interface {
	RetryAfterGate(ctx context.Context, prompt string) (runID string, err error)
}

// Gate 是第三层命令门禁。Commands 为必需命令（退出码非 0 即硬失败）；
// OptionalCommands 来自角色里 required:false 的门禁，真跑留痕但不阻断。
type Gate struct {
	Runner           GateRunner
	Retry            GateRetrier
	Evidence         Recorder
	Commands         []string
	OptionalCommands []string
	RetryLimit       int // 硬失败后的回灌续跑次数上限；<=0 表示不回灌，一次判定即止
	Judge            string
	// Fingerprint 标识「被判定的这份产出」（调度侧按工作区内容算）。写进结论事件，
	// 让后续阶段能判断这条结论是否还对应当前产出；产出变了就必须重跑门禁。
	Fingerprint func(ctx context.Context, wsPath string) (string, error)
}

var _ Validator = (*Gate)(nil)

// Layer 实现 Validator。
func (*Gate) Layer() Layer { return LayerGate }

// Verify 按「必需命令 → 可选命令」真跑门禁：
//   - 必需命令失败：回灌原文续跑重试（最多 RetryLimit 次），仍失败则 fail + Blocking；
//   - 必需命令全过、可选命令失败：soft_fail，不阻断；
//   - 全过：pass。
//
// 执行器本身出错（落库失败、ctx 取消）如实上抛，绝不吞成通过。
func (g *Gate) Verify(ctx context.Context, in Input) (Result, error) {
	start := time.Now()
	if len(g.Commands) == 0 && len(g.OptionalCommands) == 0 {
		res := Result{
			Layer: LayerGate, Verdict: VerdictPass, Judge: g.judge(), RunID: in.RunID,
			Duration: time.Since(start), Message: "未配置门禁命令（项目 gate.commands、角色 gates 与票级 checks 都为空）",
		}
		g.appendResult(ctx, in, res)
		return res, nil
	}

	runID := in.RunID
	retries := 0
	var last gateFailure
	for {
		outcome, err := g.runRound(ctx, in, runID)
		if err != nil {
			return Result{}, err
		}
		if outcome.hard == nil {
			res := g.result(in, runID, start, retries, outcome.soft)
			g.appendResult(ctx, in, res)
			return res, nil
		}
		last = *outcome.hard
		if g.Retry == nil || retries >= g.RetryLimit {
			break
		}
		prompt := BuildGateRetryPrompt(last.command, last.exit, last.output)
		nextRunID, rerr := g.Retry.RetryAfterGate(ctx, prompt)
		g.recordFeedback(ctx, in, runID, prompt, nextRunID, retries+1)
		if rerr != nil {
			return Result{}, fmt.Errorf("门禁失败后回灌续跑出错：%w", rerr)
		}
		runID = nextRunID
		retries++
	}

	res := Result{
		Layer: LayerGate, Verdict: VerdictFail, Judge: g.judge(), RunID: runID,
		Duration: time.Since(start), Blocking: true,
		Message: fmt.Sprintf("门禁失败，已重试 %d 次仍未通过（%s，退出码 %d）：%s",
			retries, last.command, last.exit, last.output),
	}
	g.appendResult(ctx, in, res)
	return res, nil
}

// gateFailure 是一条失败命令的原文（命令、退出码、输出）。
type gateFailure struct {
	command string
	exit    int
	output  string
}

// roundOutcome 是一轮（必需 + 可选）跑完的结果：hard 非空表示必需命令硬失败。
type roundOutcome struct {
	hard *gateFailure
	soft *gateFailure
}

// runRound 先跑必需命令，全过再跑可选命令；两组都真跑真留痕。
func (g *Gate) runRound(ctx context.Context, in Input, runID string) (roundOutcome, error) {
	var out roundOutcome
	if len(g.Commands) > 0 {
		res, err := g.Runner.Run(ctx, in.WorkspacePath, runID, in.IssueID, g.Commands)
		if err != nil {
			return out, err
		}
		if !res.Passed {
			out.hard = &gateFailure{command: res.FailCommand, exit: res.FailExit, output: res.FailOutput}
			return out, nil
		}
	}
	if len(g.OptionalCommands) > 0 {
		res, err := g.Runner.Run(ctx, in.WorkspacePath, runID, in.IssueID, g.OptionalCommands)
		if err != nil {
			return out, err
		}
		if !res.Passed {
			out.soft = &gateFailure{command: res.FailCommand, exit: res.FailExit, output: res.FailOutput}
		}
	}
	return out, nil
}

// result 组装通过/软失败的结论：必需命令全过是前提，可选命令失败只降为软失败。
func (g *Gate) result(in Input, runID string, start time.Time, retries int, soft *gateFailure) Result {
	res := Result{
		Layer: LayerGate, Verdict: VerdictPass, Judge: g.judge(), RunID: runID,
		Duration: time.Since(start),
		Message:  fmt.Sprintf("门禁通过：%d 条必需命令退出码均为 0（回灌重试 %d 次）", len(g.Commands), retries),
	}
	if soft != nil {
		res.Verdict = VerdictSoftFail
		res.Message = fmt.Sprintf("必需门禁通过，可选门禁未通过（%s，退出码 %d，不阻断）：%s",
			soft.command, soft.exit, soft.output)
	}
	if len(g.Commands) == 0 {
		res.Message = fmt.Sprintf("未配置必需门禁命令；可选门禁 %d 条已跑（回灌重试 %d 次）", len(g.OptionalCommands), retries)
		if soft != nil {
			res.Message = fmt.Sprintf("可选门禁未通过（%s，退出码 %d，不阻断）：%s", soft.command, soft.exit, soft.output)
		}
	}
	return res
}

// judge 返回判定者标识：门禁由机器判，默认标 machine。
func (g *Gate) judge() string {
	if strings.TrimSpace(g.Judge) != "" {
		return g.Judge
	}
	return "machine"
}

// recordFeedback 把回灌原文与续跑动作落证据与事件；写失败只记日志，不打断验证。
func (g *Gate) recordFeedback(ctx context.Context, in Input, runID, prompt, nextRunID string, attempt int) {
	if g.Evidence == nil {
		return
	}
	id, err := g.Evidence.RecordArtifact(ctx, ArtifactInput{
		RunID: runID, IssueID: in.IssueID, Kind: ArtifactGateFeedback, Command: ArtifactGateFeedback,
		ExitCode: 1, Stdout: prompt,
	})
	if err != nil {
		log.Printf("工单 %s：落门禁回灌证据失败：%v", in.IssueID, err)
	}
	data := map[string]any{
		"attempt": attempt, "run_id": runID, "next_run_id": nextRunID, "prompt": prompt,
	}
	if id != 0 {
		data["artifact_id"] = id
	}
	msg := fmt.Sprintf("门禁未通过，第 %d 次回灌原文并在原线程续跑（新回合运行 %s）", attempt, nextRunID)
	if err := g.Evidence.AppendRunEvent(ctx, runID, in.IssueID, RunEventGateRetry, msg, data); err != nil {
		log.Printf("工单 %s：落门禁回灌事件失败：%v", in.IssueID, err)
	}
}

// appendResult 把门禁结论（判定者、结论、耗时、重试次数）写进运行历史。
func (g *Gate) appendResult(ctx context.Context, in Input, res Result) {
	if g.Evidence == nil {
		return
	}
	data := map[string]any{
		"judge": res.Judge, "verdict": res.Verdict.String(), "duration_ms": res.Duration.Milliseconds(),
		"run_id": res.RunID, "message": res.Message, "commands": g.Commands, "optional_commands": g.OptionalCommands,
	}
	if g.Fingerprint != nil {
		if fp, err := g.Fingerprint(ctx, in.WorkspacePath); err != nil {
			log.Printf("工单 %s：算门禁产出指纹失败（该结论不被后续阶段认账）：%v", in.IssueID, err)
		} else {
			data["fingerprint"] = fp
		}
	}
	msg := fmt.Sprintf("命令门禁：%s（判定者 %s，耗时 %dms）", res.Verdict, res.Judge, res.Duration.Milliseconds())
	if err := g.Evidence.AppendRunEvent(ctx, res.RunID, in.IssueID, RunEventGate, msg, data); err != nil {
		log.Printf("工单 %s：落门禁结论事件失败：%v", in.IssueID, err)
	}
}

// BuildGateRetryPrompt 把失败命令、退出码与输出原文拼成续跑提示词，让 agent 知道是哪条命令、哪一行挂了。
func BuildGateRetryPrompt(command string, exit int, output string) string {
	return fmt.Sprintf(`门禁命令未通过，请修复后重新提交。不要跳过或改动门禁命令本身。
失败命令：%s
退出码：%d
失败输出（原文）：
%s
修好后用 git 提交改动，然后回复一句“已修复”。`, command, exit, output)
}
