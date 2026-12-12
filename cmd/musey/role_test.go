package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runMuseyProc 起真实子进程跑 musey，返回合并输出与退出码（与 --help 测试同样的真跑方式）。
func runMuseyProc(t *testing.T, bin, dir string, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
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

func writeRoleYAML(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// 验收①：仓库层与个人层同名角色，CLI 列出时生效个人层且能看出层级；show 显示个人层内容。
func TestRoleCLIShowsPersonalLayerOverride(t *testing.T) {
	bin := buildMuseyBinary(t)
	home := t.TempDir()
	cwd := t.TempDir()
	writeRoleYAML(t, filepath.Join(cwd, "roles", "developer.yaml"), "prompt: 仓库层开发者\n")
	writeRoleYAML(t, filepath.Join(home, ".museloop", "roles", "developer.yaml"), "prompt: 个人层开发者\n")
	env := append(os.Environ(), "HOME="+home)

	out, code := runMuseyProc(t, bin, cwd, env, "role", "list")
	if code != 0 {
		t.Fatalf("role list 应退出 0，得到 %d：%s", code, out)
	}
	if !strings.Contains(out, "developer") {
		t.Errorf("role list 应列出 developer，得到：%s", out)
	}
	if !strings.Contains(out, "个人层") {
		t.Errorf("role list 应标出个人层，得到：%s", out)
	}

	out, code = runMuseyProc(t, bin, cwd, env, "role", "show", "developer")
	if code != 0 {
		t.Fatalf("role show 应退出 0，得到 %d：%s", code, out)
	}
	if !strings.Contains(out, "个人层开发者") {
		t.Errorf("role show 应显示个人层内容，得到：%s", out)
	}
	if !strings.Contains(out, "个人层") {
		t.Errorf("role show 应标出来源层级，得到：%s", out)
	}
}

// 验收③：skills 字段经 CLI 加载被拒，错误说明该字段由 codex 自己管。
func TestRoleCLIRejectsSkills(t *testing.T) {
	bin := buildMuseyBinary(t)
	home := t.TempDir()
	cwd := t.TempDir()
	writeRoleYAML(t, filepath.Join(cwd, "roles", "bad.yaml"), "prompt: x\nskills:\n  - tdd\n")
	env := append(os.Environ(), "HOME="+home)

	out, code := runMuseyProc(t, bin, cwd, env, "role", "list")
	if code == 0 {
		t.Fatalf("含 skills 字段应加载失败并非 0 退出，得到 0：%s", out)
	}
	if !strings.Contains(out, "由 codex 自己管") {
		t.Errorf("错误信息应说明该字段由 codex 自己管，得到：%s", out)
	}
}

// role 子命令的 --help 只打印用法、退出 0、不执行（历史坑：子命令 --help 会直接执行）。
func TestRoleHelpDoesNotExecute(t *testing.T) {
	bin := buildMuseyBinary(t)
	home := t.TempDir()
	cwd := t.TempDir()
	env := append(os.Environ(), "HOME="+home)

	for _, args := range [][]string{{"role", "--help"}, {"role", "list", "--help"}} {
		out, code := runMuseyProc(t, bin, cwd, env, args...)
		if code != 0 {
			t.Fatalf("%v 应退出 0，得到 %d：%s", args, code, out)
		}
		if !strings.Contains(out, "musey role") {
			t.Errorf("%v 应打印 role 用法，得到：%s", args, out)
		}
	}
}
