// 本文件是四层验证的串联与派工接线（#111 建骨架，#114 完成最终接线，本票独占该文件）。
// 四层顺序：self_review（#111 真实自审）→ review（#113 并行开发中，占位）→
// gate（#114 真实命令门禁）→ human（#120，占位）。
//
// 自审要「把本次 diff 与关键命令输出原样交给干活的同一 agent、同一线程」：
//   - diff 由 gitDiffRaw 在工单工作区真跑 git 取原文；
//   - 关键命令由 collectKeyCommandOutputs 真跑并原样捕获 stdout/stderr/退出码；
//   - 评审回合由 selfReviewTurn 复用 #110 的 continueTurn 在原线程续跑，绝不新开线程。
//
// 门禁层只做适配：真跑命令与 gate_pass/gate_fail/artifacts(kind=gate) 都在 #77 的 runGates（包内私有，
// 不搬家），这里用闭包实现 verify.GateRunner 注入；回灌续跑同样复用 #110 continueTurn。
// 门禁硬失败即阻断，链不再往下走，票也绝不进入待确认（人工验收在门禁之后）。
//
// 证据落 artifacts + run_events，不新增迁移。
package scheduler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"strings"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/role"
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

// placeholderLayer 是尚未接线的验证层占位（评审 #113 / 人工 #120）：软通过、不阻断，
// 只用来占住四层顺序里的位置，接口留好由后续票填充。
type placeholderLayer struct{ layer verify.Layer }

func (p placeholderLayer) Layer() verify.Layer { return p.layer }

func (p placeholderLayer) Verify(context.Context, verify.Input) (verify.Result, error) {
	return verify.Result{
		Layer: p.layer, Verdict: verify.VerdictSoftFail,
		Message: "该层尚未接线（后续票实现）", Blocking: false,
	}, nil
}

// schedulerGateRunner 把 #77 的 runGates 适配成 verify.GateRunner：真跑命令、落 gate_pass/gate_fail
// 与 artifacts(kind=gate) 都由 runGates 负责，这里只搬运结果，不重造执行与留痕。
type schedulerGateRunner struct {
	st    *store.Store
	runID string
}

func (r schedulerGateRunner) Run(ctx context.Context, wsPath, runID, issueID string, commands []string) (verify.GateResult, error) {
	outcome, err := runGates(ctx, r.st, runID, issueID, wsPath, commands)
	if err != nil {
		return verify.GateResult{}, err
	}
	return verify.GateResult{
		Passed: outcome.Passed, FailCommand: outcome.FailCommand,
		FailExit: outcome.FailExit, FailOutput: outcome.FailOutput,
	}, nil
}

// gateRetrier 把门禁失败原文回灌给干活的 agent，走 #110 continueTurn 在原线程续跑一回合。
type gateRetrier struct {
	cfg    RunOneConfig
	drv    harness.Driver
	d      store.IssueDetail
	wsPath string
	thread harness.Thread
	// afterTurn 在续跑回合成功后跑一次（工作区 after_run 钩子），保持与派工主流程一致。
	afterTurn func(context.Context) error
}

func (r *gateRetrier) RetryAfterGate(ctx context.Context, prompt string) (string, error) {
	runID, _, err := r.cfg.continueTurn(ctx, r.drv, r.d, r.wsPath, r.thread, prompt)
	if err != nil {
		return runID, err
	}
	if r.afterTurn != nil {
		if err := r.afterTurn(ctx); err != nil {
			return runID, err
		}
	}
	return runID, nil
}

// gateCommandLists 解析这张票的门禁命令清单：票级 checks/gate 覆盖项目级（#77），
// 项目级默认来自配置 gate.commands；角色 gates 追加，required:false 的进可选清单（不阻断）。
// 票级配置格式有误时报错，绝不静默当没配门禁放行。
func (cfg RunOneConfig) gateCommandLists(d store.IssueDetail) (required, optional []string, err error) {
	required, err = resolveGateCommands(d, cfg.GateCommands)
	if err != nil {
		return nil, nil, err
	}
	roleGates, err := cfg.roleGateCommands(d)
	if err != nil {
		return nil, nil, err
	}
	for _, g := range roleGates {
		if g.Required {
			required = append(required, g.Commands...)
		} else {
			optional = append(optional, g.Commands...)
		}
	}
	return required, optional, nil
}

// roleGateCommands 读角色门禁清单：先按票面 role，再按配置 gate.role；都没有角色就不取。
// 角色目录来自配置（仓库层 + 个人层，个人层覆盖同名），角色文件写错直接报错。
func (cfg RunOneConfig) roleGateCommands(d store.IssueDetail) ([]role.Gate, error) {
	name := strings.TrimSpace(cfg.GateRole)
	if v, ok := d.Extra["role"].(string); ok && strings.TrimSpace(v) != "" {
		name = strings.TrimSpace(v)
	}
	if name == "" {
		return nil, nil
	}
	r, err := role.LoadOne(cfg.Roles.RepoDir, cfg.Roles.PersonalDir, name)
	if err != nil {
		return nil, fmt.Errorf("读角色 %q 的门禁清单失败：%w", name, err)
	}
	return r.Gates, nil
}

// buildGateLayer 组装第三层命令门禁：真执行器（#77 runGates）+ 原线程回灌续跑（#110）+ 证据落库。
// 重试上限：负数表示未配置、取默认 2；0 表示明确不回灌（一次判定即止），与 verify.Gate 的语义一致。
func (cfg RunOneConfig) buildGateLayer(drv harness.Driver, d store.IssueDetail, wsPath string, thread harness.Thread,
	required, optional []string, afterTurn func(context.Context) error) *verify.Gate {
	limit := cfg.GateRetryLimit
	if limit < 0 {
		limit = defaultGateRetryLimit
	}
	return &verify.Gate{
		Runner:           schedulerGateRunner{st: cfg.Store},
		Retry:            &gateRetrier{cfg: cfg, drv: drv, d: d, wsPath: wsPath, thread: thread, afterTurn: afterTurn},
		Evidence:         storeRecorder{st: cfg.Store},
		Commands:         required,
		OptionalCommands: optional,
		RetryLimit:       limit,
		Fingerprint:      workspaceFingerprint,
	}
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
// commands 是要采证的关键命令清单（调用方用 gateCommandLists 解析一次，采证与判定同一份清单）。
func (cfg RunOneConfig) buildVerifyInput(ctx context.Context, d store.IssueDetail, wsPath, baseRef, firstRunID string, thread harness.Thread, commands []string) verify.Input {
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

// buildVerifyChain 组装四层验证链：自审（#111 真实）→ 评审（#113 占位）→ 门禁（#114 真实）→ 人工（#120 占位）。
// 门禁层放在人工层之前且 Blocking：硬失败时链就此停止，人工验收层根本不会被执行。
func (cfg RunOneConfig) buildVerifyChain(drv harness.Driver, d store.IssueDetail, wsPath string, thread harness.Thread,
	required, optional []string, afterTurn func(context.Context) error) *verify.Chain {
	selfReview := &verify.SelfReview{
		Turn:     &selfReviewTurn{cfg: cfg, drv: drv, d: d, wsPath: wsPath, thread: thread},
		Evidence: storeRecorder{st: cfg.Store},
	}
	return verify.NewChain(
		selfReview,
		placeholderLayer{layer: verify.LayerReview},
		cfg.buildGateLayer(drv, d, wsPath, thread, required, optional, afterTurn),
		placeholderLayer{layer: verify.LayerHuman},
	)
}

// runVerifyChain 跑四层验证链并返回各层结果。自审层软失败不阻断；门禁硬失败即阻断（后续层不再跑）。
// 命令清单在这里解析一次，自审采证与门禁判定用同一份清单（改配置即改判定依据）。
func (cfg RunOneConfig) runVerifyChain(ctx context.Context, drv harness.Driver, d store.IssueDetail, wsPath, baseRef, firstRunID string, thread harness.Thread) ([]verify.Result, error) {
	required, optional, err := cfg.gateCommandLists(d)
	if err != nil {
		return nil, err
	}
	in := cfg.buildVerifyInput(ctx, d, wsPath, baseRef, firstRunID, thread, append(append([]string(nil), required...), optional...))
	chain := cfg.buildVerifyChain(drv, d, wsPath, thread, required, optional, nil)
	return chain.Run(ctx, in)
}

// dispatchBaseRef 取这张票的 diff 基点：分支相对源 checkout 的合并基（merge-base）。
// 工作区在重试时复用，分支已存在，合并基就是「这张票开工前那个提交」，
// 因此自审看到的始终是这张票的全部改动，不会因重试把已做的改动漏掉。
// 首次派工分支还不存在，合并基即源 checkout 当前 HEAD。
func dispatchBaseRef(ctx context.Context, repoPath, branch string) string {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "merge-base", "HEAD", branch)
	if out, err := cmd.Output(); err == nil {
		if base := strings.TrimSpace(string(out)); base != "" {
			return base
		}
	}
	head := exec.CommandContext(ctx, "git", "-C", repoPath, "rev-parse", "HEAD")
	out, err := head.Output()
	if err != nil {
		log.Printf("取派工基点提交失败（自审按 HEAD 取 diff）：%v", err)
		return "HEAD"
	}
	return strings.TrimSpace(string(out))
}

// verifyFlowOutcome 是一次四层验证的产出：各层结论 + 门禁是否放行 + 最新回合运行 ID。
type verifyFlowOutcome struct {
	Results   []verify.Result
	GateOK    bool
	RunID     string // 最新回合的运行 ID（门禁回灌续跑后会变）
	GateError string // 门禁不放行时的原因（原文，供标失败与写回）
}

// runVerifyFlow 是派工主流程的四层验证入口：跑链 → 汇总门禁结论。
// 门禁配置有误、门禁硬失败都返回 GateOK=false，调用方据此绝不把票推进待确认。
func (cfg RunOneConfig) runVerifyFlow(ctx context.Context, drv harness.Driver, d store.IssueDetail,
	wsPath, baseRef, firstRunID string, thread harness.Thread, afterTurn func(context.Context) error) (verifyFlowOutcome, error) {
	required, optional, err := cfg.gateCommandLists(d)
	if err != nil {
		return verifyFlowOutcome{RunID: firstRunID, GateError: "门禁配置有误：" + err.Error()}, nil
	}
	in := cfg.buildVerifyInput(ctx, d, wsPath, baseRef, firstRunID, thread, append(append([]string(nil), required...), optional...))
	chain := cfg.buildVerifyChain(drv, d, wsPath, thread, required, optional, afterTurn)
	results, err := chain.Run(ctx, in)
	out := verifyFlowOutcome{Results: results, RunID: firstRunID}
	if err != nil {
		return out, err
	}
	for _, res := range results {
		if res.RunID != "" {
			out.RunID = res.RunID
		}
		if res.Layer != verify.LayerGate {
			continue
		}
		if res.Verdict == verify.VerdictPass || res.Verdict == verify.VerdictSoftFail {
			out.GateOK = true
			continue
		}
		out.GateError = res.Message
	}
	return out, nil
}

// gatePassedForIssue 判定一张票是否已有「当前这份产出、当前这份门禁清单」下的放行记录：
// 取最近一条门禁层结论事件，它必须是放行结论，指纹与当前工作区一致（改了代码就得重跑），
// 且判定用的命令清单与现在配置的清单一致（改了配置也得重跑，判定依据变了旧结论就不算数）。
// 回收阶段用它挡住「读到交接就推进待确认」的绕过路径（验收④）。
func (cfg RunOneConfig) gatePassedForIssue(ctx context.Context, issueID, wsPath string, required, optional []string) (bool, string, error) {
	events, err := cfg.Store.ListRunEvents(ctx, issueID)
	if err != nil {
		return false, "", fmt.Errorf("读运行事件失败：%w", err)
	}
	var last *store.RunEvent
	for i := range events {
		if events[i].Kind == verify.RunEventGate {
			last = &events[i]
		}
	}
	if last == nil {
		return false, "没有门禁执行记录", nil
	}
	var data struct {
		Verdict          string   `json:"verdict"`
		Fingerprint      string   `json:"fingerprint"`
		Commands         []string `json:"commands"`
		OptionalCommands []string `json:"optional_commands"`
	}
	if err := json.Unmarshal([]byte(last.Data), &data); err != nil {
		return false, "门禁结论记录无法解析", nil
	}
	if data.Verdict != string(verify.VerdictPass) && data.Verdict != string(verify.VerdictSoftFail) {
		return false, "最近一次门禁未通过（" + data.Verdict + "）", nil
	}
	if !sameCommands(data.Commands, required) || !sameCommands(data.OptionalCommands, optional) {
		return false, "门禁命令清单已改（配置或角色变了），需按新清单重跑门禁", nil
	}
	current, err := workspaceFingerprint(ctx, wsPath)
	if err != nil {
		return false, "", err
	}
	if data.Fingerprint == "" || data.Fingerprint != current {
		return false, "门禁通过后工作区又有改动，需重跑门禁", nil
	}
	return true, "", nil
}

// sameCommands 比较两份命令清单是否逐条相同（顺序也算：门禁按顺序跑，第一条失败即止）。
func sameCommands(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ensureGateBeforeWaiting 是回收阶段的门禁闸：已有对应当前产出的放行记录就认账；
// 否则当场真跑一次门禁（无 agent 线程，只判定不回灌），不过就把票标失败并写明原因。
// 返回是否放行、不放行的原因。
func (l *Loop) ensureGateBeforeWaiting(ctx context.Context, iss store.Issue, wsPath string) (bool, string, error) {
	d, err := l.cfg.Store.GetIssue(ctx, iss.ID)
	if err != nil {
		return false, "", fmt.Errorf("读工单失败：%w", err)
	}
	required, optional, err := l.cfg.gateCommandLists(d)
	if err != nil {
		reason := "门禁配置有误：" + err.Error()
		return false, reason, failIssue(ctx, l.cfg.Store, l.cfg.Writers, l.cfg.RepoWriters, d.ID, reason)
	}
	ok, why, err := l.cfg.gatePassedForIssue(ctx, iss.ID, wsPath, required, optional)
	if err != nil || ok {
		return ok, why, err
	}
	runID, err := l.cfg.Store.StartRun(ctx, store.Run{
		IssueID: d.ID, ProjectID: projectIDOf(d.ProjectID), Attempt: d.Attempt,
		Model: l.cfg.Provider.Model, Workspace: wsPath, Role: "gate",
	})
	if err != nil {
		return false, "", fmt.Errorf("建门禁运行记录失败：%w", err)
	}
	gate := l.cfg.buildGateLayer(nil, d, wsPath, harness.Thread{}, required, optional, nil)
	gate.Retry = nil // 回收阶段没有 agent 线程：只判定，不回灌续跑
	res, err := gate.Verify(ctx, verify.Input{IssueID: d.ID, RunID: runID, WorkspacePath: wsPath, Title: d.Title, Body: d.Body})
	if err != nil {
		l.cfg.finishTurn(runID, wsPath, store.RunFailed, err.Error())
		return false, "", fmt.Errorf("补跑门禁失败：%w", err)
	}
	l.cfg.finishTurn(runID, wsPath, runStatusOfVerdict(res.Verdict), res.Message)
	if res.Verdict == verify.VerdictPass || res.Verdict == verify.VerdictSoftFail {
		return true, "", nil
	}
	return false, res.Message, failIssue(ctx, l.cfg.Store, l.cfg.Writers, l.cfg.RepoWriters, d.ID, res.Message)
}

// runStatusOfVerdict 把门禁结论映射成该次运行的终态：放行 ok，未过 failed。
func runStatusOfVerdict(v verify.Verdict) string {
	if v == verify.VerdictPass || v == verify.VerdictSoftFail {
		return store.RunOK
	}
	return store.RunFailed
}

// workspaceFingerprint 算当前工作区产出的指纹：HEAD 提交 + 已跟踪改动 + intent-to-add 的新文件。
// 排除 .museloop 控制目录（判定文件、私有 HOME 会随回合变动，不属于产出）。
// 不用时间戳比较：同一秒内的改动会被时间精度漏掉（静默放行）。
func workspaceFingerprint(ctx context.Context, wsPath string) (string, error) {
	add := exec.CommandContext(ctx, "git", "-C", wsPath, "add", "-N", "--", ".", ":(exclude).museloop")
	if out, err := add.CombinedOutput(); err != nil {
		log.Printf("算工作区指纹：git add -N 失败（继续取现状）：%v %s", err, strings.TrimSpace(string(out)))
	}
	head := exec.CommandContext(ctx, "git", "-C", wsPath, "rev-parse", "HEAD")
	headOut, err := head.Output()
	if err != nil {
		return "", fmt.Errorf("取工作区 HEAD 失败：%w", err)
	}
	diff := exec.CommandContext(ctx, "git", "-C", wsPath, "diff", "--no-color", "HEAD", "--", ".", ":(exclude).museloop")
	diffOut, err := diff.Output()
	if err != nil {
		return "", fmt.Errorf("取工作区改动失败：%w", err)
	}
	sum := sha256.New()
	sum.Write(headOut)
	sum.Write(diffOut)
	return hex.EncodeToString(sum.Sum(nil)), nil
}
