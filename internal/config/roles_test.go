package config

import (
	"path/filepath"
	"testing"
)

// 角色路径接线（ADR 0010）：仓库层取 <仓库>/roles，个人层取配置文件同级的 roles（即 ~/.museloop/roles）。
func TestLoadRoleDirsFromPaths(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "home", ".museloop", "config.yaml")
	repo := filepath.Join(dir, "proj", "museloop.yaml")

	cfg, err := Load(user, repo)
	if err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	if want := filepath.Join(dir, "proj", "roles"); cfg.Roles.RepoDir != want {
		t.Errorf("仓库层角色目录 = %q，期望 %q", cfg.Roles.RepoDir, want)
	}
	if want := filepath.Join(dir, "home", ".museloop", "roles"); cfg.Roles.PersonalDir != want {
		t.Errorf("个人层角色目录 = %q，期望 %q", cfg.Roles.PersonalDir, want)
	}
}

// 没有仓库层配置时（repoPath 为空），只给出个人层目录，不臆造一个相对 roles 路径。
func TestLoadRoleDirsEmptyRepoPath(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")

	cfg, err := Load(user, "")
	if err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	if cfg.Roles.RepoDir != "" {
		t.Errorf("repoPath 为空时仓库层角色目录应为空，得到 %q", cfg.Roles.RepoDir)
	}
	if want := filepath.Join(dir, "roles"); cfg.Roles.PersonalDir != want {
		t.Errorf("个人层角色目录 = %q，期望 %q", cfg.Roles.PersonalDir, want)
	}
}
