// 本文件是 #113 第二层独立评审在调度侧的接线适配层：
//   - reviewSession：用同一个 driver 经 driver.OpenThread 另开一个「独立线程（会话）」跑评审回合，
//     线程标识与干活线程不同；评审回合单独落一行 runs（role=reviewer），原样捕获评审 agent 的文字输出。
//   - reviewRetrier：评审不通过时把评审原文回灌给干活 agent，走 #110 continueTurn 在原线程续跑重试。
//   - buildReviewLayer：把二者装成 verify.Review，交给验证链接入（最终把 review 层替换占位层由 #114 接线）。
//
// 只做「接线」：判定逻辑都在 internal/verify/review.go，本文件不重复判定。复用 verify_flow 里的
// storeRecorder 与 continueTurn，不新增迁移、不改 verify_flow.go。
package scheduler

import (
	"context"
	"fmt"
	"strings"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
)

// reviewSession 在一个独立会话（新线程）里跑评审回合。
type reviewSession struct {
	cfg    RunOneConfig
	drv    harness.Driver
	d      store.IssueDetail
	wsPath string
	role   string
}

func (r *reviewSession) RunReviewSession(ctx context.Context, prompt string) (verify.ReviewSessionResult, error) {
	// 独立会话身份：另开线程，与干活的线程不是同一个。
	thread, err := r.drv.OpenThread(ctx, harness.OpenThreadParams{IssueID: r.d.ID, WorkspacePath: r.wsPath})
	if err != nil {
		return verify.ReviewSessionResult{}, fmt.Errorf("工单 %s：开评审线程失败：%w", r.d.ID, err)
	}
	// 评审回合单独一行 runs（role=reviewer），turn_seq 由 store 递增；证据/事件归属本运行行。
	runID, err := r.cfg.Store.StartRun(ctx, store.Run{
		IssueID: r.d.ID, ProjectID: projectIDOf(r.d.ProjectID), Attempt: r.d.Attempt,
		Role: r.role, Model: r.cfg.Provider.Model,
	})
	if err != nil {
		return verify.ReviewSessionResult{}, fmt.Errorf("工单 %s：建评审回合运行失败：%w", r.d.ID, err)
	}
	if err := r.cfg.Store.SetRunThread(ctx, runID, thread.ID, r.cfg.Provider.Model); err != nil {
		return verify.ReviewSessionResult{}, fmt.Errorf("工单 %s：记录评审回合线程失败：%w", r.d.ID, err)
	}
	usdBudget := r.cfg.usdBudgetFor(ctx, r.d)
	finalized := false
	defer func() {
		if finalized {
			return
		}
		r.cfg.finishTurn(runID, r.wsPath, store.RunFailed, "评审回合未正常收敛")
	}()

	// 评审原文既要整体带回判定层，也要按回合事件落进运行历史（运行详情/watch 能实时回看）。
	var raw strings.Builder
	sink := &runEventSink{st: r.cfg.Store, ctx: ctx, runID: runID, issueID: r.d.ID}
	res, runErr := r.drv.RunTurn(ctx, thread, harness.RunTurnParams{
		Prompt: prompt,
		OnEvent: func(e harness.Event) {
			if e.Type == harness.EventText {
				raw.WriteString(e.Text)
			}
			sink.onEvent(e)
		},
	})
	sink.flush()
	// 评审也是真回合、真花 token：与干活回合一样记账（失败/取消也记），否则成本刹车看不到评审花费。
	gotUsage := res.Usage.InputTokens > 0 || res.Usage.OutputTokens > 0
	accErr := r.cfg.recordTurnCost(ctx, r.d, runID, usdBudget, res, gotUsage)
	out := verify.ReviewSessionResult{RunID: runID, ThreadID: thread.ID, RawOutput: raw.String()}
	if run, gerr := r.cfg.Store.GetRun(ctx, runID); gerr == nil {
		out.TurnSeq = run.TurnSeq
	}
	if runErr != nil {
		r.cfg.finishTurn(runID, r.wsPath, store.RunFailed, runErr.Error())
		finalized = true
		return out, runErr
	}
	if accErr != nil {
		r.cfg.finishTurn(runID, r.wsPath, store.RunFailed, accErr.Error())
		finalized = true
		return out, accErr
	}
	if res.ExitReason != harness.ExitCompleted {
		reason := fmt.Sprintf("评审回合未正常完成（%s）", res.ExitReason)
		r.cfg.finishTurn(runID, r.wsPath, store.RunFailed, reason)
		finalized = true
		return out, fmt.Errorf("工单 %s：%s", r.d.ID, reason)
	}
	r.cfg.finishTurn(runID, r.wsPath, store.RunOK, "")
	finalized = true
	return out, nil
}

// reviewRetrier 把评审原文回灌给干活 agent，并在其原线程续跑一回合。
type reviewRetrier struct {
	cfg    RunOneConfig
	drv    harness.Driver
	d      store.IssueDetail
	wsPath string
	thread harness.Thread // 干活的原线程
}

func (r *reviewRetrier) RetryAfterReview(ctx context.Context, prompt string) (verify.ReviewRetryResult, error) {
	runID, _, err := r.cfg.continueTurn(ctx, r.drv, r.d, r.wsPath, r.thread, prompt)
	if err != nil {
		return verify.ReviewRetryResult{}, err
	}
	run, gerr := r.cfg.Store.GetRun(ctx, runID)
	if gerr != nil {
		return verify.ReviewRetryResult{RunID: runID, ThreadID: r.thread.ID}, fmt.Errorf("读评审重试回合运行失败：%w", gerr)
	}
	return verify.ReviewRetryResult{RunID: runID, TurnSeq: run.TurnSeq, ThreadID: run.ThreadID}, nil
}

// buildReviewLayer 组装第二层独立评审：评审角色 + 独立会话 + 原线程回灌重试 + 证据落库。
// roleName/rolePrompt 来自角色配置（roles/，体现「另一个角色」）；最终接线由 #114 负责。
func (cfg RunOneConfig) buildReviewLayer(drv harness.Driver, d store.IssueDetail, wsPath string, thread harness.Thread, roleName, rolePrompt string) *verify.Review {
	return &verify.Review{
		Role:       roleName,
		RolePrompt: rolePrompt,
		Session:    &reviewSession{cfg: cfg, drv: drv, d: d, wsPath: wsPath, role: roleName},
		Retrier:    &reviewRetrier{cfg: cfg, drv: drv, d: d, wsPath: wsPath, thread: thread},
		Evidence:   storeRecorder{st: cfg.Store},
	}
}
