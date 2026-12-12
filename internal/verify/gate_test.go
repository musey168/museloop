package verify

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// scriptedRunner 按调用轮次返回脚本化的门禁结果（真命令执行在调度侧的真 sh 上验证）。
type scriptedRunner struct {
	rounds []GateResult
	calls  []gateCall
	err    error
}

type gateCall struct {
	runID    string
	commands []string
}

func (r *scriptedRunner) Run(_ context.Context, _, runID, _ string, cmds []string) (GateResult, error) {
	r.calls = append(r.calls, gateCall{runID: runID, commands: append([]string(nil), cmds...)})
	if r.err != nil {
		return GateResult{}, r.err
	}
	idx := len(r.calls) - 1
	if idx >= len(r.rounds) {
		idx = len(r.rounds) - 1
	}
	return r.rounds[idx], nil
}

// scriptedRetrier 记录回灌提示词，模拟续跑后的新回合运行 ID。
type scriptedRetrier struct {
	prompts []string
	runIDs  []string
	err     error
}

func (r *scriptedRetrier) RetryAfterGate(_ context.Context, prompt string) (string, error) {
	r.prompts = append(r.prompts, prompt)
	if r.err != nil {
		return "", r.err
	}
	if len(r.runIDs) == 0 {
		return "run-retry", nil
	}
	idx := len(r.prompts) - 1
	if idx >= len(r.runIDs) {
		idx = len(r.runIDs) - 1
	}
	return r.runIDs[idx], nil
}

func failResult(command string, exit int, output string) GateResult {
	return GateResult{Passed: false, FailCommand: command, FailExit: exit, FailOutput: output}
}

// 两条命令一成一败：退出码说了算，判 fail 且阻断；失败命令与原始输出都要透出。
func TestGateHardFailBlocksAndKeepsRawOutput(t *testing.T) {
	runner := &scriptedRunner{rounds: []GateResult{failResult("go test ./...", 7, "FAIL x_test.go:12: 断言不成立")}}
	g := &Gate{Runner: runner, Commands: []string{"echo ok", "go test ./..."}}
	res, err := g.Verify(context.Background(), Input{IssueID: "file:1", RunID: "run-1", WorkspacePath: "/ws"})
	if err != nil {
		t.Fatalf("门禁失败不应让本层报错：%v", err)
	}
	if res.Layer != LayerGate || res.Verdict != VerdictFail || !res.Blocking {
		t.Fatalf("门禁硬失败应 fail 且阻断，得到 %+v", res)
	}
	for _, want := range []string{"go test ./...", "7", "FAIL x_test.go:12: 断言不成立"} {
		if !strings.Contains(res.Message, want) {
			t.Fatalf("结论应含失败命令/退出码/原始输出 %q，实际：%s", want, res.Message)
		}
	}
	if len(runner.calls) != 1 || len(runner.calls[0].commands) != 2 {
		t.Fatalf("应把两条命令按序交给执行器真跑，实际 %+v", runner.calls)
	}
}

// 全部命令退出码 0：判 pass、不阻断。
func TestGatePassWhenAllCommandsSucceed(t *testing.T) {
	runner := &scriptedRunner{rounds: []GateResult{{Passed: true}}}
	g := &Gate{Runner: runner, Commands: []string{"echo a", "echo b"}}
	res, err := g.Verify(context.Background(), Input{IssueID: "file:1", RunID: "run-1"})
	if err != nil || res.Verdict != VerdictPass || res.Blocking {
		t.Fatalf("全通过应 pass 不阻断，得到 %+v err=%v", res, err)
	}
}

// 失败回灌：喂回 agent 的必须是命令原始输出（看得出哪条命令、哪一行挂了），
// 续跑后重跑门禁通过则判 pass；证据/事件挂在续跑回合的新运行上。
func TestGateFeedsRawOutputBackAndPassesAfterRetry(t *testing.T) {
	const raw = "FAIL user_test.go:88: want 5 got 3"
	runner := &scriptedRunner{rounds: []GateResult{failResult("go test ./...", 1, raw), {Passed: true}}}
	retrier := &scriptedRetrier{runIDs: []string{"run-2"}}
	rec := &fakeRecorder{}
	g := &Gate{Runner: runner, Retry: retrier, RetryLimit: 2, Evidence: rec, Commands: []string{"go test ./..."}}

	res, err := g.Verify(context.Background(), Input{IssueID: "file:1", RunID: "run-1"})
	if err != nil {
		t.Fatalf("重试后通过不应报错：%v", err)
	}
	if res.Verdict != VerdictPass {
		t.Fatalf("续跑修好后应判 pass，得到 %s（%s）", res.Verdict, res.Message)
	}
	if len(retrier.prompts) != 1 {
		t.Fatalf("应回灌一次，实际 %d 次", len(retrier.prompts))
	}
	for _, want := range []string{"go test ./...", raw} {
		if !strings.Contains(retrier.prompts[0], want) {
			t.Fatalf("回灌提示词应原样含 %q，实际：\n%s", want, retrier.prompts[0])
		}
	}
	if len(runner.calls) != 2 || runner.calls[1].runID != "run-2" {
		t.Fatalf("重跑门禁应挂在续跑回合的新运行上，实际 %+v", runner.calls)
	}
	if res.RunID != "run-2" {
		t.Fatalf("结论应归属最新回合运行 run-2，得到 %q", res.RunID)
	}
	if rec.artifact == nil || !strings.Contains(rec.artifact.Stdout, raw) {
		t.Fatalf("回灌原文应作为证据落库，实际 %+v", rec.artifact)
	}
}

// 重试到上限仍失败：判 fail 且阻断，绝不无限重试。
func TestGateStopsAtRetryLimit(t *testing.T) {
	runner := &scriptedRunner{rounds: []GateResult{failResult("exit 7", 7, "boom")}}
	retrier := &scriptedRetrier{}
	g := &Gate{Runner: runner, Retry: retrier, RetryLimit: 2, Commands: []string{"exit 7"}}
	res, err := g.Verify(context.Background(), Input{IssueID: "file:1", RunID: "run-1"})
	if err != nil {
		t.Fatalf("超限应如实判 fail 而不是报错：%v", err)
	}
	if res.Verdict != VerdictFail || !res.Blocking {
		t.Fatalf("超限应 fail 且阻断，得到 %+v", res)
	}
	if len(retrier.prompts) != 2 || len(runner.calls) != 3 {
		t.Fatalf("上限 2 次应回灌 2 次、跑 3 轮门禁，实际回灌 %d 轮次 %d", len(retrier.prompts), len(runner.calls))
	}
	if !strings.Contains(res.Message, "重试") {
		t.Fatalf("超限结论应写明已重试，实际：%s", res.Message)
	}
}

// 没有配门禁命令：本层不臆造判定，明确 pass 并写明未配置（不是静默跳过）。
func TestGateWithoutCommandsPassesWithReason(t *testing.T) {
	runner := &scriptedRunner{}
	g := &Gate{Runner: runner}
	res, err := g.Verify(context.Background(), Input{IssueID: "file:1", RunID: "run-1"})
	if err != nil || res.Verdict != VerdictPass {
		t.Fatalf("未配命令应 pass，得到 %+v err=%v", res, err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("未配命令不该起进程，实际 %+v", runner.calls)
	}
	if !strings.Contains(res.Message, "未配置") {
		t.Fatalf("应写明未配置门禁命令，实际：%s", res.Message)
	}
}

// 角色里 required:false 的门禁：真跑、留痕，但失败不阻断（软失败）。
func TestGateOptionalCommandsDoNotBlock(t *testing.T) {
	runner := &scriptedRunner{rounds: []GateResult{{Passed: true}, failResult("make lint", 2, "lint 警告")}}
	g := &Gate{Runner: runner, Commands: []string{"go build ./..."}, OptionalCommands: []string{"make lint"}}
	res, err := g.Verify(context.Background(), Input{IssueID: "file:1", RunID: "run-1"})
	if err != nil {
		t.Fatalf("可选门禁失败不应报错：%v", err)
	}
	if res.Verdict != VerdictSoftFail || res.Blocking {
		t.Fatalf("可选门禁失败应软失败不阻断，得到 %+v", res)
	}
	if len(runner.calls) != 2 || runner.calls[1].commands[0] != "make lint" {
		t.Fatalf("可选命令也要真跑，实际 %+v", runner.calls)
	}
}

// 执行器本身出错（不是命令退出码非 0）：如实上抛，绝不把它吞成通过。
func TestGateRunnerErrorPropagates(t *testing.T) {
	runner := &scriptedRunner{err: errors.New("落门禁产物快照失败")}
	g := &Gate{Runner: runner, Commands: []string{"echo ok"}}
	if _, err := g.Verify(context.Background(), Input{IssueID: "file:1", RunID: "run-1"}); err == nil {
		t.Fatal("执行器出错应上抛，不能当成通过")
	}
}
