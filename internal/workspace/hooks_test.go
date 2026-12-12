// @requires-live 依赖节点 git 与 sh：用真实子进程脚本验证四钩子契约，不用 mock。
package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeCounter 返回一个把每次执行追加一行的钩子脚本，以及计数文件路径。
func writeCounter(t *testing.T, dirName string) (script, counter string) {
	t.Helper()
	counter = filepath.Join(t.TempDir(), dirName)
	return fmt.Sprintf("echo x >> %q", counter), counter
}

func countLines(t *testing.T, path string) int {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读计数文件失败：%v", err)
	}
	return len(strings.Split(strings.TrimRight(string(body), "\n"), "\n"))
}

func parseEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读环境文件失败：%v", err)
	}
	m := map[string]string{}
	for _, line := range strings.Split(string(body), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && strings.HasPrefix(k, "MUSELOOP_") {
			m[k] = v
		}
	}
	return m
}

// ②钩子经 MUSELOOP_ 前缀环境变量拿到七个字段。
func TestHooksReceiveEnv(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	out := filepath.Join(t.TempDir(), "env.txt")

	p := Params{
		Root: t.TempDir(), IssueID: "72", Title: "四个生命周期钩子",
		RepoPath: repo, Identifier: "#72",
		RepoURL: "git@github.com:musey168/museloop.git", Attempt: 2,
		Hooks: Hooks{AfterCreate: fmt.Sprintf("env > %q", out)},
	}
	ws, err := Create(ctx, st, p)
	if err != nil {
		t.Fatalf("创建工作区失败：%v", err)
	}

	got := parseEnv(t, out)
	want := map[string]string{
		"MUSELOOP_ISSUE_ID":         "72",
		"MUSELOOP_ISSUE_IDENTIFIER": "#72",
		"MUSELOOP_ISSUE_TITLE":      "四个生命周期钩子",
		"MUSELOOP_WORKSPACE":        ws.Path,
		"MUSELOOP_ATTEMPT":          "2",
		"MUSELOOP_REPO_URL":         "git@github.com:musey168/museloop.git",
		"MUSELOOP_REPO_PATH":        repo,
	}
	t.Logf("钩子进程实际拿到的 MUSELOOP_ 变量：%v", got)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("环境变量 %s 应为 %q，得到 %q", k, v, got[k])
		}
	}
}

// ④after_create 只在目录首次新建时跑。
func TestAfterCreateOnlyOnFirstCreate(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	script, counter := writeCounter(t, "after-create")

	p := Params{
		Root: t.TempDir(), IssueID: "72", Title: "first only", RepoPath: repo,
		Hooks: Hooks{AfterCreate: script},
	}
	if _, err := Create(ctx, st, p); err != nil {
		t.Fatalf("首次创建失败：%v", err)
	}
	if n := countLines(t, counter); n != 1 {
		t.Fatalf("after_create 首次应运行 1 次，得到 %d", n)
	}
	// 同一张票再次进入：目录已存在，复用，不再跑 after_create。
	if _, err := Create(ctx, st, p); err != nil {
		t.Fatalf("复用工作区失败：%v", err)
	}
	if n := countLines(t, counter); n != 1 {
		t.Fatalf("复用时 after_create 不应再跑，累计应为 1，得到 %d", n)
	}
}

// ③after_create 失败：非零退出即中止，并回滚尚未登记的新工作区。
func TestAfterCreateFailureAbortsAndRollsBack(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	p := Params{
		Root: t.TempDir(), IssueID: "72", Title: "fail", RepoPath: repo,
		Hooks: Hooks{AfterCreate: "exit 7"},
	}
	_, err := Create(ctx, st, p)
	if err == nil {
		t.Fatal("after_create 非零退出应使 Create 返回错误")
	}
	t.Logf("after_create 失败中止，返回错误：%v", err)
	wsPath := filepath.Join(p.Root, p.IssueID)
	if _, statErr := os.Stat(wsPath); !os.IsNotExist(statErr) {
		t.Fatalf("after_create 失败后应回滚工作区目录，实际仍存在：%v", statErr)
	}
	if _, ok, _ := st.GetWorkspace(ctx, "72"); ok {
		t.Fatal("after_create 失败时不应登记工作区")
	}

	// 失败回滚后重试应从干净状态成功（分支不残留）。
	p.Hooks = Hooks{AfterCreate: "true"}
	if _, err := Create(ctx, st, p); err != nil {
		t.Fatalf("after_create 失败回滚后重试应成功：%v", err)
	}
}

// ④before_run / after_run 每次尝试都跑。
func TestRunHooksRunEveryAttempt(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	beforeScript, beforeCounter := writeCounter(t, "before-run")
	afterScript, afterCounter := writeCounter(t, "after-run")

	p := Params{Root: t.TempDir(), IssueID: "72", Title: "every", RepoPath: repo}
	if _, err := Create(ctx, st, p); err != nil {
		t.Fatalf("创建工作区失败：%v", err)
	}
	p.Hooks = Hooks{BeforeRun: beforeScript, AfterRun: afterScript}
	for i := 0; i < 3; i++ {
		if err := BeforeRun(ctx, p); err != nil {
			t.Fatalf("第 %d 次 before_run 失败：%v", i+1, err)
		}
		if err := AfterRun(ctx, p); err != nil {
			t.Fatalf("第 %d 次 after_run 失败：%v", i+1, err)
		}
	}
	if n := countLines(t, beforeCounter); n != 3 {
		t.Fatalf("before_run 每次尝试都应运行，累计应为 3，得到 %d", n)
	}
	if n := countLines(t, afterCounter); n != 3 {
		t.Fatalf("after_run 每次尝试都应运行，累计应为 3，得到 %d", n)
	}
}

// ③运行中钩子非零退出即中止本次运行。
func TestRunHookFailureAborts(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	p := Params{Root: t.TempDir(), IssueID: "72", Title: "abort", RepoPath: repo}
	if _, err := Create(ctx, st, p); err != nil {
		t.Fatalf("创建工作区失败：%v", err)
	}

	p.Hooks = Hooks{BeforeRun: "exit 3"}
	if err := BeforeRun(ctx, p); err == nil {
		t.Fatal("before_run 非零退出应返回错误（中止本次运行）")
	} else {
		t.Logf("before_run 失败中止：%v", err)
	}
	p.Hooks = Hooks{AfterRun: "exit 4"}
	if err := AfterRun(ctx, p); err == nil {
		t.Fatal("after_run 非零退出应返回错误（中止本次运行）")
	} else {
		t.Logf("after_run 失败中止：%v", err)
	}
}

// 钩子超时视为失败。
func TestRunHookTimeout(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	p := Params{Root: t.TempDir(), IssueID: "72", Title: "timeout", RepoPath: repo}
	if _, err := Create(ctx, st, p); err != nil {
		t.Fatalf("创建工作区失败：%v", err)
	}
	p.Hooks = Hooks{BeforeRun: "sleep 5", Timeout: 200 * time.Millisecond}
	if err := BeforeRun(ctx, p); err == nil {
		t.Fatal("超时的钩子应返回错误")
	}
}

// ⑤before_remove 失败就不删；成功才删。
func TestBeforeRemoveFailureKeepsDir(t *testing.T) {
	ctx := context.Background()
	repo := newRepo(t)
	st := openStore(t)
	_, marker := writeCounter(t, "before-remove-ran")

	p := Params{Root: t.TempDir(), IssueID: "72", Title: "remove", RepoPath: repo}
	ws, err := Create(ctx, st, p)
	if err != nil {
		t.Fatalf("创建工作区失败：%v", err)
	}

	p.Hooks = Hooks{BeforeRemove: fmt.Sprintf("echo x >> %q; exit 9", marker)}
	if err := Remove(ctx, p); err == nil {
		t.Fatal("before_remove 非零退出应阻止删除并返回错误")
	} else {
		t.Logf("before_remove 失败阻止删除：%v", err)
	}
	if n := countLines(t, marker); n != 1 {
		t.Fatalf("before_remove 应运行 1 次，得到 %d", n)
	}
	if _, statErr := os.Stat(filepath.Join(ws.Path, ".git")); statErr != nil {
		t.Fatalf("before_remove 失败后工作区应保留：%v", statErr)
	}

	p.Hooks = Hooks{BeforeRemove: "true"}
	if err := Remove(ctx, p); err != nil {
		t.Fatalf("before_remove 成功后删除应成功：%v", err)
	}
	if _, statErr := os.Stat(ws.Path); !os.IsNotExist(statErr) {
		t.Fatalf("before_remove 成功后工作区目录应被删除：%v", statErr)
	}
}
