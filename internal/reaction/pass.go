package reaction

import (
	"context"
	"log"

	"github.com/musey168/museloop/internal/store"
)

// watchedStatuses 是「还在盯反馈」的工单状态：跑完等人确认、以及仍在跑/已认领的票。
// done / closed 已收尾不再盯；failed 保留（失败票仍可能被评审/CI 反馈拉回来修）。
var watchedStatuses = []string{"claimed", "running", "waiting_human", "failed"}

// Pass 是主循环每跳调用一次的反应 pass：先把该盯的票登记进反应集，再跑一跳探测。
// 主循环只需在单跳末尾调它一次，不必知道有几类、各自周期多长（#123 的挂接点）。
//
// 登记是幂等的：已有的触发次数、冷却与按票关停开关都不会被冲掉。
func (r *Runtime) Pass(ctx context.Context) (Report, error) {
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
