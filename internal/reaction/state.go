package reaction

import "time"

// 默认节奏（docs/规格-架构.md「反馈回灌时序」；上限取 F19「最多 3 个续跑回合」）：
// 每类默认 1 分钟查一次，同票同类触发后冷却 5 分钟，最多触发 3 次；
// 没命中就按 2 倍退避拉长间隔，封顶 5 分钟，避免空转打爆平台 API。
const (
	DefaultInterval    = time.Minute
	DefaultCooldown    = 5 * time.Minute
	DefaultMaxAttempts = 3
	DefaultBackoffMax  = 5 * time.Minute
)

// Policy 是一类反应自己的节奏与上限。每类一份，互不影响：
// 把一类的 Interval 调长只拖慢它自己（#123 验收①）。
type Policy struct {
	// Interval 是命中/未命中后的常规检查周期。
	Interval time.Duration
	// Cooldown 是同票同类触发一次后的冷却窗口，期内不再触发（抖动不放大）。
	Cooldown time.Duration
	// MaxAttempts 是最多触发几次续跑；到顶置 exhausted，升级后转 escalated。
	MaxAttempts int
	// BackoffMax 是连续未命中/探测失败时退避的封顶。
	BackoffMax time.Duration
}

// normalized 用默认值补齐零值与负值，让调用方只写要覆盖的字段。
func (p Policy) normalized() Policy {
	if p.Interval <= 0 {
		p.Interval = DefaultInterval
	}
	if p.Cooldown < 0 {
		p.Cooldown = DefaultCooldown
	}
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = DefaultMaxAttempts
	}
	if p.BackoffMax <= 0 {
		p.BackoffMax = DefaultBackoffMax
	}
	if p.BackoffMax < p.Interval {
		p.BackoffMax = p.Interval
	}
	return p
}

// backoff 算连续未命中 misses 次后的等待：base * 2^misses，封顶 cap。
// misses==0 即立即（首个周期由 Policy.Interval 给，不在这里叠加）。
// 移位上限与溢出都收敛到 cap，绝不返回负间隔（否则下次检查时间会倒退，变成每跳狂查）。
// 口径与 Sortie ci_reconcile.go computeCIPendingDelay 一致（Apache-2.0 §4）。
func backoff(misses int, base, cap time.Duration) time.Duration {
	if misses <= 0 {
		return 0
	}
	if misses > 30 {
		return cap
	}
	d := base * time.Duration(1<<uint(misses))
	if d <= 0 || d > cap {
		return cap
	}
	return d
}
