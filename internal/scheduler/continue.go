package scheduler

// 本文件落地 #110「续跑回合基础」：抽出一个通用续跑入口 continueTurn——
// 在原有线程上 resume → 建一个新回合运行行（turn_seq 递增）→ RunTurn → 记账 → 按 ExitReason 收敛。
// 门禁重试、自审、评审、反馈回灌等所有续跑都走它，避免每个调用点各写一份 resume/记账。
// 上下文丢失复用 codex.ErrContextLost（resume 后回合为空）：该回合 run 落 failed/exit_reason=resume_lost，
// 绝不新开线程；票状态不推进 done，留可查记录（run_events 的 context_lost 由 driver 的 MarkSessionLost 写）。
// 续跑与回合记账的形状参考 Sortie internal/orchestrator/（只读形状，Apache-2.0 §4）。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/codex"
	"github.com/musey168/museloop/internal/store"
)

// runExitReasonResumeLost 是「续跑判上下文丢失」时该回合 run 的 exit_reason（docs/规格-数据表.md · runs）。
const runExitReasonResumeLost = "resume_lost"

// usdBudgetFor 判定这张票是否受任何 USD 预算约束：受约束时缺价要显式失败，否则缺价只记事件放行。
// 只认美元口径；纯 token 预算不依赖价格表（缺价时 token 仍落账，token 刹车照常有效）。
func (cfg RunOneConfig) usdBudgetFor(ctx context.Context, d store.IssueDetail) bool {
	if cfg.Brake == nil {
		return false
	}
	has, err := cfg.Brake.HasUSDBudget(ctx, d)
	if err != nil {
		// 判定不出预算时按「已配置」处理：宁可阻断，也不让缺价把花费漏成 0。
		log.Printf("工单 %s 判定 USD 预算失败（按已配置处理，缺价即阻断）：%v", d.ID, err)
		return true
	}
	return has
}

// recordTurnCost 把一个回合的 token 用量落账（取消/失败也记），缺价策略见 usdBudgetFor：
//   - 有 USD 预算→返回错误让回合显式失败，原因可见（价格表缺 <model>，无法核算成本）；
//   - 无 USD 预算→记 price_missing 事件后放行（token 已落账，token 刹车仍有效）。
//
// 拿不到 usage 时按 0 记一笔并留 usage_missing 事件，保证不漏账。
func (cfg RunOneConfig) recordTurnCost(ctx context.Context, d store.IssueDetail, runID string, usdBudget bool, turn harness.TurnResult, gotUsage bool) error {
	if cfg.Pricing == nil && cfg.Brake == nil {
		return nil // 既没价格表也没刹车：不做成本记账（保持既有部署行为）
	}
	actx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	u := turn.Usage
	if !gotUsage {
		u = harness.Usage{}
	}
	_, recErr := RecordTurnCost(actx, cfg.Store, cfg.Pricing, d.ID, runID, cfg.Provider.Model, u)
	if !gotUsage {
		appendCostEvent(actx, cfg.Store, runID, d.ID, store.RunEventUsageMissing,
			fmt.Sprintf("回合未返回 token 用量，按 0 记账（模型 %s）", cfg.Provider.Model))
	}
	if recErr == nil {
		return nil
	}
	var pme *PriceMissingError
	if errors.As(recErr, &pme) {
		appendCostEvent(actx, cfg.Store, runID, d.ID, store.RunEventPriceMissing, pme.Error())
		if usdBudget {
			return pme
		}
		log.Printf("工单 %s 回合缺价（无 USD 预算，token 已落账，继续）：%v", d.ID, pme)
		return nil
	}
	log.Printf("工单 %s 回合成本落账失败（成本刹车将看不到本次花费）：%v", d.ID, recErr)
	return nil
}

// finishTurn 把一个回合的运行行收敛到终态；失败时把 reason 写进 exit_reason，绝不留 running 悬挂。
func (cfg RunOneConfig) finishTurn(runID, wsPath, status, reason string) {
	fctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := cfg.Store.FinishRun(fctx, runID, store.RunFinish{
		Status: status, ExitReason: reason, Model: cfg.Provider.Model, Workspace: wsPath,
	}); err != nil {
		log.Printf("运行 %s 收尾落库失败：%v", runID, err)
	}
}

// continueTurn 在原有线程上续跑一个回合：
//  1. 建一行新 runs（turn_seq 由 store 按工单自增，每个回合一行）；
//  2. resume 原线程并校验确实接回了历史回合（取不回 → codex.ErrContextLost）；
//  3. RunTurn 续跑 → 记账 → 按 ExitReason 收敛本回合运行行。
//
// 上下文丢失时本回合 run 落 failed/exit_reason=resume_lost，返回的错误包装 codex.ErrContextLost，
// 调用方据此不把票推进 done、也绝不新开线程。工作区不变（沿用 wsPath）。
func (cfg RunOneConfig) continueTurn(ctx context.Context, drv harness.Driver, d store.IssueDetail, wsPath string, thread harness.Thread, prompt string) (turnRunID string, result harness.TurnResult, err error) {
	turnRunID, err = cfg.Store.StartRun(ctx, store.Run{
		IssueID: d.ID, ProjectID: projectIDOf(d.ProjectID), Attempt: d.Attempt, Model: cfg.Provider.Model,
	})
	if err != nil {
		return "", harness.TurnResult{}, fmt.Errorf("工单 %s：建续跑回合运行记录失败：%w", d.ID, err)
	}
	// 续跑沿用原线程：先把线程 ID 记到本回合运行行，成功与上下文丢失都能看出是哪个线程、前后一致。
	if err = cfg.Store.SetRunThread(ctx, turnRunID, thread.ID, cfg.Provider.Model); err != nil {
		return turnRunID, harness.TurnResult{}, fmt.Errorf("工单 %s：记录续跑回合线程失败：%w", d.ID, err)
	}
	usdBudget := cfg.usdBudgetFor(ctx, d)
	finalized := false
	// 任何提前返回都要收敛本回合运行行，绝不留下 running。成功/丢失两条明确路径会先收敛并置位。
	defer func() {
		if finalized {
			return
		}
		reason := ""
		if err != nil {
			reason = err.Error()
		}
		cfg.finishTurn(turnRunID, wsPath, store.RunFailed, reason)
	}()

	resumed, rerr := drv.Resume(ctx, thread.ID)
	if rerr != nil {
		if errors.Is(rerr, codex.ErrContextLost) {
			err = fmt.Errorf("工单 %s：续跑上下文丢失（原线程 %s）：%w", d.ID, thread.ID, rerr)
			finalized = true
			cfg.finishTurn(turnRunID, wsPath, store.RunFailed, runExitReasonResumeLost)
			return turnRunID, harness.TurnResult{}, err
		}
		err = fmt.Errorf("工单 %s：续跑回合无法接回原线程 %s：%w", d.ID, thread.ID, rerr)
		return turnRunID, harness.TurnResult{}, err
	}

	sink := &runEventSink{st: cfg.Store, ctx: ctx, runID: turnRunID, issueID: d.ID}
	result, err = drv.RunTurn(ctx, resumed, harness.RunTurnParams{Prompt: prompt, OnEvent: sink.onEvent})
	sink.flush()
	gotUsage := result.Usage.InputTokens > 0 || result.Usage.OutputTokens > 0
	accErr := cfg.recordTurnCost(ctx, d, turnRunID, usdBudget, result, gotUsage)
	if err != nil {
		if accErr != nil {
			err = fmt.Errorf("%v（另：%v）", err, accErr)
		}
		return turnRunID, result, err
	}
	if accErr != nil {
		err = accErr
		return turnRunID, result, err
	}
	if result.ExitReason != harness.ExitCompleted {
		err = fmt.Errorf("工单 %s：续跑回合未正常完成（%s）", d.ID, result.ExitReason)
		return turnRunID, result, err
	}
	finalized = true
	cfg.finishTurn(turnRunID, wsPath, store.RunOK, "")
	return turnRunID, result, nil
}
