package workspace

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testProvider() CodexProvider {
	return CodexProvider{
		Name:    "minimax",
		BaseURL: "https://api.minimaxi.com/v1",
		Model:   "MiniMax-M2.7-highspeed",
		WireAPI: "responses",
		EnvKey:  "MINIMAX_API_KEY",
	}
}

// 私有 home 落在工作区内部，config.toml 预置 provider 与 trust_level=untrusted，且不写密钥真值。
func TestCreateCodexHomeWritesUntrustedPreset(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // 用户目录没有 auth.json，走 env 方案
	ws := t.TempDir()

	home, err := CreateCodexHome(ws, testProvider())
	if err != nil {
		t.Fatalf("CreateCodexHome 失败：%v", err)
	}
	if want := CodexHomePath(ws); home != want {
		t.Fatalf("私有 home 路径应为 %q，得到 %q", want, home)
	}
	if !strings.HasPrefix(home, ws+string(os.PathSeparator)) {
		t.Fatalf("私有 home 必须在工作区内部：ws=%q home=%q", ws, home)
	}

	cfg, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatalf("读私有 config.toml 失败：%v", err)
	}
	real, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatalf("解析工作区真实路径失败：%v", err)
	}
	for _, want := range []string{
		`model_provider = "minimax"`,
		`model = "MiniMax-M2.7-highspeed"`,
		"[sandbox_workspace_write]",
		"network_access = true",
		"[model_providers.minimax]",
		`base_url = "https://api.minimaxi.com/v1"`,
		`wire_api = "responses"`,
		`env_key = "MINIMAX_API_KEY"`,
		`[projects."` + real + `"]`,
		`trust_level = "untrusted"`,
	} {
		if !strings.Contains(string(cfg), want) {
			t.Fatalf("config.toml 缺 %q\n实际内容：\n%s", want, cfg)
		}
	}
	// 该工作区不是链接 worktree，不该出现 writable_roots。
	if strings.Contains(string(cfg), "writable_roots") {
		t.Fatalf("普通工作区不应写 writable_roots：\n%s", cfg)
	}
	// 密钥真值不允许出现（这里只写 env_key 名）。
	if strings.Contains(string(cfg), "MINIMAX_API_KEY=") {
		t.Fatalf("config.toml 不应出现密钥真值：\n%s", cfg)
	}
	// 没有 auth.json 来源时不拷入。
	if _, err := os.Stat(filepath.Join(home, "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("用户目录没有 auth.json，私有 home 不应有 auth.json（err=%v）", err)
	}
}

// 用户存在 ~/.codex/auth.json 时，拷一份进私有 home，权限 0600。
func TestCreateCodexHomeCopiesAuthWhenPresent(t *testing.T) {
	userHome := t.TempDir()
	t.Setenv("HOME", userHome)
	if err := os.MkdirAll(filepath.Join(userHome, ".codex"), 0o700); err != nil {
		t.Fatalf("建用户 .codex 失败：%v", err)
	}
	want := []byte(`{"token":"copied"}`)
	if err := os.WriteFile(filepath.Join(userHome, ".codex", "auth.json"), want, 0o600); err != nil {
		t.Fatalf("写用户 auth.json 失败：%v", err)
	}

	home, err := CreateCodexHome(t.TempDir(), testProvider())
	if err != nil {
		t.Fatalf("CreateCodexHome 失败：%v", err)
	}
	got, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("私有 home 未拷到 auth.json：%v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("auth.json 内容不符：%q", got)
	}
	fi, err := os.Stat(filepath.Join(home, "auth.json"))
	if err != nil {
		t.Fatalf("stat auth.json 失败：%v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("auth.json 权限应为 0600，得到 %o", perm)
	}
}

// 复用一个已存在的私有 home 时，不要覆盖 codex 已写过的 config.toml。
func TestCreateCodexHomeKeepsExistingConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	home := CodexHomePath(ws)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("建私有 home 失败：%v", err)
	}
	sentinel := []byte("# codex 已写过的内容\n")
	if err := os.WriteFile(filepath.Join(home, "config.toml"), sentinel, 0o600); err != nil {
		t.Fatalf("写占位 config.toml 失败：%v", err)
	}

	if _, err := CreateCodexHome(ws, testProvider()); err != nil {
		t.Fatalf("CreateCodexHome 失败：%v", err)
	}
	got, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatalf("读 config.toml 失败：%v", err)
	}
	if !bytes.Equal(got, sentinel) {
		t.Fatalf("复用时应保留原 config.toml，实际被覆盖为：\n%s", got)
	}
}

// 工作区路径为空要尽早报错（私有 home 必须落在工作区内）。
func TestCreateCodexHomeRejectsEmptyWorkspace(t *testing.T) {
	if _, err := CreateCodexHome("", testProvider()); err == nil {
		t.Fatal("空工作区路径应报错")
	}
}

// provider 字段不全要尽早报错，避免写出残缺 config.toml。
func TestCreateCodexHomeRejectsIncompleteProvider(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := CreateCodexHome(t.TempDir(), CodexProvider{Name: "minimax"}); err == nil {
		t.Fatal("provider 字段不全应报错")
	}
}

// gitDo 在 dir 里跑一条 git 命令并返回去首尾空白的输出；非零退出直接失败。
func gitDo(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败：%v（%s）", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// 链接 worktree 的 git 元数据在主仓 .git（工作区、$TMPDIR 之外），config.toml 必须把公共目录
// 与 worktree git 目录都加进 [sandbox_workspace_write].writable_roots，否则 codex 的
// workspace-write 沙箱会拒 agent 的 git add/commit（#76 真 bug）。仓库必须建在 $TMPDIR 之外，
// 因为 $TMPDIR 默认可写，放里面测不出该分支逻辑。断言：保留 workspace-write、生成该段、两者齐全。
func TestCreateCodexHomeAddsGitCommonDirWritableRoot(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("环境里没有 git，跳过")
	}

	// 用非 $TMPDIR 的临时根目录（/tmp），否则 git 目录会落进默认可写区而不触发放行逻辑。
	base, err := os.MkdirTemp("/tmp", "museloop-codexhome-")
	if err != nil {
		t.Fatalf("建非临时根目录失败：%v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	if rt, err := filepath.EvalSymlinks(os.TempDir()); err == nil {
		if rb, err := filepath.EvalSymlinks(base); err == nil && isWithin(rt, rb) {
			t.Skipf("实验根目录 %q 落在 $TMPDIR 内，无法验证放行逻辑", base)
		}
	}

	main := filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatalf("建主仓目录失败：%v", err)
	}
	gitDo(t, main, "init", "-q")
	gitDo(t, main, "config", "user.email", "test@museloop.local")
	gitDo(t, main, "config", "user.name", "museloop test")
	if err := os.WriteFile(filepath.Join(main, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("写 README 失败：%v", err)
	}
	gitDo(t, main, "add", "-A")
	gitDo(t, main, "commit", "-qm", "init")

	ws := filepath.Join(base, "ws")
	gitDo(t, main, "worktree", "add", "-q", "-b", "feat-76-test", ws)

	realWs, err := filepath.EvalSymlinks(ws)
	if err != nil {
		t.Fatalf("解析工作区真实路径失败：%v", err)
	}
	commonDir := gitDo(t, realWs, "rev-parse", "--path-format=absolute", "--git-common-dir")
	gitDir := gitDo(t, realWs, "rev-parse", "--path-format=absolute", "--git-dir")
	if isWithin(realWs, commonDir) {
		t.Fatalf("测试前提不成立：git 公共目录 %q 应落在工作区 %q 之外", commonDir, realWs)
	}
	if isWithin(realWs, gitDir) {
		t.Fatalf("测试前提不成立：worktree 的 git 目录 %q 应落在工作区 %q 之外", gitDir, realWs)
	}

	home, err := CreateCodexHome(ws, testProvider())
	if err != nil {
		t.Fatalf("CreateCodexHome 失败：%v", err)
	}
	cfg, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatalf("读 config.toml 失败：%v", err)
	}
	text := string(cfg)
	if !strings.Contains(text, `sandbox_mode = "workspace-write"`) {
		t.Fatalf("应保留 workspace-write 沙箱：\n%s", text)
	}
	if !strings.Contains(text, "[sandbox_workspace_write]") {
		t.Fatalf("链接 worktree 应生成 [sandbox_workspace_write] 段：\n%s", text)
	}
	if !strings.Contains(text, "network_access = true") {
		t.Fatalf("[sandbox_workspace_write] 段应开 network_access = true：\n%s", text)
	}
	// 链接 worktree 必须同时放行公共目录与 worktree 的 git 目录，只列其一 git commit 仍会被拒。
	wantRoot := "writable_roots = [" + tomlString(commonDir) + ", " + tomlString(gitDir) + "]"
	if !strings.Contains(text, wantRoot) {
		t.Fatalf("writable_roots 应同时指向 git 公共目录与 worktree git 目录，期望包含 %q：\n%s", wantRoot, text)
	}
}

// 非 git 工作区拿不到 git 公共目录：按「不阻断」处理，照常生成 config.toml；
// [sandbox_workspace_write] 段仍要出现并开 network_access（agent 要 push/开 PR），但不写 writable_roots。
func TestCreateCodexHomeNonGitWorkspaceStillWritesConfig(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ws := t.TempDir()
	home, err := CreateCodexHome(ws, testProvider())
	if err != nil {
		t.Fatalf("非 git 工作区不应阻断建 home：%v", err)
	}
	cfg, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatalf("读 config.toml 失败：%v", err)
	}
	if !strings.Contains(string(cfg), "[sandbox_workspace_write]") {
		t.Fatalf("非 git 工作区也应写 [sandbox_workspace_write] 段（开网）：\n%s", cfg)
	}
	if !strings.Contains(string(cfg), "network_access = true") {
		t.Fatalf("非 git 工作区也应开 network_access = true：\n%s", cfg)
	}
	if strings.Contains(string(cfg), "writable_roots") {
		t.Fatalf("非 git 工作区不应写 writable_roots：\n%s", cfg)
	}
	if !strings.Contains(string(cfg), `sandbox_mode = "workspace-write"`) {
		t.Fatalf("仍应保留 workspace-write：\n%s", cfg)
	}
}

// 仓库与工作区都在 $TMPDIR 内时（$TMPDIR 默认可写），不应生成 writable_roots：显式设置会覆盖
// codex 默认的可写集、反而让 git 提交失败（#76 实测：TMPDIR 内的 e2e 因此超时）。断言保留
// workspace-write、[sandbox_workspace_write] 段仍出现并开 network_access，但不写 writable_roots。
func TestCreateCodexHomeSkipsWritableRootsUnderTmpdir(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("环境里没有 git，跳过")
	}
	main := t.TempDir() // 落在 $TMPDIR
	gitDo(t, main, "init", "-q")
	gitDo(t, main, "config", "user.email", "test@museloop.local")
	gitDo(t, main, "config", "user.name", "museloop test")
	if err := os.WriteFile(filepath.Join(main, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("写 README 失败：%v", err)
	}
	gitDo(t, main, "add", "-A")
	gitDo(t, main, "commit", "-qm", "init")
	ws := filepath.Join(t.TempDir(), "ws")
	gitDo(t, main, "worktree", "add", "-q", "-b", "feat-tmp", ws)

	home, err := CreateCodexHome(ws, testProvider())
	if err != nil {
		t.Fatalf("CreateCodexHome 失败：%v", err)
	}
	cfg, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil {
		t.Fatalf("读 config.toml 失败：%v", err)
	}
	if strings.Contains(string(cfg), "writable_roots") {
		t.Fatalf("$TMPDIR 内的 git 目录不应写 writable_roots：\n%s", cfg)
	}
	if !strings.Contains(string(cfg), "[sandbox_workspace_write]") {
		t.Fatalf("仍应写 [sandbox_workspace_write] 段（开网）：\n%s", cfg)
	}
	if !strings.Contains(string(cfg), "network_access = true") {
		t.Fatalf("仍应开 network_access = true：\n%s", cfg)
	}
	if !strings.Contains(string(cfg), `sandbox_mode = "workspace-write"`) {
		t.Fatalf("仍应保留 workspace-write：\n%s", cfg)
	}
}

// configTOML 无论有无 writable_roots，都必须输出 [sandbox_workspace_write] 段并开 network_access；
// writable_roots 仅按需出现。直接测生成函数，覆盖两种分支。
func TestConfigTOMLAlwaysEnablesNetwork(t *testing.T) {
	provider := testProvider()
	cases := []struct {
		name          string
		writableRoots []string
		wantRoots     string
	}{
		{name: "无 writable_roots", writableRoots: nil, wantRoots: ""},
		{name: "有 writable_roots", writableRoots: []string{"/some/git/dir"}, wantRoots: `writable_roots = ["/some/git/dir"]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text := provider.configTOML("/proj/ws", tc.writableRoots)
			if !strings.Contains(text, "[sandbox_workspace_write]") {
				t.Fatalf("必须含 [sandbox_workspace_write] 段：\n%s", text)
			}
			if !strings.Contains(text, "network_access = true") {
				t.Fatalf("必须开 network_access = true：\n%s", text)
			}
			hasRoots := strings.Contains(text, "writable_roots")
			if tc.wantRoots == "" {
				if hasRoots {
					t.Fatalf("无 writable_roots 时不应出现该键：\n%s", text)
				}
				return
			}
			if !strings.Contains(text, tc.wantRoots) {
				t.Fatalf("应含 %q：\n%s", tc.wantRoots, text)
			}
		})
	}
}
