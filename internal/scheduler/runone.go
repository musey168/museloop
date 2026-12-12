// Package scheduler 是编排层：把一张票从认领推进到交接产出，并由主循环（loop.go）自动驱动。
//
// #76 的最小 run-one 主干：认领一张文件型票 → 定位本机 checkout → 建 worktree + 私有
// CODEX_HOME → 起 codex 线程 → 发首回合 → 读 .museloop/handoff.json → 票推进到待确认
// （waiting_human）。#77 在回合后加命令门禁。#78 强校验交接字段。#84 把 run-one 升级成
// 自动主循环：每跳 同步 → 认领 → 派工 → 回收。并发桶、成本刹车、独立评审/人工验收归后续票。
// 派工时序参考 Sortie internal/orchestrator（主循环与回收，只读形状，Apache-2.0 §4）。
package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/codex"
	"github.com/musey168/museloop/internal/pricing"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/tracker"
	"github.com/musey168/museloop/internal/tracker/filetask"
	"github.com/musey168/museloop/internal/workspace"
)

// fileSource 是文件型票在 issues 表里的来源标识。
const fileSource = "file"

// githubSource 是 GitHub 票在 issues 表里的来源标识（github.Adapter.Name()）。
// 写回时只对 github 来源按仓库命中，避免文件型票的仓库地址碰巧命中、拿本地票号误改远端 issue。
const githubSource = "github"

const (
	// defaultDispatchRetryLimit 是起回合失败的总尝试上限（含首次），到顶即落 failed。
	defaultDispatchRetryLimit = 3
	// defaultDispatchRetryBackoff 是首次退避；后续按 2 倍增长并封顶 30 分钟。
	defaultDispatchRetryBackoff = 5 * time.Minute
	maxDispatchRetryBackoff     = 30 * time.Minute
	runEventDispatchRetry       = "dispatch_retry"
)

// Handoff 是交接文件的内容，具体必填字段随交付类型而定（ADR 0020）：
//   - code：pr_number / repo / branch（缺 PR 号判失败）；
//   - research：summary（结论摘要）+ artifacts（证据位置），不需要 PR；
//   - ops：action（动作类型）+ target（动作目标）+ url（回执链接）。
//
// 按类型强校验见 validateHandoff（#78 定 code，#176 补齐 research / ops）。
type Handoff struct {
	PRNumber  any      `json:"pr_number"`
	Repo      string   `json:"repo"`
	Branch    string   `json:"branch"`
	Summary   string   `json:"summary"`
	Artifacts []string `json:"artifacts"`
	Action    string   `json:"action"`
	Target    string   `json:"target"`
	URL       string   `json:"url"`
	// Error 是 agent 明确报告的失败原因（如 push / gh pr create 失败）。
	// 一旦非空，引擎按失败处理并透出该原因，绝不再把这次交接当成成功。
	Error string `json:"error"`
}

// RunOneConfig 是跑通一张文件型票所需的全部输入。
type RunOneConfig struct {
	Store         *store.Store
	Locator       *repo.Locator
	TasksDir      string // 文件型票目录（tasks/）
	WorkspaceRoot string // 工作区根目录
	Hooks         workspace.Hooks
	Provider      workspace.CodexProvider // 私有 CODEX_HOME 的模型提供方
	Holder        string                  // 认领人标识
	LeaseTTL      time.Duration
	// Limiter 是手动与自动派工共用的四层准入器；生产组合根注入同一实例，nil 表示不限制（仅单跑/测试）。
	Limiter *Limiter
	// DispatchRetryLimit 是起回合失败的总尝试上限（含首次）；<=0 用默认 3。
	DispatchRetryLimit int
	// DispatchRetryBackoff 是首次失败后的退避时长；<=0 用默认 5 分钟，后续指数增长并封顶 30 分钟。
	DispatchRetryBackoff time.Duration
	// NewDriver 按私有 CODEX_HOME 与尝试次数造一个 harness driver；
	// 生产用真 codex（见 CodexFactory），测试注入假 driver。
	NewDriver func(codexHome string, attempt int) harness.Driver
	// GateCommands 是项目级门禁命令默认值；票级 checks/gate 覆盖它（#77）。
	GateCommands []string
	// GateRetryLimit 是门禁失败后续跑重试次数上限；<=0 用默认值。
	GateRetryLimit int
	// Filter 是调度筛选规则（#85）：生效/终态状态与 query_filter。
	Filter FilterConfig
	// Pricing 是价格表；配置后回合结束按实际用量落账（真账本），否则不记录成本。
	// 可空：空表或缺失只影响成本可见性，不影响回合本身。
	Pricing *pricing.Table
	// Brake 是成本刹车判定器，接进派工准入（自动主循环与手动派工共用）。可空表示不刹车。
	Brake *CostBrake
	// Writers 按来源提供写回器（#81 单源兜底）：回合进入 waiting_human 或 failed 后把状态与一条评论写回平台。
	// 只有配置了 writer 的来源（如 github）才写回；写回失败只记事件/日志，绝不回滚本地状态。
	Writers map[string]tracker.Writer
	// RepoWriters 按仓库提供写回器（#81 多仓库）：键为 repo.NormalizeRemote("https://github.com/<owner>/<repo>")，
	// 即 github.com/owner/name。写回时先按票的仓库地址命中，未命中再退回按来源的 Writers（单源兜底）。
	RepoWriters map[string]tracker.Writer
}

// Result 是一张票跑通的产出。
type Result struct {
	IssueID   string
	Workspace store.Workspace
	ThreadID  string
	Handoff   Handoff
}

// RunOne 同步文件型票、认领一张待办、跑通到待确认，返回产出。
// 内部拆成「派工」与「读交接推进」两段：主循环（loop.go）复用这两段分别作为派工阶段与
// 回收阶段，RunOne 只是把它们串成一次性跑通。
func RunOne(ctx context.Context, cfg RunOneConfig) (Result, error) {
	if err := validateRunOne(cfg); err != nil {
		return Result{}, err
	}
	if err := syncFileTasks(ctx, cfg.Store, cfg.TasksDir); err != nil {
		return Result{}, err
	}
	issueID, err := claimNextCandidate(ctx, cfg.Store, cfg.Holder, cfg.LeaseTTL, cfg.Filter)
	if err != nil {
		return Result{}, err
	}
	out, err := dispatchClaimed(ctx, cfg, issueID)
	if err != nil {
		return Result{}, err
	}
	handoff, err := advanceHandoff(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, issueID, out.Workspace.Path)
	if err != nil {
		return Result{}, err
	}
	return Result{IssueID: issueID, Workspace: out.Workspace, ThreadID: out.ThreadID, Handoff: handoff}, nil
}

// validateRunOne 校验跑通一张票所需的输入。
func validateRunOne(cfg RunOneConfig) error {
	if cfg.Store == nil || cfg.Locator == nil {
		return fmt.Errorf("缺少 Store 或 Locator")
	}
	if cfg.NewDriver == nil {
		return fmt.Errorf("缺少 NewDriver（真 codex 可用 CodexFactory）")
	}
	if strings.TrimSpace(cfg.TasksDir) == "" {
		return fmt.Errorf("文件型票目录不能为空")
	}
	if strings.TrimSpace(cfg.WorkspaceRoot) == "" {
		return fmt.Errorf("工作区根目录不能为空")
	}
	f := cfg.Filter.normalized()
	if len(f.ActiveStates) == 0 {
		return fmt.Errorf("筛选规则 active_states 不能为空，否则永远没有候选")
	}
	if err := applyQueryFilter(&store.IssueFilter{}, f.QueryFilter); err != nil {
		return err
	}
	return nil
}

// dispatchOutcome 是一张票派工阶段（回合跑完、门禁放行）的产出。
type dispatchOutcome struct {
	Workspace store.Workspace
	ThreadID  string
}

// dispatchClaimed 对一张已认领的票建工作区、起线程、跑回合、跑门禁。
// 只负责「把活干了、验过门禁」：不把票推进到待确认——推进留给回收阶段（advanceHandoff），
// 让主循环的回收阶段去读交接落状态；门禁不过则当场把票标失败并返回错误。
//
// 每次派工建一行运行历史（runs，永久保留，#91），回合事件按 run_id 落库。
// 所有返回路径都由 defer 收敛到终态（ok / canceled / failed），绝不留 running 悬挂。
func dispatchClaimed(ctx context.Context, cfg RunOneConfig, issueID string) (out dispatchOutcome, err error) {
	d, err := cfg.Store.GetIssue(ctx, issueID)
	if err != nil {
		return dispatchOutcome{}, fmt.Errorf("读工单 %s 失败：%w", issueID, err)
	}

	runID, err := cfg.Store.StartRun(ctx, store.Run{
		IssueID: d.ID, ProjectID: projectIDOf(d.ProjectID), Attempt: d.Attempt, Model: cfg.Provider.Model,
	})
	if err != nil {
		return dispatchOutcome{}, fmt.Errorf("工单 %s：建运行记录失败：%w", issueID, err)
	}
	usdBudget := cfg.usdBudgetFor(ctx, d)
	recordTurn := func(turn harness.TurnResult, gotUsage bool) error {
		return cfg.recordTurnCost(ctx, d, runID, usdBudget, turn, gotUsage)
	}
	var workspacePath string
	// firstTurnFinalized 表示首回合运行行已被明确收敛（成功后立即置位），避免后续门禁/交接失败把它误标失败：
	// 每个回合一行 runs，首回合的成败只由首回合本身决定。
	firstTurnFinalized := false
	finishRun := func(status string) {
		reason := ""
		if status != store.RunOK && err != nil {
			reason = err.Error()
		}
		cfg.finishTurn(runID, workspacePath, status, reason)
		firstTurnFinalized = true
	}
	defer func() {
		if firstTurnFinalized {
			return
		}
		switch {
		case err == nil:
			finishRun(store.RunOK)
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			finishRun(store.RunCanceled)
		default:
			finishRun(store.RunFailed)
		}
	}()

	located, err := cfg.Locator.Locate(d.RepoURL)
	if err != nil {
		return dispatchOutcome{}, cfg.preTurnFailure(ctx, runID, d, fmt.Errorf("工单 %s：%w", issueID, err))
	}
	params := workspace.Params{
		Root:       cfg.WorkspaceRoot,
		IssueID:    workspace.WorkspaceKey(firstNonEmpty(d.Identifier, d.ID)),
		Identifier: d.Identifier,
		Title:      d.Title,
		RepoPath:   located.Checkout.Path,
		RepoURL:    d.RepoURL,
		Attempt:    d.Attempt,
		Hooks:      cfg.Hooks,
	}
	ws, err := workspace.Create(ctx, cfg.Store, params)
	if err != nil {
		return dispatchOutcome{}, cfg.preTurnFailure(ctx, runID, d, fmt.Errorf("建工作区失败：%w", err))
	}
	workspacePath = ws.Path
	codexHome, err := workspace.CreateCodexHome(ws.Path, cfg.Provider)
	if err != nil {
		return dispatchOutcome{}, cfg.preTurnFailure(ctx, runID, d, fmt.Errorf("工单 %s：%w", issueID, err))
	}
	if err := workspace.BeforeRun(ctx, params); err != nil {
		return dispatchOutcome{}, cfg.preTurnFailure(ctx, runID, d, fmt.Errorf("起回合前钩子失败：%w", err))
	}

	// 清掉上次尝试可能残留的交接文件：工作区在重试时复用，旧交接会让回收阶段误判为已完成。
	_ = os.Remove(filepath.Join(ws.Path, ".museloop", "handoff.json"))

	// 回合执行期持续续租：长回合也不会因租约过期被回收阶段当成卡死而重复认领。
	stopRenew := cfg.Store.RunLeaseRenewal(ctx, issueID, cfg.Holder, 0, cfg.LeaseTTL)
	defer stopRenew()

	drv := cfg.NewDriver(codexHome, d.Attempt)
	if err := drv.Start(ctx); err != nil {
		stopRenew()
		return dispatchOutcome{}, cfg.preTurnFailure(ctx, runID, d, fmt.Errorf("工单 %s：启动 harness 失败：%w", issueID, err))
	}
	defer drv.Close(context.Background()) //nolint:errcheck // 收尾关闭，错误不影响主流程

	thread, err := drv.OpenThread(ctx, harness.OpenThreadParams{IssueID: d.ID, WorkspacePath: ws.Path})
	if err != nil {
		stopRenew()
		return dispatchOutcome{}, cfg.preTurnFailure(ctx, runID, d, fmt.Errorf("工单 %s：开线程失败：%w", issueID, err))
	}
	// 线程即会话身份：把线程 ID 补写进运行行，运行详情与 watch 能对上（sessions.thread_id == runs.thread_id，F13）。
	if uerr := cfg.Store.SetRunThread(ctx, runID, thread.ID, cfg.Provider.Model); uerr != nil {
		return dispatchOutcome{}, fmt.Errorf("工单 %s：记录运行线程失败：%w", issueID, uerr)
	}
	sink := &runEventSink{st: cfg.Store, ctx: ctx, runID: runID, issueID: d.ID}
	prompt := buildPrompt(d, ws.Branch)
	turn, err := drv.RunTurn(ctx, thread, harness.RunTurnParams{Prompt: prompt, OnEvent: sink.onEvent})
	sink.flush()
	// 回合结束先记账（成功/失败/取消都走这一条路径），再按回合结果决定流程。
	gotUsage := turn.Usage.InputTokens > 0 || turn.Usage.OutputTokens > 0
	accErr := recordTurn(turn, gotUsage)
	if err != nil {
		if accErr != nil {
			return dispatchOutcome{}, failIssue(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, d.ID,
				fmt.Sprintf("%v（另：%v）", err, accErr))
		}
		return dispatchOutcome{}, fmt.Errorf("工单 %s：%w", issueID, err)
	}
	if accErr != nil {
		return dispatchOutcome{}, failIssue(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, d.ID, accErr.Error())
	}
	if turn.ExitReason != harness.ExitCompleted {
		return dispatchOutcome{}, fmt.Errorf("工单 %s：回合未正常完成（%s），不推进到待确认", issueID, turn.ExitReason)
	}
	// 首回合自身已正常完成：立即把它的运行行收敛为 ok。后续门禁/交接失败属于这张票的流程结果，
	// 不应把已完成的首回合改判失败（每回合一行 runs，#110）。
	finishRun(store.RunOK)
	if err := workspace.AfterRun(ctx, params); err != nil {
		return dispatchOutcome{}, err
	}

	// 先读并强校验交接（#78）：交接接不上当场标失败，不让它流到回收阶段。
	if _, err := readAndValidateHandoff(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, d.ID, d.WorkType, ws.Path); err != nil {
		return dispatchOutcome{}, err
	}

	// 命令门禁（#77）：真实退出码判定是否放行；失败走通用续跑入口 continueTurn（#110）喂回重试，超限标失败。
	commands, err := resolveGateCommands(d, cfg.GateCommands)
	if err != nil {
		return dispatchOutcome{}, failIssue(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, d.ID, "门禁配置有误："+err.Error())
	}
	limit := cfg.GateRetryLimit
	if limit <= 0 {
		limit = defaultGateRetryLimit
	}
	// currentRunID 跟随最新回合：每个回合一行 runs，门禁产物/事件归属当前回合的运行行。
	currentRunID := runID
	for attempt := 0; len(commands) > 0; attempt++ {
		outcome, gerr := runGates(ctx, cfg.Store, currentRunID, d.ID, ws.Path, commands)
		if gerr != nil {
			return dispatchOutcome{}, fmt.Errorf("工单 %s：跑门禁失败：%w", issueID, gerr)
		}
		if outcome.Passed {
			break
		}
		if attempt >= limit {
			reason := fmt.Sprintf("门禁失败，已重试 %d 次仍未通过（%s，退出码 %d）：%s",
				attempt, outcome.FailCommand, outcome.FailExit, clip(outcome.FailOutput, 2000))
			return dispatchOutcome{}, failIssue(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, d.ID, reason)
		}
		// 续跑原线程跑下一个回合（工作区不变）；该回合独立一行 runs，turn_seq 递增。
		turnRunID, _, rerr := cfg.continueTurn(ctx, drv, d, ws.Path, thread, buildGateRetryPrompt(outcome))
		if rerr != nil {
			if errors.Is(rerr, codex.ErrContextLost) {
				// 上下文丢失：本回合 run 已落 failed/resume_lost、会话已标 lost、留了 context_lost 记录；
				// 绝不新开线程，也不把票推进 done/失败——保持可处理，交由租约过期回收或人工处理。
				return dispatchOutcome{}, fmt.Errorf("工单 %s：门禁重试续跑时上下文丢失，已按失败记账、不新开线程：%w", d.ID, rerr)
			}
			return dispatchOutcome{}, failIssue(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, d.ID, "门禁失败后续跑回合出错："+rerr.Error())
		}
		currentRunID = turnRunID
		// shortcut: 续跑回合后不重读交接，依赖 agent 只在同分支上改代码、不动交接与分支；要支持换分支再补校验。
		if err := workspace.AfterRun(ctx, params); err != nil {
			return dispatchOutcome{}, err
		}
	}
	return dispatchOutcome{Workspace: ws, ThreadID: thread.ID}, nil
}

// dispatchRetryLimit 返回生效的起回合失败总尝试上限。
func (cfg RunOneConfig) dispatchRetryLimit() int {
	if cfg.DispatchRetryLimit > 0 {
		return cfg.DispatchRetryLimit
	}
	return defaultDispatchRetryLimit
}

// dispatchRetryBackoff 计算本次失败后的退避：首次取配置值，之后指数增长，最长 30 分钟。
func (cfg RunOneConfig) dispatchRetryBackoff(attempt int) time.Duration {
	base := cfg.DispatchRetryBackoff
	if base <= 0 {
		base = defaultDispatchRetryBackoff
	}
	shift := attempt - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 6 {
		shift = 6
	}
	delay := base * time.Duration(1<<shift)
	if delay > maxDispatchRetryBackoff {
		return maxDispatchRetryBackoff
	}
	return delay
}

// preTurnFailure 处理起回合前失败：未达上限就用现有租约写入短退避并留可见事件；
// 达到上限或无法安排退避则直接落 failed，绝不让坏票靠 30 分钟租约无限循环。
func (cfg RunOneConfig) preTurnFailure(ctx context.Context, runID string, d store.IssueDetail, cause error) error {
	reason := cause.Error()
	limit := cfg.dispatchRetryLimit()
	if d.Attempt >= limit {
		return failIssue(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, d.ID,
			fmt.Sprintf("起回合失败，已达重试上限 %d 次：%s", limit, reason))
	}

	delay := cfg.dispatchRetryBackoff(d.Attempt)
	if _, err := cfg.Store.RenewLease(ctx, d.ID, cfg.Holder, delay); err != nil {
		return failIssue(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, d.ID,
			fmt.Sprintf("起回合失败，且无法安排退避重试（租约：%v）：%s", err, reason))
	}
	msg := fmt.Sprintf("起回合失败（第 %d/%d 次），%s 后重试：%s", d.Attempt, limit, delay, reason)
	if err := cfg.Store.AppendRunEventForRun(ctx, runID, d.ID, runEventDispatchRetry, msg, nil); err != nil {
		log.Printf("工单 %s 记录退避重试事件失败：%v", d.ID, err)
	}
	return fmt.Errorf("工单 %s：%s", d.ID, msg)
}

// advanceHandoff 读工作区里的交接文件、强校验并把票推进到待确认（复用 #76 的读取与推进）。
// 交接不合格（缺失/坏 JSON/字段不全）则把票标失败并返回错误，不静默放过。
// 进入待确认后对配置了写回器的仓库/来源写回平台（#81），写回失败不影响本地状态。
func advanceHandoff(ctx context.Context, st *store.Store, writers, repoWriters map[string]tracker.Writer, issueID, wsPath string) (Handoff, error) {
	d, err := st.GetIssue(ctx, issueID)
	if err != nil {
		return Handoff{}, fmt.Errorf("读工单 %s 失败：%w", issueID, err)
	}
	h, err := readAndValidateHandoff(ctx, st, writers, repoWriters, d.ID, d.WorkType, wsPath)
	if err != nil {
		return Handoff{}, err
	}
	if err := st.MarkWaitingHuman(ctx, d.ID); err != nil {
		return Handoff{}, fmt.Errorf("工单 %s：推进到待确认失败：%w", issueID, err)
	}
	writeBack(ctx, st, writers, repoWriters, d.ID, "waiting_human", handoffSummary(h))
	return h, nil
}

// readAndValidateHandoff 读交接并按交付类型强校验；不合格即标失败并返回错误（错误文案前缀「反馈接不上」）。
func readAndValidateHandoff(ctx context.Context, st *store.Store, writers, repoWriters map[string]tracker.Writer, issueID, workType, wsPath string) (Handoff, error) {
	h, err := readHandoff(wsPath)
	if err == nil {
		err = validateHandoff(workType, h)
	}
	if err != nil {
		return Handoff{}, failIssue(ctx, st, writers, repoWriters, issueID, "反馈接不上："+err.Error())
	}
	return h, nil
}

// syncFileTasks 把任务目录里的文件型票同步进库（source=file），落库用三向合并不覆盖本地改动。
// 任务目录不存在视为「没有文件型票」，跳过而不是每跳报错。
func syncFileTasks(ctx context.Context, st *store.Store, dir string) error {
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	tickets, err := filetask.LoadDir(dir)
	if err != nil {
		return err
	}
	for _, tk := range tickets {
		if _, err := st.SyncIssue(ctx, store.IssueInput{Ticket: tk, Source: fileSource, WorkType: tk.WorkType}); err != nil {
			return fmt.Errorf("同步文件型票 %s 失败：%w", tk.ID, err)
		}
	}
	return nil
}

// ErrNoTodoIssue 表示当前没有可做的候选票；主循环把「无票可做」当作正常。
var ErrNoTodoIssue = errors.New("没有可做的候选票")

// claimNextCandidate 按筛选规则圈出候选（文件型票），认领按工单号稳定排序的第一张；
// 没有候选返回 ErrNoTodoIssue。筛选语义见 Candidates（#85）。
func claimNextCandidate(ctx context.Context, st *store.Store, holder string, ttl time.Duration, filter FilterConfig) (string, error) {
	issues, err := Candidates(ctx, st, filter, store.IssueFilter{Source: fileSource})
	if err != nil {
		return "", err
	}
	if len(issues) == 0 {
		return "", ErrNoTodoIssue
	}
	id := issues[0].ID
	if _, err := st.ClaimIssue(ctx, id, holder, ttl); err != nil {
		return "", fmt.Errorf("认领工单 %s 失败：%w", id, err)
	}
	return id, nil
}

// readHandoff 读工作区里的 .museloop/handoff.json；缺失或坏 JSON 直接报错，不静默忽略。
func readHandoff(wsPath string) (Handoff, error) {
	path := filepath.Join(wsPath, ".museloop", "handoff.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return Handoff{}, fmt.Errorf("读交接文件失败（agent 应写 %s）：%w", path, err)
	}
	var h Handoff
	if err := json.Unmarshal(raw, &h); err != nil {
		return Handoff{}, fmt.Errorf("交接文件 %s 不是合法 JSON：%w", path, err)
	}
	return h, nil
}

// validateHandoff 按交付类型校验交接字段，缺字段就点名缺哪个，绝不静默放过。
// 旧格式交接（workType 空）按 code 处理，向后兼容。
func validateHandoff(workType string, h Handoff) error {
	// agent 明确报告失败时，先如实透出失败原因，按失败处理（不要求填 PR 号，也不当成成功）。
	if e := strings.TrimSpace(h.Error); e != "" {
		return fmt.Errorf("agent 报告失败：%s", e)
	}
	switch workType {
	case "", "code":
		return validateCodeHandoff(h)
	case "research":
		return validateResearchHandoff(h)
	case "ops":
		return validateOpsHandoff(h)
	default:
		return fmt.Errorf("未知交付类型 %q，无法校验交接", workType)
	}
}

// validateResearchHandoff 校验调研票：必须有结论摘要与至少一条证据位置，不要求 PR。
func validateResearchHandoff(h Handoff) error {
	var missing []string
	if strings.TrimSpace(h.Summary) == "" {
		missing = append(missing, "summary（结论摘要）")
	}
	if !hasArtifacts(h.Artifacts) {
		missing = append(missing, "artifacts（证据位置）")
	}
	if len(missing) > 0 {
		return fmt.Errorf("调研票交接不全，缺：%s", strings.Join(missing, "、"))
	}
	return nil
}

// validateOpsHandoff 校验事务票：必须写清动作类型、动作目标与回执链接。
func validateOpsHandoff(h Handoff) error {
	var missing []string
	if strings.TrimSpace(h.Action) == "" {
		missing = append(missing, "action（动作类型）")
	}
	if strings.TrimSpace(h.Target) == "" {
		missing = append(missing, "target（动作目标）")
	}
	if strings.TrimSpace(h.URL) == "" {
		missing = append(missing, "url（回执链接）")
	}
	if len(missing) > 0 {
		return fmt.Errorf("事务票交接不全，缺：%s", strings.Join(missing, "、"))
	}
	return nil
}

// hasArtifacts 判定证据位置里至少有一条非空白项。
func hasArtifacts(artifacts []string) bool {
	for _, a := range artifacts {
		if strings.TrimSpace(a) != "" {
			return true
		}
	}
	return false
}

// validateCodeHandoff 强校验代码票必需字段：PR 号（正整数）、仓库、分支。
func validateCodeHandoff(h Handoff) error {
	var missing []string
	if !hasPRNumber(h.PRNumber) {
		missing = append(missing, "pr_number")
	}
	if strings.TrimSpace(h.Repo) == "" {
		missing = append(missing, "repo")
	}
	if strings.TrimSpace(h.Branch) == "" {
		missing = append(missing, "branch")
	}
	if len(missing) > 0 {
		return fmt.Errorf("交接字段不全，缺：%s", strings.Join(missing, "、"))
	}
	return nil
}

// hasPRNumber 判定交接里的 PR 号是否有效：JSON 解码后数字是 float64，正整数值才算数。
func hasPRNumber(v any) bool {
	switch n := v.(type) {
	case nil:
		return false
	case float64:
		return n > 0 && n == float64(int64(n))
	case int:
		return n > 0
	default:
		return false
	}
}

// buildPrompt 按交付类型生成首回合提示词，把工单标题、正文（与评论）交给 agent，
// 要求真干活并写出对应的交接文件。代码票必须真改、真提交、push、用 gh 开真 PR，
// 拿不到真实 PR 号就写 error——绝不再用票号冒充 PR 号。交接字段的严格校验见 validateHandoff。
func buildPrompt(d store.IssueDetail, branch string) string {
	title := strings.TrimSpace(d.Title)
	body := strings.TrimSpace(d.Body)
	if body == "" {
		body = "（工单正文为空，请按标题理解并完成这件工作）"
	}
	identifier := firstNonEmpty(d.Identifier, d.ID)
	repo := d.RepoURL
	comments := formatTicketComments(d.Extra)
	switch d.WorkType {
	case "research":
		return fmt.Sprintf(`你是一名在隔离 git worktree 里工作的调研 agent。当前分支是 %s。

工单标题：%s
工单正文：
%s
%s
请完成这张票的调研，产出结论与可核查的证据：把结论写进仓库里的 Markdown 文档（如 docs/research-%s.md），
再在仓库根目录的 .museloop/handoff.json 写入结论摘要与证据位置（相对路径或链接，可多条）：
   {"summary": "一句话结论", "artifacts": ["docs/research-%s.md"]}
调研票不需要 commit，也不需要开 PR。完成后回复一句“完成”。`, branch, title, body, comments, identifier, identifier)
	case "ops":
		return fmt.Sprintf(`你是一名在隔离 git worktree 里工作的运维 agent。当前分支是 %s。

工单标题：%s
工单正文：
%s
%s
请完成这张票要做的外部动作并留下回执，然后在仓库根目录的 .museloop/handoff.json 写入动作类型、动作目标与回执链接：
   {"action": "create_issue / comment / edit_config / release 等", "target": "动作目标", "url": "回执链接"}
完成后回复一句“完成”。`, branch, title, body, comments)
	}
	// 代码票：真干活 → 真提交 → push 分支 → gh pr create 开真 PR → 写真实 PR 号（失败写 error）。
	return fmt.Sprintf(`你是一名在隔离 git worktree 里工作的代码 agent。当前分支是 %s。

工单标题：%s
工单正文：
%s
%s
请按下面顺序把这张票真正干完，做真实、可核验的改动，不要建占位文件、不要只写说明：

1. 读懂上面的工单正文，在当前仓库里完成它要求的实际改动（代码、文档、配置都按票面来）。
2. 提交改动（工作区内）：
   git add -A
   git -c user.name=museloop-agent -c user.email=agent@museloop.local commit -m "museloop: 完成 %s"
3. 推送当前分支到远端（远端由本机 checkout 的 origin 提供）：
   git push -u origin %s
4. 用 gh 开 PR，拿到 GitHub 真实返回的 PR 号：
   gh pr create --head %s --title "%s" --body "由 museloop 自动提交，针对工单 %s"
   gh 会打印形如 https://github.com/<owner>/<repo>/pull/<号> 的链接，末尾那个 <号> 就是真实 PR 号。
5. 把真实结果写进仓库根目录的 .museloop/handoff.json：
   成功：{"pr_number": <上面的真实 PR 号（纯数字）>, "repo": "%s", "branch": "%s"}
   失败（提交后 push 或 gh pr create 失败）：写 {"error": "<一句话失败原因>"}，不要编造 PR 号。
注意：pr_number 必须是 gh 返回的真实编号，绝不是工单号；拿不到真实编号就写 error。
全部完成后回复一句“完成”。`, branch, title, body, comments, identifier, branch, branch, title, identifier, repo, branch)
}

// formatTicketComments 把票面评论（extra["_comments"]）拼成一段给 agent 看的上下文；无评论返回空串。
func formatTicketComments(extra map[string]any) string {
	raw, ok := extra["_comments"]
	if !ok {
		return ""
	}
	items, ok := raw.([]any)
	if !ok || len(items) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n票面评论：\n")
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		text, _ := m["body"].(string)
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		author := ""
		if u, ok := m["user"].(map[string]any); ok {
			author, _ = u["login"].(string)
		}
		if author != "" {
			fmt.Fprintf(&b, "- %s：%s\n", author, text)
		} else {
			fmt.Fprintf(&b, "- %s\n", text)
		}
	}
	return b.String()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// projectIDOf 解包工单的 *string 项目标识：未分配项目时为空串。
func projectIDOf(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// runEventSink 把回合事件落进 run_events（带 run_id），供运行详情与 watch 实时回看（#91）。
// 文本增量先按 4KB 攒批再落一行，避免每个 token 一次写事务；工具调用即时落一条。
// 事件落库失败只记日志：审计尽力而为，不因写事件把正在跑的回合打断。
type runEventSink struct {
	st      *store.Store
	ctx     context.Context
	runID   string
	issueID string
	buf     strings.Builder
}

func (s *runEventSink) onEvent(e harness.Event) {
	switch e.Type {
	case harness.EventTool:
		s.flush()
		s.write(store.RunEventTool, e.Text)
	case harness.EventText:
		s.buf.WriteString(e.Text)
		if s.buf.Len() >= 4096 {
			s.flush()
		}
	}
}

// flush 把攒着的文本增量写成一条 text 事件。
func (s *runEventSink) flush() {
	if s.buf.Len() == 0 {
		return
	}
	text := s.buf.String()
	s.buf.Reset()
	s.write(store.RunEventText, text)
}

func (s *runEventSink) write(kind, message string) {
	if err := s.st.AppendRunEventForRun(s.ctx, s.runID, s.issueID, kind, message, nil); err != nil {
		log.Printf("运行 %s 写事件（%s）失败：%v", s.runID, kind, err)
	}
}

// appendCostEvent 记一条成本相关运行事件（price_missing / usage_missing 等）；写事件失败只打日志，
// 绝不因审计落库失败而打断回合收尾。
func appendCostEvent(ctx context.Context, st *store.Store, runID, issueID, kind, message string) {
	if err := st.AppendRunEventForRun(ctx, runID, issueID, kind, message, nil); err != nil {
		log.Printf("运行 %s 记成本事件（%s）失败：%v", runID, kind, err)
	}
}

// failIssue 把票标失败并写原因，然后把同一原因作为运行错误返回；写失败态也失败时一并说明。
// 进入失败态后对配置了写回器的仓库/来源写回平台（#81），写回失败不影响本地失败状态。
func failIssue(ctx context.Context, st *store.Store, writers, repoWriters map[string]tracker.Writer, issueID, reason string) error {
	if ferr := st.MarkFailed(ctx, issueID, reason); ferr != nil {
		return fmt.Errorf("工单 %s：%s（追记失败态也失败：%v）", issueID, reason, ferr)
	}
	writeBack(ctx, st, writers, repoWriters, issueID, "failed", reason)
	return fmt.Errorf("工单 %s：%s", issueID, reason)
}

// writeBack 在票进入 waiting_human / failed 后，把状态与一条评论写回对应平台（#81）。
// 先按票的仓库地址（repo.NormalizeRemote）命中 RepoWriters，未命中再退回按来源的 Writers（单源兜底）；
// 有写回目标但都没命中时记一条可见事件（不静默）。
//
// 崩溃补偿（#81 P2）：命中写回器后先把「待写回」意图持久化进 writeback_outbox，再立即尝试一次；
// 之后若失败由主循环按退避重试（processDueWritebacks），进程在「改状态」与「写回」之间崩溃也不会丢。
// 写回失败只记可见事件与日志，绝不回滚本地状态。
func writeBack(ctx context.Context, st *store.Store, writers, repoWriters map[string]tracker.Writer, issueID, state, detail string) {
	// 未配置任何写回目标（纯文件型部署）时正常跳过，不刷无意义事件。
	if len(writers) == 0 && len(repoWriters) == 0 {
		return
	}
	d, err := st.GetIssue(ctx, issueID)
	if err != nil {
		log.Printf("写回：读工单 %s 失败（本地状态不变）：%v", issueID, err)
		return
	}
	_, _, ok := pickWriter(d, writers, repoWriters)
	if !ok {
		// 只对「本应写回」的平台来源（github / gitlab）记「无匹配写回器」；文件型等没有写回概念的
		// 来源静默跳过，不刷无意义事件。这样多仓库里配漏的远端票会被看见，纯本地票不会吵。
		if d.Source == githubSource || d.Source == gitlabSource {
			recordWritebackEvent(ctx, st, issueID, fmt.Sprintf(
				"无匹配写回器：来源 %q、仓库 %q 都没有对应写回器（本地状态已推进，未写回平台）", d.Source, d.RepoURL))
		}
		return
	}
	// 先持久化写回意图（崩溃补偿的锚点），再立即尝试一次；失败留给主循环按退避重试。
	now := time.Now()
	if err := st.EnqueueWriteback(ctx, store.WritebackOutbox{
		IssueID:         d.ID,
		Source:          d.Source,
		Repo:            d.RepoURL,
		IssueIdentifier: d.Identifier,
		State:           state,
		Detail:          detail,
		NextAttemptAt:   now,
	}); err != nil {
		log.Printf("写回：写回意图入队失败（工单 %s，本地状态不变）：%v", issueID, err)
		return
	}
	attemptWritebackNow(ctx, st, writers, repoWriters, d.ID, now, defaultOutboxConfig())
}

// pickWriter 选写回器：先按仓库地址命中 RepoWriters，未命中退回按来源的 Writers（单源兜底）。
// 仓库级命中只对 github / gitlab 来源生效；文件型等来源即便仓库地址碰巧命中，
// 也绝不写回远端平台——否则会拿本地票号去改远端 issue。返回写回器与目标描述。
func pickWriter(d store.IssueDetail, writers, repoWriters map[string]tracker.Writer) (tracker.Writer, string, bool) {
	return resolveWriter(d.Source, d.RepoURL, writers, repoWriters)
}

// recordWritebackEvent 记一条写回相关事件供运行历史/日志回查；写事件失败只打日志，不再上抛。
func recordWritebackEvent(ctx context.Context, st *store.Store, issueID, message string) {
	if err := st.AppendRunEvent(ctx, issueID, store.RunEventWriteback, message, nil); err != nil {
		log.Printf("记录写回事件失败（%s）：%v", issueID, err)
	}
}

// writebackComment 生成写回平台的评论正文：失败给原因，待确认给交接摘要。
func writebackComment(d store.IssueDetail, state, detail string) string {
	title := strings.TrimSpace(d.Title)
	detail = strings.TrimSpace(detail)
	if state == "failed" {
		return fmt.Sprintf("museloop：自动处理失败。\n\n原因：%s\n\n工单：%s", detail, title)
	}
	return fmt.Sprintf("museloop：已完成自动处理（提交改动并开好 PR），等待人工验收。\n\n%s\n\n工单：%s", detail, title)
}

// handoffSummary 把交接压成一行摘要写进写回评论（PR 号 / 仓库 / 分支）。
func handoffSummary(h Handoff) string {
	var parts []string
	if h.PRNumber != nil {
		if s := fmt.Sprint(h.PRNumber); s != "" && s != "<nil>" {
			parts = append(parts, "PR #"+s)
		}
	}
	if h.Repo != "" {
		parts = append(parts, "仓库 "+h.Repo)
	}
	if h.Branch != "" {
		parts = append(parts, "分支 "+h.Branch)
	}
	return strings.Join(parts, "，")
}
