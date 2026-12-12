package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 每个子命令的 --help / -h 只打印用法、退出 0、绝不执行（历史坑）：
// 引擎没起来也照样退出 0，init 不落任何文件。
func TestEverySubcommandHelpDoesNotExecute(t *testing.T) {
	bin := buildMuseyBinary(t)
	home := t.TempDir()
	cwd := t.TempDir()
	env := append(os.Environ(), "HOME="+home)

	commands := []string{
		"init", "doctor", "serve", "status", "issue", "dispatch",
		"project", "run", "inbox", "workspace", "role", "version",
	}
	for _, cmd := range commands {
		for _, flag := range []string{"--help", "-h"} {
			t.Run(cmd+" "+flag, func(t *testing.T) {
				out, code := runMuseyProc(t, bin, cwd, env, cmd, flag)
				if code != 0 {
					t.Fatalf("musey %s %s 应退出 0（未连引擎），得到 %d：%s", cmd, flag, code, out)
				}
				if !strings.Contains(out, "musey "+cmd) {
					t.Errorf("musey %s %s 应打印该命令用法：%s", cmd, flag, out)
				}
			})
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".museloop", "config.yaml")); !os.IsNotExist(err) {
		t.Errorf("--help 不应生成用户层配置：%v", err)
	}
	if _, err := os.Stat(filepath.Join(cwd, "museloop.yaml")); !os.IsNotExist(err) {
		t.Errorf("--help 不应生成仓库层配置：%v", err)
	}
}

// 二级子命令的 --help 同样只打印用法：不连引擎、不改状态。
func TestNestedSubcommandHelpDoesNotExecute(t *testing.T) {
	bin := buildMuseyBinary(t)
	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()

	cases := [][]string{
		{"issue", "list"}, {"issue", "show"}, {"issue", "add"}, {"issue", "claim"}, {"issue", "release"},
		{"project", "list"}, {"project", "show"}, {"project", "archive"},
		{"run", "list"}, {"run", "show"}, {"run", "watch"},
		{"inbox", "list"}, {"inbox", "approve"}, {"inbox", "reject"}, {"inbox", "rerun"},
		{"workspace", "list"}, {"workspace", "clean"},
		{"role", "list"}, {"role", "show"},
	}
	for _, args := range cases {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			out, code := runMuseyProc(t, bin, cwd, env, append(args, "--help")...)
			if code != 0 {
				t.Fatalf("musey %v --help 应退出 0，得到 %d：%s", args, code, out)
			}
			if !strings.Contains(out, "musey "+args[0]) {
				t.Errorf("musey %v --help 应打印用法：%s", args, out)
			}
		})
	}
}
