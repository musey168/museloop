package reaction

import (
	"context"
	"log"

	"github.com/musey168/museloop/internal/store"
)

// watchedStatuses 是「还在盯反馈」的工单状态：跑完等人确认、以及仍在跑/已认领的票。
// done / closed 已收尾不再盯；failed 保留（失败票仍可能被评审/CI 反馈拉回来修）。
var watchedStatuses = []string{"claimed", "running", "waiting_human", "failed"}

// Pass 是主循环每跳调用一次的反应 pass：先热重载配置（#124）、首次调用时重建重启前的待处理反应，
// 再把该盯的票登记进反应集，最后跑一跳探测。
// 主循环只需在单跳末尾调它一次，不必知道有几类、各自周期多长（#123 的挂接点）。
//
// 登记是幂等的：已有的触发次数、冷却与按票关停开关都不会被冲掉。
func (r *Runtime) Pass(ctx context.Context) (Report, error) {
	r.reloadPolicies()
	r.ensureRebuilt(ctx)
	issues, err := r.store.ListIssues(ctx, store.IssueFilter{Statuses: watchedStatuses})
	if err != nil {
		return newReport(), err
	}
	for _, iss := range issues {
		if err := r.Watch(ctx, iss); err != nil {
			log.Printf("反应登记工单 %s 失败（本跳跳过该票）：%v", iss.ID, err)
		}
	}
	return r.Tick(ctx)
}

// reloadPolicies 每跳热重载一次反应配置：改了配置下一个 tick 即生效。
// 重载失败保留上一次可用配置（Reload 内部已记错误并写日志），引擎不带着坏配置跑，本跳照常。
func (r *Runtime) reloadPolicies() {
	if r.reloadFrom == nil {
		return
	}
	// 错误已在 Reload 内记录并留中文日志；这里刻意不中断本跳。
	_ = r.Reload(r.reloadFrom)
}

// ensureRebuilt 在第一次 Pass 时重建重启前的待处理反应（#124 验收③④）。
// 只做一次：重建是启动期动作，之后每跳重复做既无意义又会反复刷日志。
// 组合根也可在启动流程里显式调 Rebuild（幂等，不会重复关停）。
func (r *Runtime) ensureRebuilt(ctx context.Context) {
	r.reloadMu.Lock()
	done := r.rebuilt
	r.rebuilt = true
	r.reloadMu.Unlock()
	if done {
		return
	}
	if _, err := r.Rebuild(ctx); err != nil {
		log.Printf("重启重建待处理反应失败（后续跳会继续尝试）：%v", err)
		r.reloadMu.Lock()
		r.rebuilt = false
		r.reloadMu.Unlock()
	}
}
