package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// 反应配置来自 reactions 段（#124）：每类一组节奏键，毫秒整数口径与 hooks.timeout_ms 一致。
// 没写的键留零值，由 reaction.Policy.normalized 补默认，两层各写一部分互不抹掉。
func TestLoadReactionsPerKindAndLayerOverride(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	repo := filepath.Join(dir, "repo.yaml")
	writeFile(t, user, `reactions:
  ci_failure:
    interval_ms: 60000
    max_attempts: 5
  review_comments:
    max_attempts: 2
`)
	writeFile(t, repo, `reactions:
  ci_failure:
    interval_ms: 30000
`)

	cfg, err := Load(user, repo)
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	ci := cfg.Reactions["ci_failure"]
	if ci.IntervalMS != 30000 {
		t.Errorf("仓库层 interval_ms 应覆盖用户层为 30000，得到 %d", ci.IntervalMS)
	}
	if ci.MaxAttempts != 5 {
		t.Errorf("仓库层没写 max_attempts，应沿用用户层的 5，得到 %d", ci.MaxAttempts)
	}
	review := cfg.Reactions["review_comments"]
	if review.MaxAttempts != 2 || review.IntervalMS != 0 {
		t.Errorf("评审类应为 max_attempts=2、interval_ms 未配置留 0，得到 %+v", review)
	}
	if review.CooldownMS != ReactionCooldownUnset {
		t.Errorf("没写 cooldown_ms 应为未配置哨兵 %d（取默认冷却），得到 %d", ReactionCooldownUnset, review.CooldownMS)
	}
	if _, ok := cfg.Reactions["bot_review"]; ok {
		t.Errorf("没写的类别不该凭空出现：%v", cfg.Reactions)
	}
}

// 未配置 reactions 时为空映射：全部类别走运行时默认节奏，不臆造配置。
func TestLoadReactionsDefaultsEmpty(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(filepath.Join(dir, "user.yaml"), filepath.Join(dir, "repo.yaml"))
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	if len(cfg.Reactions) != 0 {
		t.Errorf("未配置 reactions 应为空映射，得到 %v", cfg.Reactions)
	}
}

// 空段（reactions: 或 reactions: {}）合法，等价于全默认。
func TestLoadReactionsEmptyBlock(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo.yaml")
	writeFile(t, repo, "reactions: {}\n")
	cfg, err := Load(filepath.Join(dir, "user.yaml"), repo)
	if err != nil {
		t.Fatalf("空 reactions 段应合法：%v", err)
	}
	if len(cfg.Reactions) != 0 {
		t.Errorf("空段应为空映射，得到 %v", cfg.Reactions)
	}
	writeFile(t, repo, "reactions:\n")
	if _, err := Load(filepath.Join(dir, "user.yaml"), repo); err != nil {
		t.Fatalf("reactions: 空值应合法：%v", err)
	}
}

// 写错的键必须点名到具体路径并给中文说明（ADR 0007 / B7），不静默忽略。
func TestLoadReactionsRejectsBadValues(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantKey string
	}{
		{"未知类别", "reactions:\n  ci_failures:\n    interval_ms: 1000\n", "reactions.ci_failures"},
		{"未知节奏键", "reactions:\n  ci_failure:\n    interval: 1000\n", "reactions.ci_failure.interval"},
		{"周期非整数", "reactions:\n  ci_failure:\n    interval_ms: \"1m\"\n", "reactions.ci_failure.interval_ms"},
		{"周期为零", "reactions:\n  ci_failure:\n    interval_ms: 0\n", "reactions.ci_failure.interval_ms"},
		{"周期为负", "reactions:\n  ci_failure:\n    interval_ms: -5\n", "reactions.ci_failure.interval_ms"},
		{"冷却为负", "reactions:\n  ci_failure:\n    cooldown_ms: -1\n", "reactions.ci_failure.cooldown_ms"},
		{"次数为零", "reactions:\n  review_comments:\n    max_attempts: 0\n", "reactions.review_comments.max_attempts"},
		{"次数非整数", "reactions:\n  review_comments:\n    max_attempts: 三\n", "reactions.review_comments.max_attempts"},
		{"退避封顶为负", "reactions:\n  bot_review:\n    backoff_max_ms: -2\n", "reactions.bot_review.backoff_max_ms"},
		{"段不是映射", "reactions: [ci_failure]\n", "reactions"},
		{"类别不是映射", "reactions:\n  ci_failure: 30000\n", "reactions.ci_failure"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			repo := filepath.Join(dir, "repo.yaml")
			writeFile(t, repo, tc.body)
			_, err := Load(filepath.Join(dir, "user.yaml"), repo)
			if err == nil {
				t.Fatalf("坏配置应报错，却加载成功")
			}
			if !strings.Contains(err.Error(), tc.wantKey) {
				t.Fatalf("错误应点名键 %q，得到：%v", tc.wantKey, err)
			}
			if !strings.Contains(err.Error(), "配置键") {
				t.Fatalf("错误应是中文配置键说明，得到：%v", err)
			}
		})
	}
}

// 七类都认，四个节奏键都能配；显式 cooldown_ms: 0（关冷却）是合法意图，不被当成未配置。
func TestLoadReactionsAllKindsAndZeroCooldown(t *testing.T) {
	dir := t.TempDir()
	repo := filepath.Join(dir, "repo.yaml")
	writeFile(t, repo, `reactions:
  label_commands:
    interval_ms: 45000
  ci_failure:
    cooldown_ms: 0
  review_comments:
    backoff_max_ms: 120000
  bot_review:
    max_attempts: 4
  merge_conflicts:
    interval_ms: 90000
  auto_merge:
    cooldown_ms: 60000
  merge_completion:
    interval_ms: 30000
`)
	cfg, err := Load(filepath.Join(dir, "user.yaml"), repo)
	if err != nil {
		t.Fatalf("七类节奏键应全部可配：%v", err)
	}
	if len(cfg.Reactions) != 7 {
		t.Fatalf("应解析出 7 类，得到 %d：%v", len(cfg.Reactions), cfg.Reactions)
	}
	if cfg.Reactions["ci_failure"].CooldownMS != 0 {
		t.Errorf("显式 0 冷却应保留为 0，得到 %d", cfg.Reactions["ci_failure"].CooldownMS)
	}
	if cfg.Reactions["label_commands"].IntervalMS != 45000 ||
		cfg.Reactions["review_comments"].BackoffMaxMS != 120000 ||
		cfg.Reactions["bot_review"].MaxAttempts != 4 {
		t.Errorf("各类节奏键应各归各位，得到 %v", cfg.Reactions)
	}
}
