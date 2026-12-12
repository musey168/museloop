package reaction

import (
	"context"
	"fmt"
	"log"
	"time"

	"github.com/musey168/museloop/internal/config"
	"github.com/musey168/museloop/internal/store"
)

// RebuildWindow 是重启重建的活动窗口：30 天，与工作区保留下限对齐
// （docs/规格-架构.md 七、ADR 0016）。窗口外的历史反应不重建，也不删除（清理归 sweep）。
const RebuildWindow = 30 * 24 * time.Hour

// ConfigLoader 重新读一遍反应配置（组合根把 config.Load 包成它，只取 reactions 段）。
// 返回错误时整份新配置被拒收：保留上一次可用配置继续跑，错误原样上抛（中文、点名到键）。
type ConfigLoader func() (map[string]config.ReactionSetting, error)

// PoliciesFromConfig 把配置里的毫秒设置转成各类 Policy。
// 没写的类别、没写的键都留零值交给 Policy.normalized 补默认；
// cooldown_ms 未配置（哨兵 -1）取默认冷却，显式 0 才是关冷却。
func PoliciesFromConfig(settings map[string]config.ReactionSetting) map[Kind]Policy {
	out := make(map[Kind]Policy, len(settings))
	for name, s := range settings {
		cooldown := DefaultCooldown
		if s.CooldownMS >= 0 {
			cooldown = time.Duration(s.CooldownMS) * time.Millisecond
		}
		out[Kind(name)] = Policy{
			Interval:    time.Duration(s.IntervalMS) * time.Millisecond,
			Cooldown:    cooldown,
			MaxAttempts: s.MaxAttempts,
			BackoffMax:  time.Duration(s.BackoffMaxMS) * time.Millisecond,
		}
	}
	return out
}

// normalizedPolicies 按全部类别补齐默认，得到一份可直接整体替换的完整快照。
func normalizedPolicies(in map[Kind]Policy) map[Kind]Policy {
	out := make(map[Kind]Policy, len(Kinds))
	for _, k := range Kinds {
		out[k] = in[k].normalized()
	}
	return out
}

// Reload 热重载反应配置：重新加载 → 校验 → 整体换快照（#124 验收①②）。
// 换的是整份归一化后的新 map，读方拿到的永远是完整一份，不存在半更新；
// 加载或校验失败时旧快照原样保留，返回中文错误说明哪个键、为什么错，不静默、不崩。
// 新节奏从下一次探测/触发起生效（已排定的 next_check_at 不回拨，口径同
// Sortie attempt_settings.go「reload reaches a claim already held」，Apache-2.0 §4）。
//
// 挂接：主循环每跳在 Pass 前调一次（或文件变更时调），本票不改 loop.go，接线收口统一挂。
func (r *Runtime) Reload(load ConfigLoader) error {
	if load == nil {
		return fmt.Errorf("热重载缺少配置加载器（ConfigLoader）")
	}
	settings, err := load()
	if err == nil {
		for name := range settings {
			if !ValidKind(Kind(name)) {
				err = fmt.Errorf("配置键 %q 有误：无法识别的反应类别；支持：%v", "reactions."+name, Kinds)
				break
			}
		}
	}
	if err != nil {
		r.reloadMu.Lock()
		r.lastReloadErr = err
		r.reloadMu.Unlock()
		log.Printf("反应配置热重载失败，保留上一次可用配置继续跑：%v", err)
		return err
	}
	next := normalizedPolicies(PoliciesFromConfig(settings))
	r.reloadMu.Lock()
	r.policies = next
	r.lastReloadErr = nil
	r.reloadMu.Unlock()
	return nil
}

// LastReloadError 返回最近一次热重载的错误；nil 表示最近一次成功（或从未重载）。
// 供健康探针与日志观测「引擎是否正带着旧配置跑」（#125 埋点可读它）。
func (r *Runtime) LastReloadError() error {
	r.reloadMu.RLock()
	defer r.reloadMu.RUnlock()
	return r.lastReloadErr
}

// policyFor 读一类当前生效的节奏。写方整体换 map、读方整体取引用，同一把锁，无半更新。
func (r *Runtime) policyFor(kind Kind) Policy {
	r.reloadMu.RLock()
	defer r.reloadMu.RUnlock()
	return r.policies[kind]
}

// Rebuild 引擎重启后重建待处理反应（#124 验收③④）：按 reactions 表的状态记录，
// 只把最近活动窗口（RebuildWindow）内、仍需继续盯的行算作恢复；已触发次数、冷却、指纹
// 与按票关停开关全部沿用库里的行，下一跳 Tick 直接按这些行继续处理，反馈不丢。
// 已收尾工单不算恢复（避免对已关票白打平台 API）；已用尽/已升级不在活动集（ListActiveReactions 已滤）。
//
// 窗口外的行会被关停（enabled=0）而不是删除：不关停的话 ListDueReactions 仍会把它们捞出来
// 每跳探测，「只重建窗口内」就成了空话；30 天无活动的工作区也可能已被 sweep 清掉，续跑无处可跑。
// 口径同 Sortie ci_reconcile.go:95「ci watch window elapsed, dropping」（Apache-2.0 §4），
// 差别是我们持久化成开关而不是丢内存条目，人可用 SetReactionEnabled 放回来。行本身不删。
//
// 返回恢复的行数。挂接：启动流程在首轮 Tick 前调一次（docs/规格-架构.md 七之五），本票不改 loop.go。
func (r *Runtime) Rebuild(ctx context.Context) (int, error) {
	now := r.now()
	since := now.Add(-RebuildWindow)
	recs, err := r.store.ListActiveReactions(ctx, since)
	if err != nil {
		return 0, fmt.Errorf("重启重建读活动反应失败：%w", err)
	}
	resumed := 0
	for _, rec := range recs {
		detail, err := r.store.GetIssue(ctx, rec.IssueID)
		if err != nil {
			log.Printf("重启重建读工单 %s 失败（本条跳过）：%v", rec.IssueID, err)
			continue
		}
		if terminalIssue(detail.Status) {
			continue
		}
		resumed++
	}
	dropped, err := r.dropStale(ctx, since)
	if err != nil {
		return resumed, err
	}
	if resumed > 0 || dropped > 0 {
		log.Printf("重启重建待处理反应：恢复 %d 条（最近 %.0f 天活动窗口内），窗口外关停 %d 条",
			resumed, RebuildWindow.Hours()/24, dropped)
	}
	return resumed, nil
}

// dropStale 关停活动窗口外仍可轮询的反应行，让重启后的探测集有界。
// 复用 ListReactions 的状态过滤，不新增查询；只改开关，不删行、不动次数与指纹。
func (r *Runtime) dropStale(ctx context.Context, since time.Time) (int, error) {
	dropped := 0
	for _, state := range []string{store.ReactionPending, store.ReactionFired} {
		recs, err := r.store.ListReactions(ctx, store.ReactionFilter{State: state})
		if err != nil {
			return dropped, fmt.Errorf("重启重建读窗口外反应失败：%w", err)
		}
		for _, rec := range recs {
			if !rec.Enabled || reactionUpdatedAfter(rec, since) {
				continue
			}
			if err := r.store.SetReactionEnabled(ctx, rec.IssueID, rec.Kind, false); err != nil {
				log.Printf("重启重建关停窗口外反应 %s / %s 失败（本条跳过）：%v", rec.IssueID, rec.Kind, err)
				continue
			}
			log.Printf("反应 %s 工单 %s 超过 %.0f 天无活动，重启不再自动盯（行保留，可人工放回）",
				rec.Kind, rec.IssueID, RebuildWindow.Hours()/24)
			dropped++
		}
	}
	return dropped, nil
}

// reactionUpdatedAfter 判定行的最近活动是否不早于 since。
// updated_at 是 RFC3339Nano(UTC) 文本，按秒级前缀比较，与 ListActiveReactions 同口径，
// 避开变长纳秒小数导致的字典序误判。
func reactionUpdatedAfter(rec store.Reaction, since time.Time) bool {
	stamp := rec.UpdatedAt
	if len(stamp) > 19 {
		stamp = stamp[:19]
	}
	return stamp >= since.UTC().Format("2006-01-02T15:04:05")
}
