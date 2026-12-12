// @requires-live 依赖本机 git 与 sh：#77 门禁输出进产物快照。成功与失败命令的 stdout/stderr/退出码
// 都要作为 artifacts 落库（run_id/issue_id 关联），不只看 run_events。
package scheduler

import (
	"strings"
	"testing"
)

// TestGatePassArtifactRecorded：门禁通过时 stdout 作为产物快照落库，退出码 0。
// #114 起自审证据（kind=self_review）也在同一张票下，这里只核对门禁快照。
// 重试上限传 -1（未配置）＝沿用默认，与 #77 原语义一致。
func TestGatePassArtifactRecorded(t *testing.T) {
	st, _, run := gateSetup(t, "checks:\n  - \"echo stdout-ok\"\n", -1, func(ws string, _ int) error {
		return writeGateHandoff(t, ws, gateRemote)
	})
	if _, err := run(); err != nil {
		t.Fatalf("门禁通过应成功，得到：%v", err)
	}
	arts := gateArtifactsOfKind(t, st, "file:77", "gate")
	if len(arts) != 1 {
		t.Fatalf("应落 1 条成功快照，得到 %d：%+v", len(arts), arts)
	}
	a := arts[0]
	if a.Kind != "gate" || a.Command != "echo stdout-ok" || a.ExitCode != 0 || !strings.Contains(a.Stdout, "stdout-ok") {
		t.Errorf("成功快照字段不对：%+v", a)
	}
	if a.RunID == "" || a.IssueID != "file:77" {
		t.Errorf("快照应带 run_id/issue_id，得到 %+v", a)
	}
	t.Logf("门禁成功快照：%+v", a)
}

// TestGateFailArtifactRecorded：门禁失败时 stderr 与退出码作为产物快照落库。
func TestGateFailArtifactRecorded(t *testing.T) {
	st, _, run := gateSetup(t, "checks:\n  - \"echo err-line >&2; exit 5\"\n", -1, func(ws string, _ int) error {
		return writeGateHandoff(t, ws, gateRemote)
	})
	if _, err := run(); err == nil || !strings.Contains(err.Error(), "门禁失败") {
		t.Fatalf("门禁应失败，得到：%v", err)
	}
	arts := gateArtifactsOfKind(t, st, "file:77", "gate")
	if len(arts) == 0 {
		t.Fatal("失败门禁也应落产物快照")
	}
	a := arts[0]
	if a.ExitCode != 5 || !strings.Contains(a.Stderr, "err-line") {
		t.Errorf("失败快照应保留 stderr 与退出码 5：%+v", a)
	}
	t.Logf("门禁失败快照（共 %d 条，首条）：%+v", len(arts), a)
}
