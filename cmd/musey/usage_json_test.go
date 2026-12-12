package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// --json 下连参数错也要能被脚本解析：stdout 给统一错误体（bad_request / 中文说明 / 下一步），
// 退出码非 0，不混进人读文案。
func TestCLIJSONUsageErrorsAreParseable(t *testing.T) {
	bin := buildMuseyBinary(t)
	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()

	cases := [][]string{
		{"issue", "show"},                // 缺工单号
		{"issue", "add"},                 // 缺标题
		{"issue", "list", "--bogus"},     // 未知参数
		{"issue", "show", "a", "b"},      // 多余参数
		{"dispatch"},                     // 缺工单号
		{"project", "show"},              // 缺标识
		{"run", "show"},                  // 缺运行 ID
		{"run", "list", "--bogus"},       // 未知参数
		{"workspace", "list", "--bogus"}, // 未知参数
		{"role", "show"},                 // 缺角色名
		{"role", "list", "--bogus"},      // 未知参数
		{"status", "--bogus"},            // 未知参数
		{"inbox", "rerun"},               // 缺条目 ID
		{"inbox", "approve"},             // 缺条目 ID
		{"issue", "nope"},                // 未知子命令
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := exec.Command(bin, append(args, "--json")...)
			cmd.Dir, cmd.Env = cwd, env
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			err := cmd.Run()
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() == 0 {
				t.Fatalf("参数错应非 0 退出：%v\n%s", err, stdout.String())
			}
			var body struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
					Next    string `json:"next"`
				} `json:"error"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &body); err != nil {
				t.Fatalf("--json 参数错时 stdout 应是统一错误体：%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
			}
			if body.Error.Code == "" || body.Error.Message == "" || body.Error.Next == "" {
				t.Fatalf("错误体三段不齐：%+v", body.Error)
			}
			if !strings.Contains(body.Error.Next, "musey") {
				t.Errorf("下一步应给可照做的命令：%q", body.Error.Next)
			}
		})
	}
}
