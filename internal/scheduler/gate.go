// 本文件落地 #77「命令门禁」：回合跑完后在工作区内按顺序执行票级/项目级门禁命令，
// 以真实退出码判定是否放行到待确认。判定语义参考 Sortie internal/orchestrator 的
// 验证判定与 LoopForge 的门禁清单（只读形状，Apache-2.0 §4）。
// 每条命令的 stdout / stderr / 退出码既写 run_events（工具轨迹），也作为产物快照落 artifacts 表，
// 成功与失败都留痕（#77「命令输出都写进产物快照」）。
package scheduler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"

	"github.com/musey168/museloop/internal/store"
)

// defaultGateRetryLimit 是门禁失败后默认续跑重试的次数上限；超过即标失败，绝不无限重试。
const defaultGateRetryLimit = 2

// gateOutcome 是一轮门禁命令跑完的结果；Passed 为 false 时带上第一条失败命令的详情。
type gateOutcome struct {
	Passed      bool
	FailCommand string
	FailOutput  string
	FailExit    int
}

// resolveGateCommands 取这张票要跑的门禁命令：票级 checks/gate 覆盖项目级默认。
// 票级键存在但格式不对（如写成字符串而非列表）时报错，绝不静默当没配门禁放行。
func resolveGateCommands(d store.IssueDetail, projectDefaults []string) ([]string, error) {
	if cmds, present, err := extraStringList(d.Extra, "checks"); err != nil {
		return nil, err
	} else if present {
		return cmds, nil
	}
	if cmds, present, err := extraStringList(d.Extra, "gate"); err != nil {
		return nil, err
	} else if present {
		return cmds, nil
	}
	return projectDefaults, nil
}

// extraStringList 从票的 Extra 里取一个字符串列表；present 表示键是否存在。
func extraStringList(extra map[string]any, key string) (list []string, present bool, err error) {
	raw, ok := extra[key]
	if !ok || raw == nil {
		return nil, false, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, true, fmt.Errorf("门禁命令 %s 必须是字符串列表，实际是 %T", key, raw)
	}
	out := make([]string, 0, len(items))
	for i, it := range items {
		s, ok := it.(string)
		if !ok {
			return nil, true, fmt.Errorf("门禁命令 %s 第 %d 项必须是字符串，实际是 %T", key, i+1, it)
		}
		out = append(out, s)
	}
	return out, true, nil
}

// runGates 在工作区目录内按顺序执行门禁命令，一条命令跑完就落一条运行事件 + 一条产物快照（成功与失败都留痕）。
// 事件与快照都带 run_id，归属这次运行（#91/#77）；遇到第一条失败命令即返回该命令的退出码与输出，不再跑后面的命令。
// ctx 取消时直接返回错误。
func runGates(ctx context.Context, st *store.Store, runID, issueID, wsPath string, commands []string) (gateOutcome, error) {
	for _, command := range commands {
		if err := ctx.Err(); err != nil {
			return gateOutcome{}, err
		}
		res := runGateCommand(ctx, wsPath, command)
		output := res.combined()
		// 产物快照：成功失败都落库（#77），run_id/issue_id 关联，stdout/stderr/退出码分开存。
		if _, err := st.RecordArtifact(ctx, store.Artifact{
			RunID: runID, IssueID: issueID, Kind: "gate", Command: command,
			ExitCode: res.Exit, Stdout: res.Stdout, Stderr: res.Stderr,
		}); err != nil {
			return gateOutcome{}, fmt.Errorf("落门禁产物快照失败：%w", err)
		}
		data := map[string]any{"command": command, "exit_code": res.Exit, "output": output}
		if res.Exit == 0 {
			if err := st.AppendRunEventForRun(ctx, runID, issueID, store.RunEventGatePass, "门禁通过："+command, data); err != nil {
				return gateOutcome{}, err
			}
			continue
		}
		if err := st.AppendRunEventForRun(ctx, runID, issueID, store.RunEventGateFail,
			fmt.Sprintf("门禁失败：%s（退出码 %d）", command, res.Exit), data); err != nil {
			return gateOutcome{}, err
		}
		return gateOutcome{Passed: false, FailCommand: command, FailOutput: output, FailExit: res.Exit}, nil
	}
	return gateOutcome{Passed: true}, nil
}

// gateCommandResult 是一条门禁命令的执行结果：stdout / stderr 分开保留，退出码真实。
type gateCommandResult struct {
	Stdout string
	Stderr string
	Exit   int
}

// combined 把 stdout 与 stderr 拼成给事件/重试提示词看的合并输出（顺序：先 stdout 后 stderr）。
func (r gateCommandResult) combined() string {
	switch {
	case r.Stderr == "":
		return r.Stdout
	case r.Stdout == "":
		return r.Stderr
	default:
		return r.Stdout + r.Stderr
	}
}

// runGateCommand 用真实 shell 在工作区目录执行一条命令，分别捕获 stdout / stderr 与真实退出码。
// 命令无法启动（非 ExitError）时退出码记 -1，stderr 里带上错误原文，按失败处理。
func runGateCommand(ctx context.Context, dir, command string) gateCommandResult {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil {
		return gateCommandResult{Stdout: stdout.String(), Stderr: stderr.String(), Exit: 0}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return gateCommandResult{Stdout: stdout.String(), Stderr: stderr.String(), Exit: ee.ExitCode()}
	}
	return gateCommandResult{Stdout: stdout.String(), Stderr: stderr.String() + "\n" + err.Error(), Exit: -1}
}
