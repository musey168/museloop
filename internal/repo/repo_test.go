// @requires-live 依赖节点 git：用真实仓库与 bare remote 验证定位，不用 mock。
package repo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func run(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v 失败：%v\n%s", name, args, err, out)
	}
}

func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run(t, dir, "git", "init", "-q")
	return dir
}

func addRemote(t *testing.T, dir, name, url string) {
	t.Helper()
	run(t, dir, "git", "remote", "add", name, url)
}

func TestNormalizeRemoteEquivalences(t *testing.T) {
	same := [][2]string{
		{"https://github.com/acme/widgets", "git@github.com:acme/widgets.git"},
		{"https://github.com/acme/widgets.git", "ssh://git@github.com/acme/widgets"},
		{"git://github.com/acme/widgets/", "https://github.com/acme/widgets.git"},
		{"https://GitHub.com/Acme/Widgets", "git@github.com:acme/widgets"},
	}
	for _, p := range same {
		if got, want := NormalizeRemote(p[0]), NormalizeRemote(p[1]); got != want {
			t.Errorf("归一化应相等：%q -> %q，%q -> %q", p[0], got, p[1], want)
		}
	}
	if NormalizeRemote("https://github.com/acme/one") == NormalizeRemote("https://github.com/acme/two") {
		t.Error("不同仓库不应归一化为同一地址")
	}
}

func TestLocateMatchesByNormalizedRemote(t *testing.T) {
	checkout := gitRepo(t)
	addRemote(t, checkout, "origin", "https://github.com/acme/widgets.git")

	loc, err := Load(context.Background(), []Spec{{Path: checkout, Name: "widgets"}}, nil)
	if err != nil {
		t.Fatalf("Load 失败：%v", err)
	}

	// 票上给的是 SSH 形式，checkout 上是 HTTPS；归一化后应命中。
	got, err := loc.Locate("git@github.com:acme/widgets.git")
	if err != nil {
		t.Fatalf("应命中，却打回：%v", err)
	}
	if got.Checkout.Path != checkout {
		t.Errorf("命中的源仓库应为 %q，得到 %q", checkout, got.Checkout.Path)
	}
	t.Logf("命中：票地址 git@github.com:acme/widgets.git -> 源仓库 %s", got.Checkout.Path)
}

func TestLocateMatchesBareRemoteClone(t *testing.T) {
	bare := filepath.Join(t.TempDir(), "widgets.git")
	run(t, "", "git", "init", "-q", "--bare", bare)
	checkout := filepath.Join(t.TempDir(), "widgets")
	run(t, "", "git", "clone", "-q", bare, checkout)

	loc, err := Load(context.Background(), []Spec{{Path: checkout}}, nil)
	if err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	got, err := loc.Locate(bare)
	if err != nil {
		t.Fatalf("按 bare remote 应命中，却打回：%v", err)
	}
	if got.Checkout.Path != checkout {
		t.Errorf("命中的源仓库应为 %q，得到 %q", checkout, got.Checkout.Path)
	}
	t.Logf("命中：bare remote %s -> 克隆 %s", bare, got.Checkout.Path)
}

func TestLocateMissReportsMissingRemote(t *testing.T) {
	checkout := gitRepo(t)
	addRemote(t, checkout, "origin", "https://github.com/acme/widgets.git")

	loc, err := Load(context.Background(), []Spec{{Path: checkout}}, nil)
	if err != nil {
		t.Fatalf("Load 失败：%v", err)
	}

	_, err = loc.Locate("https://github.com/acme/unknown")
	if err == nil {
		t.Fatal("节点上没有该仓库，应当打回")
	}
	var miss *NotLocatedError
	if !errors.As(err, &miss) {
		t.Fatalf("应返回 *NotLocatedError，得到 %T：%v", err, err)
	}
	if !strings.Contains(miss.Error(), "github.com/acme/unknown") {
		t.Errorf("报错应写明缺的远端地址，得到：%s", miss.Error())
	}
	t.Logf("打回：%s", miss.Error())
}

func TestLocateMultipleCheckoutsPicksFirstByConfigOrder(t *testing.T) {
	first := gitRepo(t)
	addRemote(t, first, "origin", "https://github.com/acme/widgets.git")
	second := gitRepo(t)
	addRemote(t, second, "origin", "git@github.com:acme/widgets.git")

	loc, err := Load(context.Background(), []Spec{{Path: first}, {Path: second}}, nil)
	if err != nil {
		t.Fatalf("Load 失败：%v", err)
	}
	got, err := loc.Locate("https://github.com/acme/widgets")
	if err != nil {
		t.Fatalf("应命中，却打回：%v", err)
	}
	if got.Checkout.Path != first {
		t.Errorf("同仓多 checkout 应取配置顺序第一个 %q，得到 %q", first, got.Checkout.Path)
	}
	t.Logf("同仓多 checkout：取配置第一个 %s（另一个 %s 未取）", got.Checkout.Path, second)
}

func TestProjectReverseLookupAndConflict(t *testing.T) {
	checkout := gitRepo(t)
	addRemote(t, checkout, "origin", "https://github.com/acme/widgets.git")

	loc, err := Load(context.Background(), []Spec{{Path: checkout}}, []ProjectBinding{
		{ProjectID: "proj-a", Paths: []string{checkout}},
		{ProjectID: "proj-b", Paths: []string{checkout}},
	})
	if err != nil {
		t.Fatalf("Load 失败：%v", err)
	}

	got, err := loc.Locate("https://github.com/acme/widgets")
	if err != nil {
		t.Fatalf("应命中，却打回：%v", err)
	}
	if got.ProjectID != "proj-a" {
		t.Errorf("同一 checkout 冲突应按项目注册顺序取第一个 proj-a，得到 %q", got.ProjectID)
	}
	if pid, ok := loc.ProjectFor(checkout); !ok || pid != "proj-a" {
		t.Errorf("反查项目应为 proj-a，得到 %q ok=%v", pid, ok)
	}
	if len(loc.Warnings()) == 0 || !strings.Contains(strings.Join(loc.Warnings(), "\n"), "proj-b") {
		t.Errorf("冲突应告警并提到被忽略的 proj-b，得到：%v", loc.Warnings())
	}
	t.Logf("冲突取第一个项目 %s；告警：%v", got.ProjectID, loc.Warnings())
}

func TestProjectUnregisteredStillLocates(t *testing.T) {
	checkout := gitRepo(t)
	addRemote(t, checkout, "origin", "https://github.com/acme/widgets.git")

	// 项目实体（#175）尚未实现：没有项目绑定，定位照常。
	loc, err := Load(context.Background(), []Spec{{Path: checkout}}, nil)
	if err != nil {
		t.Fatalf("无项目绑定不应拒绝启动：%v", err)
	}
	got, err := loc.Locate("https://github.com/acme/widgets")
	if err != nil {
		t.Fatalf("应命中，却打回：%v", err)
	}
	if got.ProjectID != "" {
		t.Errorf("项目未注册时 ProjectID 应为空，得到 %q", got.ProjectID)
	}
	if _, ok := loc.ProjectFor(checkout); ok {
		t.Error("项目未注册时反查应 ok=false")
	}
	t.Logf("项目未注册：仍定位到 %s，ProjectID 为空", got.Checkout.Path)
}

func TestLoadRejectsNonGitCheckout(t *testing.T) {
	dir := t.TempDir() // 不是 git 仓库
	if err := os.MkdirAll(filepath.Join(dir, "notrepo"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Load(context.Background(), []Spec{{Path: filepath.Join(dir, "notrepo")}}, nil)
	if err == nil {
		t.Fatal("配置指向非 git 目录应报错，不能静默")
	}
	t.Logf("配置错误：%v", err)
}

// NormalizeRemoteKeepPort 保留端口、其余口径与 NormalizeRemote 一致；普通归一化会丢端口。
func TestNormalizeRemoteKeepPort(t *testing.T) {
	cases := []struct {
		raw      string
		keepPort string
		noPort   string
	}{
		{"http://gitlab.example.com:8080/group/proj.git", "gitlab.example.com:8080/group/proj", "gitlab.example.com/group/proj"},
		{"https://GitLab.com/Group/Proj/", "gitlab.com/group/proj", "gitlab.com/group/proj"},
		{"git@host:group/proj.git", "host/group/proj", "host/group/proj"}, // scp 无端口，两者一致
	}
	for _, c := range cases {
		if got := NormalizeRemoteKeepPort(c.raw); got != c.keepPort {
			t.Errorf("NormalizeRemoteKeepPort(%q) = %q，期望 %q", c.raw, got, c.keepPort)
		}
		if got := NormalizeRemote(c.raw); got != c.noPort {
			t.Errorf("NormalizeRemote(%q) = %q，期望 %q", c.raw, got, c.noPort)
		}
	}
	// 同 host 不同端口：普通归一化撞键，保留端口归一化不撞。
	a := "http://gitlab.local:8080/g/p"
	b := "http://gitlab.local:9090/g/p"
	if NormalizeRemote(a) != NormalizeRemote(b) {
		t.Fatal("前提：NormalizeRemote 应丢端口而撞键")
	}
	if NormalizeRemoteKeepPort(a) == NormalizeRemoteKeepPort(b) {
		t.Fatal("NormalizeRemoteKeepPort 应保留端口而区分两实例")
	}
}
