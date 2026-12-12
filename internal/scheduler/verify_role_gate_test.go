// @requires-live 依赖本机 git 与 sh：#114 门禁清单的第二个来源——角色（roles/*.yaml 的 gates）。
// 角色文件是真文件、命令真跑；改角色文件即改判定依据，不用改代码。
package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/config"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
)

// writeRoleFile 在仓库层角色目录写一个真角色文件（五项内容，gates 带必需/可选）。
func writeRoleFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name+".yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// 角色门禁清单真生效：票面 role 指定的角色 gates 被真跑，必需项失败即挡住待确认。
func TestRoleGateCommandsAreEnforced(t *testing.T) {
	ctx := context.Background()
	fx := newGateFlowFixture(t, "114g", "role: developer\n",
		func(ws string, _ int) error {
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	rolesDir := filepath.Join(t.TempDir(), "roles")
	writeRoleFile(t, rolesDir, "developer", `prompt: 你是开发角色
gates:
  - name: 必须有交付说明
    commands:
      - test -f DELIVERY.md
    required: true
`)
	fx.cfg.Roles = config.RolesConfig{RepoDir: rolesDir}
	fx.cfg.GateRetryLimit = 1

	_, err := RunOne(ctx, fx.cfg)
	if err == nil || !strings.Contains(err.Error(), "门禁失败") || !strings.Contains(err.Error(), "DELIVERY.md") {
		t.Fatalf("角色必需门禁应真跑并挡住，得到 %v", err)
	}
	if len(eventsOfKind(t, fx.st, fx.issueID, store.RunEventGateFail)) == 0 {
		t.Fatal("角色门禁失败应留 gate_fail 痕迹")
	}
	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status == "waiting_human" {
		t.Fatalf("角色门禁未过不得进待确认，实际 %q", gi.Status)
	}
	t.Logf("角色门禁：状态=%s 错误=%v", gi.Status, err)
}

// 角色里 required:false 的门禁：真跑留痕但不阻断（软失败），票仍可进待确认。
func TestRoleOptionalGateDoesNotBlock(t *testing.T) {
	ctx := context.Background()
	fx := newGateFlowFixture(t, "114h", "role: developer\n",
		func(ws string, _ int) error {
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	rolesDir := filepath.Join(t.TempDir(), "roles")
	writeRoleFile(t, rolesDir, "developer", `prompt: 你是开发角色
gates:
  - name: 建议跑 lint
    commands:
      - "sh -c 'echo LINT-WARN >&2; exit 2'"
`)
	fx.cfg.Roles = config.RolesConfig{RepoDir: rolesDir}

	if _, err := RunOne(ctx, fx.cfg); err != nil {
		t.Fatalf("可选门禁失败不该阻断：%v", err)
	}
	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("可选门禁失败仍应进待确认，得到 %q", gi.Status)
	}
	// 可选命令真跑过：留下它的失败痕迹与软失败结论。
	var sawLint bool
	for _, a := range gateArtifactsOfKind(t, fx.st, fx.issueID, "gate") {
		if a.ExitCode == 2 && strings.Contains(a.Stderr, "LINT-WARN") {
			sawLint = true
		}
	}
	if !sawLint {
		t.Fatal("可选门禁也要真跑并留痕")
	}
	verdicts := eventsOfKind(t, fx.st, fx.issueID, verify.RunEventGate)
	if len(verdicts) != 1 || !strings.Contains(verdicts[0].Data, `"verdict":"soft_fail"`) {
		t.Fatalf("可选门禁失败应记 soft_fail，实际 %+v", verdicts)
	}
	t.Logf("可选门禁：状态=%s 结论=%s", gi.Status, verdicts[0].Message)
}

// 改角色文件即改判定依据：同一份产出，角色门禁从「要 5」改成「要 3」后放行，不用改代码。
func TestRoleGateChangeFlipsVerdictWithoutCodeChange(t *testing.T) {
	ctx := context.Background()
	onTurn := func(ws string, _ int) error {
		if err := os.WriteFile(filepath.Join(ws, "value.txt"), []byte("3\n"), 0o644); err != nil {
			return err
		}
		return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
	}
	rolesDir := filepath.Join(t.TempDir(), "roles")
	roleBody := func(want string) string {
		return "prompt: 你是开发角色\ngates:\n  - name: 数值校验\n    required: true\n    commands:\n      - \"sh -c 'test \\\"$(cat value.txt)\\\" = " + want + "'\"\n"
	}

	strict := newGateFlowFixture(t, "114i", "role: developer\n", onTurn)
	strict.cfg.Roles = config.RolesConfig{RepoDir: rolesDir}
	strict.cfg.GateRetryLimit = 1
	writeRoleFile(t, rolesDir, "developer", roleBody("5"))
	if _, err := RunOne(ctx, strict.cfg); err == nil {
		t.Fatal("角色要求 5、产出 3，应判失败")
	}

	loose := newGateFlowFixture(t, "114i", "role: developer\n", onTurn)
	loose.cfg.Roles = config.RolesConfig{RepoDir: rolesDir}
	writeRoleFile(t, rolesDir, "developer", roleBody("3")) // 只改角色文件
	if _, err := RunOne(ctx, loose.cfg); err != nil {
		t.Fatalf("改角色门禁后应通过：%v", err)
	}
	gi, err := loose.st.GetIssue(ctx, loose.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("改角色门禁后应进待确认，得到 %q", gi.Status)
	}
	t.Logf("改角色文件即改判定：严格 failed → 宽松 %s", gi.Status)
}

// 角色名配了但角色文件不存在：明确报错，不静默当没配门禁放行。
func TestMissingRoleGateFileFailsLoudly(t *testing.T) {
	ctx := context.Background()
	fx := newGateFlowFixture(t, "114j", "role: ghost\n",
		func(ws string, _ int) error {
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	fx.cfg.Roles = config.RolesConfig{RepoDir: filepath.Join(t.TempDir(), "roles")}

	_, err := RunOne(ctx, fx.cfg)
	if err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("角色缺失应报错点名角色名，得到 %v", err)
	}
	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status == "waiting_human" {
		t.Fatalf("角色门禁读不到不得放行，实际 %q", gi.Status)
	}
	t.Logf("角色缺失：%v（状态=%s）", err, gi.Status)
}
