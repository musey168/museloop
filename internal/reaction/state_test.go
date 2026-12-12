package reaction

import (
	"testing"
	"time"
)

// 退避按连续未命中次数指数增长并封顶：base*2^misses，绝不溢出成负数。
func TestBackoffGrowsAndCaps(t *testing.T) {
	base, cap := 10*time.Second, 5*time.Minute
	cases := []struct {
		misses int
		want   time.Duration
	}{
		{0, 0},
		{1, 20 * time.Second},
		{2, 40 * time.Second},
		{3, 80 * time.Second},
		{4, 160 * time.Second},
		{5, 5 * time.Minute},
		{6, 5 * time.Minute},
		{1000, 5 * time.Minute},
		{-3, 0},
	}
	for _, c := range cases {
		if got := backoff(c.misses, base, cap); got != c.want {
			t.Errorf("连续未命中 %d 次的退避应为 %s，得到 %s", c.misses, c.want, got)
		}
	}
}

// 每类策略各自独立：改一类的周期不动另一类；零值补默认，负数按默认兜底。
func TestPolicyPerKindIndependent(t *testing.T) {
	ci := Policy{Interval: time.Hour}.normalized()
	review := Policy{}.normalized()

	if ci.Interval != time.Hour {
		t.Fatalf("显式周期应保留，得到 %s", ci.Interval)
	}
	if review.Interval != DefaultInterval {
		t.Fatalf("零值周期应补默认 %s，得到 %s", DefaultInterval, review.Interval)
	}
	if review.MaxAttempts != DefaultMaxAttempts {
		t.Fatalf("零值上限应补默认 %d，得到 %d", DefaultMaxAttempts, review.MaxAttempts)
	}
	if ci.MaxAttempts != DefaultMaxAttempts {
		t.Fatalf("改周期不该动上限，得到 %d", ci.MaxAttempts)
	}
	// 评审类默认最多 3 个续跑回合（F19），与通用默认一致但显式可覆盖。
	if got := (Policy{MaxAttempts: 5}).normalized().MaxAttempts; got != 5 {
		t.Fatalf("显式上限应保留，得到 %d", got)
	}
	if got := (Policy{Interval: -time.Second}).normalized().Interval; got != DefaultInterval {
		t.Fatalf("负周期应兜底为默认，得到 %s", got)
	}
}
