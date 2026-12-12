// @requires-live 依赖节点 git：从真实 museloop.yaml 的 repos: 配置走到定位，不用 mock。
package repo_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/musey168/museloop/internal/config"
	"github.com/musey168/museloop/internal/repo"
)

func TestConfigReposFeedsLocator(t *testing.T) {
	checkout := filepath.Join(t.TempDir(), "widgets")
	if err := os.MkdirAll(checkout, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", "origin", "https://github.com/acme/widgets.git"},
	} {
		cmd := exec.Command("git", append([]string{"-C", checkout}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败：%v\n%s", args, err, out)
		}
	}

	user := filepath.Join(t.TempDir(), "config.yaml")
	body := "repos:\n  - path: " + checkout + "\n    name: widgets\n"
	if err := os.WriteFile(user, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(user, filepath.Join(t.TempDir(), "museloop.yaml"))
	if err != nil {
		t.Fatalf("加载含 repos: 的配置失败：%v", err)
	}

	loc, err := repo.Load(context.Background(), cfg.Repos, nil)
	if err != nil {
		t.Fatalf("从配置建 Locator 失败：%v", err)
	}
	got, err := loc.Locate("git@github.com:acme/widgets.git")
	if err != nil {
		t.Fatalf("配置声明的 checkout 应按远端命中，却打回：%v", err)
	}
	if got.Checkout.Path != checkout {
		t.Errorf("应命中配置里的 %q，得到 %q", checkout, got.Checkout.Path)
	}
	t.Logf("配置 repos: 声明 %s，票地址 git@github.com:acme/widgets.git -> 命中", got.Checkout.Path)
}
