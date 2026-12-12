package config

import (
	"path/filepath"
	"strings"
	"testing"
)

// 门禁判定依据来自配置：项目级命令清单 + 取哪个角色的门禁清单 + 重试上限，改配置即改判定依据。
func TestLoadGateConfig(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	repo := filepath.Join(dir, "repo.yaml")
	writeFile(t, user, "gate:\n  commands:\n    - echo user-default\n  retry_limit: 5\n")
	writeFile(t, repo, "gate:\n  commands:\n    - go build ./...\n    - go test ./...\n  role: developer\n  retry_limit: 1\n")

	cfg, err := Load(user, repo)
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	if len(cfg.Gate.Commands) != 2 || cfg.Gate.Commands[0] != "go build ./..." || cfg.Gate.Commands[1] != "go test ./..." {
		t.Errorf("仓库层 gate.commands 应覆盖用户层，得到 %v", cfg.Gate.Commands)
	}
	if cfg.Gate.Role != "developer" {
		t.Errorf("gate.role 应为 developer，得到 %q", cfg.Gate.Role)
	}
	if cfg.Gate.RetryLimit != 1 {
		t.Errorf("gate.retry_limit 应为 1，得到 %d", cfg.Gate.RetryLimit)
	}
}

// 没配 gate 时清单为空、重试上限为「未配置」（由调用方取默认），不臆造命令。
func TestLoadGateDefaultsEmpty(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(filepath.Join(dir, "user.yaml"), filepath.Join(dir, "repo.yaml"))
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	if len(cfg.Gate.Commands) != 0 || cfg.Gate.Role != "" || cfg.Gate.RetryLimit != GateRetryUnset {
		t.Errorf("未配置 gate 时应为空清单，得到 %+v", cfg.Gate)
	}
}

// 明确配 retry_limit: 0 是「不回灌」，与「没写这个键」必须区分开；
// 项目层只写 commands 时沿用用户层的重试上限，不被抹掉。
func TestLoadGateRetryZeroMeansNoRetryAndInheritsWhenAbsent(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	repo := filepath.Join(dir, "repo.yaml")
	writeFile(t, user, "gate:\n  commands:\n    - echo base\n  retry_limit: 4\n")
	writeFile(t, repo, "gate:\n  commands:\n    - echo repo\n")
	cfg, err := Load(user, repo)
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	if cfg.Gate.RetryLimit != 4 {
		t.Errorf("项目层没写 retry_limit 应沿用用户层 4，得到 %d", cfg.Gate.RetryLimit)
	}

	writeFile(t, repo, "gate:\n  commands:\n    - echo repo\n  retry_limit: 0\n")
	cfg, err = Load(user, repo)
	if err != nil {
		t.Fatalf("加载配置失败：%v", err)
	}
	if cfg.Gate.RetryLimit != 0 {
		t.Errorf("明确配 0 应保留 0（不回灌），得到 %d", cfg.Gate.RetryLimit)
	}
}

// 写错的 gate 键/值要点名到具体键，不静默降级（ADR 0007）。
func TestLoadRejectsBadGateConfig(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"未知子键", "gate:\n  command: [a]\n", "gate.command"},
		{"commands 不是列表", "gate:\n  commands: go test\n", "gate.commands"},
		{"commands 含非字符串", "gate:\n  commands:\n    - 1\n", "gate.commands[0]"},
		{"role 不是字符串", "gate:\n  role: [a]\n", "gate.role"},
		{"retry_limit 负数", "gate:\n  retry_limit: -1\n", "gate.retry_limit"},
		{"retry_limit 非整数", "gate:\n  retry_limit: 很多次\n", "gate.retry_limit"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			repo := filepath.Join(dir, "repo.yaml")
			writeFile(t, repo, c.body)
			_, err := Load(filepath.Join(dir, "user.yaml"), repo)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("应报错并点名 %q，得到 %v", c.want, err)
			}
		})
	}
}

// 项目层门禁跟着项目走：两个项目各自的清单互不污染（ADR 0019）。
func TestLoadProjectsGatePerProject(t *testing.T) {
	dir := t.TempDir()
	repoA := filepath.Join(dir, "a")
	repoB := filepath.Join(dir, "b")
	writeFile(t, filepath.Join(repoA, "museloop.yaml"), "gate:\n  commands:\n    - make lint-a\n  role: developer\n")
	writeFile(t, filepath.Join(repoB, "museloop.yaml"), "gate:\n  commands:\n    - make lint-b\n")
	user := filepath.Join(dir, "config.yaml")
	writeFile(t, user, "gate:\n  commands:\n    - echo base\nprojects:\n  a: "+repoA+"\n  b: "+repoB+"\n")

	pcs, err := LoadProjects(user)
	if err != nil {
		t.Fatalf("加载项目配置失败：%v", err)
	}
	a, b := findProject(t, pcs, "a"), findProject(t, pcs, "b")
	if len(a.Gate.Commands) != 1 || a.Gate.Commands[0] != "make lint-a" || a.Gate.Role != "developer" {
		t.Errorf("项目 a 门禁不对：%+v", a.Gate)
	}
	if len(b.Gate.Commands) != 1 || b.Gate.Commands[0] != "make lint-b" {
		t.Errorf("项目 b 门禁不对：%+v", b.Gate)
	}
	if b.Gate.Role != "" {
		t.Errorf("项目 b 不该继承 a 的角色，得到 %q", b.Gate.Role)
	}
}
