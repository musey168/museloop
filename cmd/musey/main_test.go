package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/config"
	"github.com/musey168/museloop/internal/harness/codex"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/scheduler"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/tracker"
)

// holderPID 从认领持有人里解析进程号：engine:<pid> / cli:<pid> 可解析，非数字前缀不认。
func TestHolderPID(t *testing.T) {
	cases := []struct {
		in  string
		pid int
		ok  bool
	}{
		{"engine:1234", 1234, true},
		{"cli:42", 42, true},
		{"loop-test", 0, false},
		{"engine:", 0, false},
		{"engine:abc", 0, false},
	}
	for _, c := range cases {
		pid, ok := holderPID(c.in)
		if pid != c.pid || ok != c.ok {
			t.Errorf("holderPID(%q) = (%d,%v)，期望 (%d,%v)", c.in, pid, ok, c.pid, c.ok)
		}
	}
}

// processAlive：当前进程必活；一个不可能存在的 pid 判死。
func TestProcessAlive(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("当前进程应判为存活")
	}
	if processAlive(4000000) {
		t.Fatal("不存在的 pid 应判为不存活")
	}
}

// liveLeaseOnHost：带 pid 的持有人按进程判活；无 pid 的按租约是否过期判活。
func TestLiveLeaseOnHost(t *testing.T) {
	live := liveLeaseOnHost()
	past := time.Now().Add(-time.Hour)
	future := time.Now().Add(time.Hour)
	if !live("engine:"+strconv.Itoa(os.Getpid()), past) {
		t.Error("活进程持有人应判活（与租约是否过期无关）")
	}
	if live("engine:4000000", future) {
		t.Error("死进程持有人应判死（即便租约未过期）")
	}
	if !live("manual", future) {
		t.Error("无 pid 持有人、租约未过期应判活")
	}
	if live("manual", past) {
		t.Error("无 pid 持有人、租约已过期应判死")
	}
}

func TestSelectHarnessSelectsCodex(t *testing.T) {
	cfg := &config.Config{Harness: "codex", Codex: config.CodexConfig{Path: "codex"}}
	drv, err := selectHarness(cfg)
	if err != nil {
		t.Fatalf("选择 codex 应成功，得到：%v", err)
	}
	if _, ok := drv.(*codex.Driver); !ok {
		t.Fatalf("harness: codex 应选出 *codex.Driver，得到 %T", drv)
	}
}

// TestParseGitHubRepo：从各种写法的 GitHub 仓库地址解析 owner/repo，非 GitHub 一律拒绝。
func TestParseGitHubRepo(t *testing.T) {
	cases := []struct {
		in          string
		owner, repo string
		ok          bool
	}{
		{"https://github.com/musey168/museloop", "musey168", "museloop", true},
		{"https://github.com/musey168/museloop.git", "musey168", "museloop", true},
		{"git@github.com:musey168/museloop.git", "musey168", "museloop", true},
		{"github.com/musey168/museloop", "musey168", "museloop", true},
		{"https://gitlab.com/o/r", "", "", false},
		{"", "", "", false},
	}
	for _, c := range cases {
		owner, repo, ok := parseGitHubRepo(c.in)
		if ok != c.ok || owner != c.owner || repo != c.repo {
			t.Errorf("parseGitHubRepo(%q) = (%q,%q,%v)，期望 (%q,%q,%v)", c.in, owner, repo, ok, c.owner, c.repo, c.ok)
		}
	}
}

// TestGitHubReposForLoopDerivesFromRemote：没有登记项目时，也能从节点 checkout 的 git remote
// 推导出要同步的 GitHub 源（owner/repo），满足 #84「owner/repo 由仓库远端推导」。
func TestGitHubReposForLoopDerivesFromRemote(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败：%v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("remote", "add", "origin", "https://github.com/musey168/museloop")

	loc, err := repo.Load(context.Background(), []repo.Spec{{Path: dir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}

	got := githubReposForLoop(context.Background(), st, loc)
	if len(got) != 1 || got[0].Owner != "musey168" || got[0].Repo != "museloop" {
		t.Fatalf("应从 remote 推导出 1 个 GitHub 源 musey168/museloop，得到 %+v", got)
	}
}

func TestSelectHarnessRejectsUnknown(t *testing.T) {
	cfg := &config.Config{Harness: "openai"}
	drv, err := selectHarness(cfg)
	if err == nil {
		t.Fatalf("未知 harness 应拒绝启动")
	}
	if drv != nil {
		t.Fatalf("拒绝时不应返回 driver")
	}
	if !strings.Contains(err.Error(), "未知 harness") || !strings.Contains(err.Error(), "codex") {
		t.Errorf("错误应指出未知并列出可用值 codex，得到：%v", err)
	}
}

// TestBuildWritebackTargetsMultiRepo：githubReposForLoop 推导出两个 GitHub 源时，
// RepoWriters 两个仓库键都齐全，且绝不用首个源冒充单源兜底 Writers（否则会把别的仓库的票写错平台）。
func TestBuildWritebackTargetsMultiRepo(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()
	initRemote := func(dir, remote string) {
		t.Helper()
		run := func(args ...string) {
			cmd := exec.Command("git", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v 失败：%v\n%s", args, err, out)
			}
		}
		run("init", "-q")
		run("remote", "add", "origin", remote)
	}
	initRemote(dirA, "https://github.com/o/a")
	initRemote(dirB, "https://github.com/o/b")

	loc, err := repo.Load(context.Background(), []repo.Spec{{Path: dirA}, {Path: dirB}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}

	repos := githubReposForLoop(context.Background(), st, loc)
	if len(repos) != 2 {
		t.Fatalf("应从两个 remote 推导出 2 个 GitHub 源，得到 %+v", repos)
	}

	repoWriters, writers := buildWritebackTargets(repos)
	for _, key := range []string{"github.com/o/a", "github.com/o/b"} {
		if _, ok := repoWriters[key]; !ok {
			t.Errorf("RepoWriters 缺仓库键 %q，实际键集 %v", key, sortedKeys(repoWriters))
		}
	}
	if len(writers) != 0 {
		t.Errorf("多源时不应设单源兜底 Writers，实际 %v", sortedKeys(writers))
	}
}

// TestGitLabReposForLoopDerivesOnlyGitLab：GitLab 源从项目 default_repo / project_repos
// 与节点 checkout 远端推导；普通远端与 github.com 一律不误判，同一项目只留一条并带项目归属。
func TestGitLabReposForLoopDerivesOnlyGitLab(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败：%v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("remote", "add", "origin", "https://gitlab.example.com/group/alpha")
	run("remote", "add", "beta", "git@gitlab.example.com:group/beta.git")
	run("remote", "add", "plain", "https://example.com/group/plain")
	run("remote", "add", "github", "https://github.com/group/github")

	loc, err := repo.Load(context.Background(), []repo.Spec{{Path: dir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	if err := st.CreateProject(ctx, store.Project{
		ID: "p1", DefaultRepoURL: "gitlab.example.com/group/alpha",
	}); err != nil {
		t.Fatalf("建项目失败：%v", err)
	}
	if err := st.BindRepo(ctx, "p1", "https://gitlab.example.com/group/beta", dir, "default"); err != nil {
		t.Fatalf("绑定项目仓库失败：%v", err)
	}

	got := gitlabReposForLoop(ctx, st, loc, config.GitLabConfig{URL: "https://gitlab.example.com"})
	if len(got) != 2 {
		t.Fatalf("应推导出 2 个 GitLab 源（alpha、beta），得到 %+v", got)
	}
	for _, r := range got {
		if r.ProjectID != "p1" {
			t.Errorf("GitLab 源 %s 应归属项目 p1，得到 %q", r.Project, r.ProjectID)
		}
		if r.BaseURL != "https://gitlab.example.com" {
			t.Errorf("GitLab 源 %s 站点应为 https://gitlab.example.com，得到 %q", r.Project, r.BaseURL)
		}
	}
	if got[0].Project != "group/alpha" || got[1].Project != "group/beta" {
		t.Errorf("GitLab 项目应为 group/alpha、group/beta，得到 %+v", got)
	}
}

// TestGitLabReposForLoopHonorsExplicitConfig：自建站点 host 不含 gitlab 时，
// 只有 gitlab.url 主机匹配或 gitlab.project 显式指定才收；显式项目在无 checkout 时也能同步。
func TestGitLabReposForLoopHonorsExplicitConfig(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败：%v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("remote", "add", "origin", "https://code.example.com/team/proj")

	loc, err := repo.Load(context.Background(), []repo.Spec{{Path: dir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}

	if got := gitlabReposForLoop(ctx, st, loc, config.GitLabConfig{}); len(got) != 0 {
		t.Fatalf("host 不含 gitlab 且未显式配置时不应收，得到 %+v", got)
	}

	cfg := config.GitLabConfig{URL: "https://code.example.com", Project: "team/proj"}
	got := gitlabReposForLoop(ctx, st, loc, cfg)
	if len(got) != 1 || got[0].Project != "team/proj" || got[0].BaseURL != "https://code.example.com" {
		t.Fatalf("显式站点应推导出 team/proj，得到 %+v", got)
	}

	// 没有项目登记、没有 checkout 时，gitlab.project 仍能单独构成源。
	got = gitlabReposForLoop(ctx, st, nil, cfg)
	if len(got) != 1 || got[0].Project != "team/proj" {
		t.Fatalf("显式项目应在无 checkout 时也可同步，得到 %+v", got)
	}
}

// TestGitLabReposForLoopSkipsTokenForCrossHost（安全 #1）：token 只挂到 host 与 gitlab.url 精确一致的源；
// 其它 host（公共白名单 gitlab.com 或偶然含 "gitlab" 子串的 host）要么匿名、要么根本不收。
func TestGitLabReposForLoopSkipsTokenForCrossHost(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v 失败：%v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("remote", "add", "company", "https://gitlab.company.example/team/app")
	run("remote", "add", "public", "https://gitlab.com/other/proj")
	run("remote", "add", "evil", "https://mygitlab.example.net/x/y") // 仅子串含 gitlab，不应被误收

	loc, err := repo.Load(context.Background(), []repo.Spec{{Path: dir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	defer st.Close()
	ctx := context.Background()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}

	t.Setenv("COMPANY_GL_TOKEN", "company-secret")
	cfg := config.GitLabConfig{URL: "https://gitlab.company.example", TokenEnv: "COMPANY_GL_TOKEN"}
	got := gitlabReposForLoop(ctx, st, loc, cfg)

	byProject := map[string]scheduler.GitLabRepo{}
	for _, r := range got {
		byProject[r.Project] = r
	}
	if _, ok := byProject["x/y"]; ok {
		t.Fatalf("仅子串含 gitlab 的 host 不应被收为 GitLab 源，实际 %+v", got)
	}
	company, ok := byProject["team/app"]
	if !ok {
		t.Fatalf("配置站点 host 的源应被收，实际 %+v", got)
	}
	if company.Token != "company-secret" {
		t.Errorf("配置站点源应带 token，实际 %q", company.Token)
	}
	if company.TokenHost != "gitlab.company.example" {
		t.Errorf("TokenHost 应为配置站点 host，实际 %q", company.TokenHost)
	}
	public, ok := byProject["other/proj"]
	if !ok {
		t.Fatalf("公共白名单 gitlab.com 源应被收（匿名），实际 %+v", got)
	}
	if public.Token != "" {
		t.Errorf("跨 host 的公共源绝不能带公司 token，实际 %q", public.Token)
	}
}

// TestGitLabSourceFromRemoteStripsSiteSubpath（正确性 #2）：子路径部署时先剥掉站点子路径再当 project，
// 避免 /gitlab 重复。SSH 远端（不带站点子路径）原样使用；子路径后不足两段则拒收。
func TestGitLabSourceFromRemoteStripsSiteSubpath(t *testing.T) {
	cfg := config.GitLabConfig{URL: "https://h/gitlab"}
	cases := []struct {
		raw         string
		wantOK      bool
		wantProject string
	}{
		{"https://h/gitlab/group/proj", true, "group/proj"},
		{"https://h/gitlab/group/sub/proj.git", true, "group/sub/proj"},
		{"git@h:group/proj.git", true, "group/proj"}, // SSH 远端不带子路径
		{"https://h/gitlab/onlyone", false, ""},      // 剥掉子路径后只剩一段，不是有效项目
	}
	for _, c := range cases {
		r, ok := gitlabSourceFromRemote(c.raw, cfg)
		if ok != c.wantOK {
			t.Errorf("gitlabSourceFromRemote(%q) ok=%v，期望 %v", c.raw, ok, c.wantOK)
			continue
		}
		if !ok {
			continue
		}
		if r.Project != c.wantProject {
			t.Errorf("gitlabSourceFromRemote(%q) project=%q，期望 %q", c.raw, r.Project, c.wantProject)
		}
		if r.BaseURL != "https://h/gitlab" {
			t.Errorf("gitlabSourceFromRemote(%q) baseURL=%q，期望 https://h/gitlab", c.raw, r.BaseURL)
		}
	}
}

// TestBuildGitLabWritebackTargets：每个 GitLab 源按归一化 host/path 注册 RepoWriters；
// 单源才填 Writers["gitlab"] 兜底，多源绝不拿首个源冒充兜底。
func TestBuildGitLabWritebackTargets(t *testing.T) {
	single := []scheduler.GitLabRepo{{Project: "group/proj", BaseURL: "https://gitlab.example.com"}}
	repoWriters, writers := buildGitLabWritebackTargets(single)
	if _, ok := repoWriters["gitlab.example.com/group/proj"]; !ok {
		t.Errorf("单源应注册 RepoWriters[gitlab.example.com/group/proj]，实际 %v", sortedKeys(repoWriters))
	}
	if _, ok := writers["gitlab"]; !ok {
		t.Errorf("单源应填 Writers[gitlab] 兜底，实际 %v", sortedKeys(writers))
	}

	multi := []scheduler.GitLabRepo{
		{Project: "group/a", BaseURL: "https://gitlab.example.com"},
		{Project: "group/b", BaseURL: "https://gitlab.example.com"},
	}
	repoWriters, writers = buildGitLabWritebackTargets(multi)
	for _, key := range []string{"gitlab.example.com/group/a", "gitlab.example.com/group/b"} {
		if _, ok := repoWriters[key]; !ok {
			t.Errorf("多源 RepoWriters 缺键 %q，实际 %v", key, sortedKeys(repoWriters))
		}
	}
	if len(writers) != 0 {
		t.Errorf("多源时不应设单源兜底 Writers，实际 %v", sortedKeys(writers))
	}
}

// sortedKeys 返回写回器映射的键（排序后），仅用于测试报错时打印实际键集。
func sortedKeys(m map[string]tracker.Writer) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// buildMuseyBinary 把 musey 编到临时目录，供子进程测试真实 main 行为（--help 的退出码与副作用）。
func buildMuseyBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "musey")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("编译 musey 失败：%v\n%s", err, out)
	}
	return bin
}

// TestSubcommandHelpDoesNotExecute：`init --help` 打印用法、退出 0、不生成任何配置文件；
// `dispatch --help` 也退出 0（若把 --help 当工单号会去连引擎而失败），说明它没发起请求。
func TestSubcommandHelpDoesNotExecute(t *testing.T) {
	bin := buildMuseyBinary(t)
	home := t.TempDir()
	cwd := t.TempDir()
	env := append(os.Environ(), "HOME="+home)

	run := func(args ...string) (string, int) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = cwd
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			var ee *exec.ExitError
			if errors.As(err, &ee) {
				code = ee.ExitCode()
			} else {
				t.Fatalf("运行 %v 失败：%v\n%s", args, err, out)
			}
		}
		return string(out), code
	}

	out, code := run("init", "--help")
	if code != 0 {
		t.Fatalf("init --help 应退出 0，得到 %d，输出：%s", code, out)
	}
	if !strings.Contains(out, "musey init") {
		t.Errorf("init --help 应打印 init 用法，得到：%s", out)
	}
	if _, err := os.Stat(filepath.Join(home, ".museloop", "config.yaml")); !os.IsNotExist(err) {
		t.Errorf("init --help 不应生成用户层配置，stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(cwd, "museloop.yaml")); !os.IsNotExist(err) {
		t.Errorf("init --help 不应生成仓库层配置 museloop.yaml，stat err=%v", err)
	}

	out, code = run("dispatch", "--help")
	if code != 0 {
		t.Fatalf("dispatch --help 应退出 0（未连引擎），得到 %d，输出：%s", code, out)
	}
	if !strings.Contains(out, "musey dispatch") {
		t.Errorf("dispatch --help 应打印 dispatch 用法，得到：%s", out)
	}
}
