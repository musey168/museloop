// @requires-live 依赖本机 git 与 sh：用真实仓库、真实存储跑「门禁通过/失败→续跑重试→上限标失败」，
// 不 mock 命令执行，全部看真实退出码。
package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

// TestResolveGateCommands：票级 checks / gate 覆盖项目级默认，格式不对要报错而不是静默放行。
func TestResolveGateCommands(t *testing.T) {
	cases := []struct {
		name       string
		extra      map[string]any
		defaults   []string
		want       []string
		wantErrSub string
	}{
		{"无票级配置用项目默认", map[string]any{}, []string{"go build ./..."}, []string{"go build ./..."}, ""},
		{"checks 覆盖默认", map[string]any{"checks": []any{"go test ./..."}}, []string{"go build ./..."}, []string{"go test ./..."}, ""},
		{"gate 覆盖默认", map[string]any{"gate": []any{"make lint"}}, []string{"go build ./..."}, []string{"make lint"}, ""},
		{"checks 优先于 gate", map[string]any{"checks": []any{"a"}, "gate": []any{"b"}}, nil, []string{"a"}, ""},
		{"checks 写成字符串要报错", map[string]any{"checks": "go test"}, nil, nil, "字符串列表"},
		{"checks 列表含非字符串要报错", map[string]any{"checks": []any{1}}, nil, nil, "第 1 项"},
	}
	for _, c := range cases {
		d := store.IssueDetail{Issue: store.Issue{Extra: c.extra}}
		got, err := resolveGateCommands(d, c.defaults)
		if c.wantErrSub != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErrSub) {
				t.Errorf("%s：期望错误含 %q，得到 %v", c.name, c.wantErrSub, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s：期望通过，得到错误 %v", c.name, err)
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s：期望 %v，得到 %v", c.name, c.want, got)
		}
	}
}

// TestBuildGateRetryPrompt：喂回 agent 的提示词必须带上失败命令、退出码与失败输出。
func TestBuildGateRetryPrompt(t *testing.T) {
	p := buildGateRetryPrompt(gateOutcome{FailCommand: "go test ./...", FailExit: 2, FailOutput: "FAIL xxx_test.go"})
	for _, want := range []string{"go test ./...", "退出码：2", "FAIL xxx_test.go"} {
		if !strings.Contains(p, want) {
			t.Errorf("重试提示词应含 %q，实际：\n%s", want, p)
		}
	}
}

// gateSetup 建真实 repo + 真实 store + 一张带 checks 的文件型票，返回 store 与「跑一次」的闭包，
// 并记录 OnTurn 被调用的回合序号（turn 从 1 起）。
func gateSetup(t *testing.T, checksYAML string, retryLimit int, onTurn func(ws string, turn int) error) (*store.Store, *int, func() (Result, error)) {
	t.Helper()
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/gate.git"
	repoDir := newRepoWithRemote(t, remote)
	tasksDir := t.TempDir()
	body := "title: 门禁票\nrepo: " + remote + "\nstate: todo\n" + checksYAML
	if err := os.WriteFile(filepath.Join(tasksDir, "77.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}

	turn := 0
	cfg := RunOneConfig{
		Store:         st,
		Locator:       loc,
		TasksDir:      tasksDir,
		WorkspaceRoot: filepath.Join(t.TempDir(), "ws"),
		Provider: workspace.CodexProvider{
			Name: "minimax", BaseURL: "https://api.minimaxi.com/v1",
			Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY",
		},
		Holder:         "test",
		LeaseTTL:       time.Minute,
		GateRetryLimit: retryLimit,
		NewDriver: func(_ string, _ int) harness.Driver {
			return &countingTurnDriver{Fake: harnesstest.New(), turn: &turn, onTurn: onTurn}
		},
	}
	return st, &turn, func() (Result, error) { return RunOne(ctx, cfg) }
}

// countingTurnDriver 数真派工里跑过的回合数并按回合序号调脚本。
// #114 起第 1 回合干活、第 2 回合是第一层自审，门禁回灌续跑从第 3 回合起。
type countingTurnDriver struct {
	*harnesstest.Fake
	turn   *int
	onTurn func(ws string, turn int) error
}

func (d *countingTurnDriver) RunTurn(ctx context.Context, th harness.Thread, p harness.RunTurnParams) (harness.TurnResult, error) {
	*d.turn++
	n := *d.turn
	d.Fake.OnTurn = func(ws string) error { return d.onTurn(ws, n) }
	return d.Fake.RunTurn(ctx, th, p)
}

// writeGateHandoff 在工作区写一份合法交接文件（真实分支名）。
func writeGateHandoff(t *testing.T, ws, remote string) error {
	t.Helper()
	branch := runGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD")
	if err := os.MkdirAll(filepath.Join(ws, ".museloop"), 0o755); err != nil {
		return err
	}
	h := `{"pr_number":77,"repo":"` + remote + `","branch":"` + branch + `"}`
	return os.WriteFile(filepath.Join(ws, ".museloop", "handoff.json"), []byte(h), 0o644)
}

func gateEvents(t *testing.T, st *store.Store, kind string) []store.RunEvent {
	t.Helper()
	events, err := st.ListRunEvents(context.Background(), "file:77")
	if err != nil {
		t.Fatalf("查运行事件失败：%v", err)
	}
	var out []store.RunEvent
	for _, e := range events {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

const gateRemote = "https://example.com/museloop/gate.git"

// TestGatePass：门禁命令真跑通过，票进入待确认，成功输出进快照。
// 回合数 = 干活 1 + 第一层自审 1（#114 起自审在主流程真跑）。
func TestGatePass(t *testing.T) {
	st, turn, run := gateSetup(t, "checks:\n  - \"echo gate-ok\"\n", 2, func(ws string, _ int) error {
		return writeGateHandoff(t, ws, gateRemote)
	})

	res, err := run()
	if err != nil {
		t.Fatalf("门禁通过应成功，得到错误：%v", err)
	}
	if *turn != 2 {
		t.Errorf("门禁一次通过应跑 2 个回合（干活 + 自审），实际 %d", *turn)
	}
	gi, err := st.GetIssue(context.Background(), "file:77")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "waiting_human" {
		t.Errorf("票应进入 waiting_human，得到 %q", gi.Status)
	}
	pass := gateEvents(t, st, store.RunEventGatePass)
	if len(pass) != 1 || !strings.Contains(pass[0].Data, "gate-ok") {
		t.Errorf("快照应有 1 条含 gate-ok 的 gate_pass，实际 %+v", pass)
	}
	t.Logf("门禁通过：状态=%s 事件=%+v 交接=%+v", gi.Status, pass, res.Handoff)
}

// TestGateFailThenRetryPass：首次门禁失败→失败输出喂回→续跑回合修好→再跑门禁通过→待确认。
func TestGateFailThenRetryPass(t *testing.T) {
	st, turn, run := gateSetup(t, "checks:\n  - \"test -f FIXED\"\n", 2, func(ws string, n int) error {
		if n >= 3 { // 第 3 回合（干活 + 自审之后，收到门禁失败反馈）把问题修好
			if err := os.WriteFile(filepath.Join(ws, "FIXED"), []byte("ok\n"), 0o644); err != nil {
				return err
			}
		}
		return writeGateHandoff(t, ws, gateRemote)
	})

	if _, err := run(); err != nil {
		t.Fatalf("重试后门禁应通过，得到错误：%v", err)
	}
	if *turn != 3 {
		t.Errorf("失败后应续跑 1 次（共 3 回合：干活 + 自审 + 修复），实际 %d", *turn)
	}
	gi, err := st.GetIssue(context.Background(), "file:77")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "waiting_human" {
		t.Errorf("重试修好后应进入 waiting_human，得到 %q", gi.Status)
	}
	if len(gateEvents(t, st, store.RunEventGateFail)) != 1 || len(gateEvents(t, st, store.RunEventGatePass)) != 1 {
		t.Errorf("快照应有 1 次失败 + 1 次通过，实际 fail=%d pass=%d",
			len(gateEvents(t, st, store.RunEventGateFail)), len(gateEvents(t, st, store.RunEventGatePass)))
	}
	t.Logf("重试通过：回合=%d 状态=%s", *turn, gi.Status)
}

// TestGateOverLimitFails：门禁一直失败，重试到上限后标 failed 并写原因；成功与失败命令的输出都进快照。
func TestGateOverLimitFails(t *testing.T) {
	st, turn, run := gateSetup(t, "checks:\n  - \"echo before-ok\"\n  - \"exit 7\"\n", 1, func(ws string, _ int) error {
		return writeGateHandoff(t, ws, gateRemote)
	})

	_, err := run()
	if err == nil || !strings.Contains(err.Error(), "门禁失败") {
		t.Fatalf("门禁超限应报「门禁失败」，得到 %v", err)
	}
	t.Logf("超限错误：%v", err)

	if *turn != 3 {
		t.Errorf("上限 1 次重试应共跑 3 回合（干活 + 自审 + 1 次回灌续跑），实际 %d", *turn)
	}
	gi, err := st.GetIssue(context.Background(), "file:77")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "failed" {
		t.Errorf("超限后票应标 failed，得到 %q", gi.Status)
	}
	pass := gateEvents(t, st, store.RunEventGatePass)
	fail := gateEvents(t, st, store.RunEventGateFail)
	if len(pass) != 2 || !strings.Contains(pass[0].Data, "before-ok") {
		t.Errorf("每轮都应记录通过命令 echo before-ok 的输出，实际 %+v", pass)
	}
	if len(fail) != 2 || !strings.Contains(fail[0].Data, `"exit_code":7`) {
		t.Errorf("每轮都应记录失败命令 exit 7 的退出码，实际 %+v", fail)
	}
	if !anyEventContains(gateEventsAll(t, st), "门禁失败") {
		t.Errorf("运行事件里应有门禁失败原因")
	}
	t.Logf("超限：状态=%s 回合=%d pass=%d fail=%d", gi.Status, *turn, len(pass), len(fail))
}

func gateEventsAll(t *testing.T, st *store.Store) []store.RunEvent {
	t.Helper()
	events, err := st.ListRunEvents(context.Background(), "file:77")
	if err != nil {
		t.Fatalf("查运行事件失败：%v", err)
	}
	return events
}
