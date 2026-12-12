//go:build e2e

// e2e 共享工具：真实 codex + 真实 MiniMax 的端到端用例公用。
// 平台侧用假 gh 脚本（只伪造 GitHub 平台，不伪造模型），模型是真的。
package scheduler

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// loadMinimaxEnv 从 .secrets/minimax.env 读凭据与网关配置；缺文件或缺 key 显式 skip。
func loadMinimaxEnv(t *testing.T) map[string]string {
	t.Helper()
	path := os.Getenv("MUSELOOP_MINIMAX_ENV")
	if path == "" {
		path = "/Users/csb/code.noindex/museloop/.secrets/minimax.env"
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Skipf("缺少 MiniMax 凭据文件 %s：%v", path, err)
	}
	env := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		env[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	if env["MINIMAX_API_KEY"] == "" {
		t.Skip("凭据文件里没有 MINIMAX_API_KEY，跳过真实 e2e")
	}
	return env
}

// offTmpBase 造一个不在 $TMPDIR 内的临时根目录（workspace-write 默认放行 TMPDIR，放里面测不出沙箱 bug），
// 用例结束自动清理。若 HOME 本身落在 TMPDIR 内则跳过，避免假绿。
func offTmpBase(t *testing.T) string {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("取用户目录失败：%v", err)
	}
	parent := filepath.Join(home, ".cache", "museloop-e2e")
	if err := os.MkdirAll(parent, 0o755); err != nil {
		t.Fatalf("建实验父目录失败：%v", err)
	}
	base, err := os.MkdirTemp(parent, "run-")
	if err != nil {
		t.Fatalf("建实验根目录失败：%v", err)
	}
	if rel, rerr := filepath.Rel(os.TempDir(), base); rerr == nil && (rel == "." || !strings.HasPrefix(rel, "..")) {
		os.RemoveAll(base)
		t.Skipf("实验根目录 %q 落在 $TMPDIR 内，无法复现沙箱外 git 提交，跳过", base)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	return base
}

// writeFakeGh 造一个只伪造 GitHub 平台的假 gh：无论参数如何都打印固定 PR 链接，不伪造模型响应。
// 返回可加入 PATH 的目录。真实引擎/模型照跑，只是“GitHub 平台”由这个脚本顶替。
//
// codex 在 mac 上用 `/bin/zsh -lc` 跑命令，login shell 会经 path_helper 重置 PATH，把调用方
// 前置的目录挤到末尾，导致假 gh 被 /opt/homebrew/bin/gh（真 gh）盖过。这里再落一个临时
// ZDOTDIR/.zprofile 前置该目录——zsh login 会读 $ZDOTDIR/.zprofile，从而让假 gh 真正生效，
// 且不改用户 ~/.zprofile、不污染宿主 PATH。
func writeFakeGh(t *testing.T, prNumber int) string {
	t.Helper()
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf 'https://github.com/musey168/museloop/pull/" + fmt.Sprint(prNumber) + "\\n'\n"
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		t.Fatalf("写假 gh 脚本失败：%v", err)
	}
	zdotdir := t.TempDir()
	zprofile := "export PATH=\"" + dir + ":$PATH\"\n"
	if err := os.WriteFile(filepath.Join(zdotdir, ".zprofile"), []byte(zprofile), 0o644); err != nil {
		t.Fatalf("写临时 .zprofile 失败：%v", err)
	}
	t.Setenv("ZDOTDIR", zdotdir)
	return dir
}

// setupOffTmpRepo 建一个 off-TMPDIR 的节点 checkout，origin 指向 $TMPDIR 内的裸仓库。
// 裸仓库放 TMPDIR 是让它对 workspace-write 沙箱默认可写，agent 的 git push 才能落地；
// 而 checkout/worktree 在 off-TMPDIR，正好复现「链接 worktree 的 git 目录在沙箱外，提交需 writable_roots」。
func setupOffTmpRepo(t *testing.T) (repoDir, remote string) {
	t.Helper()
	base := offTmpBase(t)
	remote = filepath.Join(t.TempDir(), "remote.git") // TMPDIR 内，沙箱默认可写
	if out, err := exec.Command("git", "init", "--bare", "-q", remote).CombinedOutput(); err != nil {
		t.Fatalf("建裸仓库失败：%v\n%s", err, out)
	}
	repoDir = filepath.Join(base, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "init", "-q")
	runGit(t, repoDir, "config", "user.email", "e2e@example.com")
	runGit(t, repoDir, "config", "user.name", "e2e")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repoDir, "add", ".")
	runGit(t, repoDir, "commit", "-q", "-m", "init")
	runGit(t, repoDir, "remote", "add", "origin", remote)
	return repoDir, remote
}

// writeE2ETask 写一张带正文的文件型票；正文里放一个可判定的小任务，供断言 agent 真按票面产出。
func writeE2ETask(t *testing.T, dir, id, title, body, repoURL string) {
	t.Helper()
	content := fmt.Sprintf("title: %s\nbody: %s\nrepo: %s\nstate: todo\n", title, body, repoURL)
	if err := os.WriteFile(filepath.Join(dir, id+".yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
