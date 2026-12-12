package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/server"
)

// startRoleEngine 起真引擎并接上角色两层目录（与 serve 的接线一致），返回监听地址。
func startRoleEngine(t *testing.T, repoDir, personalDir string) string {
	t.Helper()
	eng := server.NewEngine("test")
	eng.SetRoleDirs(repoDir, personalDir)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: eng.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

// unusedAddr 拿一个已释放的回环地址，用来模拟引擎没起来。
func unusedAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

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
	addr := startRoleEngine(t, filepath.Join(cwd, "roles"), filepath.Join(home, ".museloop", "roles"))

	out, code := runMuseyProc(t, bin, cwd, env, "role", "list", "--addr", addr)
	if code != 0 {
		t.Fatalf("role list 应退出 0，得到 %d：%s", code, out)
	}
	if !strings.Contains(out, "developer") {
		t.Errorf("role list 应列出 developer，得到：%s", out)
	}
	if !strings.Contains(out, "个人层") {
		t.Errorf("role list 应标出个人层，得到：%s", out)
	}

	out, code = runMuseyProc(t, bin, cwd, env, "role", "show", "developer", "--addr", addr)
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
	addr := startRoleEngine(t, filepath.Join(cwd, "roles"), filepath.Join(home, ".museloop", "roles"))

	out, code := runMuseyProc(t, bin, cwd, env, "role", "list", "--addr", addr)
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

// role list / show 走 HTTP（GET /api/v1/roles），--json 与接口返回一致；
// 角色文件不合法时给统一错误体（422），不本地另读一套（#126）。
func TestRoleCLIGoesThroughAPI(t *testing.T) {
	bin := buildMuseyBinary(t)
	home := t.TempDir()
	cwd := t.TempDir()
	writeRoleYAML(t, filepath.Join(cwd, "roles", "developer.yaml"), "prompt: 仓库层开发者\n")
	writeRoleYAML(t, filepath.Join(home, ".museloop", "roles", "developer.yaml"), "prompt: 个人层开发者\n")
	env := append(os.Environ(), "HOME="+home)

	// 引擎按同一套两层目录加载角色（与 serve 的接线一致）。
	addr := startRoleEngine(t, filepath.Join(cwd, "roles"), filepath.Join(home, ".museloop", "roles"))
	base := "http://" + addr

	out, code := runMuseyProc(t, bin, cwd, env, "role", "list", "--addr", addr, "--json")
	if code != 0 {
		t.Fatalf("role list --json 应退出 0，得到 %d：%s", code, out)
	}
	var apiList struct {
		Roles []json.RawMessage `json:"roles"`
	}
	if err := json.Unmarshal(apiGet(t, base, "/api/v1/roles"), &apiList); err != nil {
		t.Fatal(err)
	}
	var cliRoles []json.RawMessage
	if err := json.Unmarshal([]byte(out), &cliRoles); err != nil {
		t.Fatalf("role list --json 应是数组：%v\n%s", err, out)
	}
	if len(cliRoles) != len(apiList.Roles) {
		t.Fatalf("角色条数不一致：接口 %d，命令 %d", len(apiList.Roles), len(cliRoles))
	}
	for i := range cliRoles {
		samePayload(t, cliRoles[i], apiList.Roles[i])
	}

	out, code = runMuseyProc(t, bin, cwd, env, "role", "show", "developer", "--addr", addr, "--json")
	if code != 0 {
		t.Fatalf("role show --json 应退出 0，得到 %d：%s", code, out)
	}
	var one map[string]any
	if err := json.Unmarshal([]byte(out), &one); err != nil {
		t.Fatalf("role show --json 应是对象：%v\n%s", err, out)
	}
	if one["name"] != "developer" || one["layer"] != "personal" || one["prompt"] != "个人层开发者" {
		t.Fatalf("role show 应取个人层内容：%#v", one)
	}

	// 引擎没起来：统一错误体（引擎不可用），退出非 0，不悄悄本地读文件。
	deadAddr := unusedAddr(t)
	cmd := exec.Command(bin, "role", "list", "--addr", deadAddr, "--json")
	cmd.Dir, cmd.Env = cwd, env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() == 0 {
		t.Fatalf("引擎不可用时 role list --json 应非 0 退出：%v\n%s", err, stdout.String())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Next    string `json:"next"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &body); err != nil {
		t.Fatalf("引擎不可用时 stdout 应是统一错误体：%v\n%s", err, stdout.String())
	}
	if body.Error.Code == "" || body.Error.Message == "" || body.Error.Next == "" {
		t.Fatalf("错误体三段不齐：%+v（stderr=%s）", body.Error, stderr.String())
	}
}

// 角色不存在：接口没有单角色端点，命令从列表里挑；找不到给 404 统一错误体。
func TestRoleCLIShowNotFound(t *testing.T) {
	bin := buildMuseyBinary(t)
	home := t.TempDir()
	cwd := t.TempDir()
	env := append(os.Environ(), "HOME="+home)
	addr := startRoleEngine(t, filepath.Join(cwd, "roles"), filepath.Join(home, ".museloop", "roles"))

	cmd := exec.Command(bin, "role", "show", "nope", "--addr", addr, "--json")
	cmd.Dir, cmd.Env = cwd, env
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() == 0 {
		t.Fatalf("不存在的角色应非 0 退出：%v", err)
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Next    string `json:"next"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &body); err != nil {
		t.Fatalf("stdout 应是统一错误体：%v\n%s", err, stdout.String())
	}
	if body.Error.Code != "role_not_found" || !strings.Contains(body.Error.Next, "musey role list") {
		t.Fatalf("角色不存在应给 role_not_found 与下一步：%+v", body.Error)
	}
}
