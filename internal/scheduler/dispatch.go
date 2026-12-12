// 本文件落地 #79「手动派工与演练」：把「派一张票」抽成一个编排函数 Dispatch，
// 手动派工（musey dispatch <工单号>）与自动派工都调它，只差一个 Mode 与 DryRun 参数。
// dry-run 只读取真实配置/仓库定位产出计划，不认领、不建目录、不起进程（零副作用）。
// 派工时序参考 Sortie internal/orchestrator/dispatch.go（只读形状，Apache-2.0 §4）。
package scheduler

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/tracker/filetask"
	"github.com/musey168/museloop/internal/workspace"
)

// DispatchMode 区分这次派工是手动点还是自动捡：两者走同一套流程，只有选票方式不同。
type DispatchMode string

const (
	// DispatchManual 手动派一张指定工单（musey dispatch <工单号>）。
	DispatchManual DispatchMode = "manual"
	// DispatchAuto 自动派下一张待办文件型票（主循环与 RunOne 用）。
	DispatchAuto DispatchMode = "auto"
)

// DispatchOptions 是一次派工的输入：模式 + 目标工单（manual 必填）+ 是否只演练。
type DispatchOptions struct {
	Mode    DispatchMode
	IssueID string // manual 必填；auto 忽略
	DryRun  bool
}

// DispatchPlan 是「将要做什么」：dry-run 直接输出；真派工前也基于真实配置解析一遍。
type DispatchPlan struct {
	Mode          string   `json:"mode"`
	IssueID       string   `json:"issue_id"`
	Identifier    string   `json:"identifier"`
	Title         string   `json:"title"`
	WorkType      string   `json:"work_type"`
	RepoURL       string   `json:"repo_url"`
	RepoPath      string   `json:"repo_path"`
	WorkspacePath string   `json:"workspace_path"`
	Branch        string   `json:"branch"`
	Harness       string   `json:"harness"`
	Model         string   `json:"model"`
	GateCommands  []string `json:"gate_commands"`
	Reactions     []string `json:"reactions"`
	Steps         []string `json:"steps"`
}

// DispatchOutcome 是真实派工跑完一张票的可序列化产出摘要。
type DispatchOutcome struct {
	IssueID       string `json:"issue_id"`
	WorkspacePath string `json:"workspace_path"`
	Branch        string `json:"branch"`
	ThreadID      string `json:"thread_id"`
	PRNumber      any    `json:"pr_number"`
}

// DispatchReport 是一次派工的结果：永远带计划；真派工成功再带产出。
type DispatchReport struct {
	Mode   DispatchMode     `json:"mode"`
	DryRun bool             `json:"dry_run"`
	Plan   DispatchPlan     `json:"plan"`
	Result *DispatchOutcome `json:"result,omitempty"`

	result *Result // 内部完整产出，供 RunOne 取用，不序列化
}

// Dispatch 是手动与自动共用的唯一派工编排入口。
// dry-run：只解析计划并返回，不产生任何副作用；真派工：认领 → 跑通 → 推进到待确认。
func Dispatch(ctx context.Context, cfg RunOneConfig, opts DispatchOptions) (DispatchReport, error) {
	if err := validateRunOne(cfg); err != nil {
		return DispatchReport{}, err
	}
	if opts.Mode == DispatchManual && strings.TrimSpace(opts.IssueID) == "" {
		return DispatchReport{}, fmt.Errorf("手动派工缺少工单号")
	}
	report := DispatchReport{Mode: opts.Mode, DryRun: opts.DryRun}

	if opts.DryRun {
		d, err := peekTarget(ctx, cfg, opts)
		if err != nil {
			return report, err
		}
		report.Plan, err = planDispatch(cfg, opts.Mode, d)
		if err != nil {
			return report, err
		}
		return report, nil
	}

	// 真派工先同步文件型票，再按同一个目标票做成本、并发与认领判定。
	if err := syncFileTasks(ctx, cfg.Store, cfg.TasksDir); err != nil {
		return report, err
	}
	d, err := peekTarget(ctx, cfg, opts)
	if err != nil {
		return report, err
	}

	// 成本刹车：真派工前先过全局/项目/单票闸，超预算直接拦下（不认领、不起回合）。
	if cfg.Brake != nil {
		if reason, blocked, err := dispatchBrakedReason(ctx, cfg, d); err != nil {
			return report, err
		} else if blocked {
			return report, &BrakeBlockedError{Reason: reason}
		}
	}

	// 四层并发/资源准入：与自动主循环共用同一个 Limiter；无槽位时不认领、不起回合。
	if cfg.Limiter != nil {
		projectMax, err := projectMaxForIssue(ctx, cfg.Store, d)
		if err != nil {
			return report, err
		}
		if ok, reason := cfg.Limiter.Acquire(d.ID, slotOf(d.Issue), projectMax); !ok {
			return report, &AdmissionBlockedError{Reason: reason}
		}
		defer cfg.Limiter.Release(d.ID)
	}

	issueID, err := claimTarget(ctx, cfg, d.ID)
	if err != nil {
		return report, err
	}
	out, err := dispatchClaimed(ctx, cfg, issueID)
	if err != nil {
		return report, err
	}
	handoff, err := advanceHandoff(ctx, cfg.Store, cfg.Writers, cfg.RepoWriters, issueID, out.Workspace.Path)
	if err != nil {
		return report, err
	}
	res := Result{IssueID: issueID, Workspace: out.Workspace, ThreadID: out.ThreadID, Handoff: handoff}
	report.result = &res
	report.Result = outcomeOf(res)
	if d, derr := cfg.Store.GetIssue(ctx, res.IssueID); derr == nil {
		report.Plan, _ = planDispatch(cfg, opts.Mode, d)
	}
	return report, nil
}

// peekTarget 解析这次要派的票（不认领）：manual 取指定工单，auto 取下一张待办文件型票。
// manual 的票可能还没同步进库（如刚写好的 tasks/xx.yaml 且主循环未跳），此时直接读任务文件出计划。
func peekTarget(ctx context.Context, cfg RunOneConfig, opts DispatchOptions) (store.IssueDetail, error) {
	if opts.Mode == DispatchAuto {
		issues, err := Candidates(ctx, cfg.Store, cfg.Filter, store.IssueFilter{Source: fileSource})
		if err != nil {
			return store.IssueDetail{}, err
		}
		if len(issues) == 0 {
			return store.IssueDetail{}, fmt.Errorf("没有可做的候选票")
		}
		return cfg.Store.GetIssue(ctx, issues[0].ID)
	}

	d, err := cfg.Store.GetIssue(ctx, opts.IssueID)
	if err == nil {
		return d, nil
	}
	if !errors.Is(err, store.ErrIssueNotFound) {
		return store.IssueDetail{}, err
	}
	if tk, ok, ferr := findFileTicket(cfg.TasksDir, opts.IssueID); ferr != nil {
		return store.IssueDetail{}, ferr
	} else if ok {
		return store.IssueDetail{Issue: store.Issue{
			ID: fileSource + ":" + tk.ID, Source: fileSource, Identifier: tk.ID,
			Title: tk.Title, WorkType: tk.WorkType, RepoURL: tk.RepoURL, Status: tk.State, Extra: tk.Extra,
		}}, nil
	}
	return store.IssueDetail{}, err
}

// findFileTicket 在任务目录里按工单号（含 file: 前缀）找一张文件型票；目录不存在按未找到处理。
func findFileTicket(dir, target string) (model.Ticket, bool, error) {
	if strings.TrimSpace(dir) == "" {
		return model.Ticket{}, false, nil
	}
	if _, err := os.Stat(dir); err != nil {
		return model.Ticket{}, false, nil
	}
	tickets, err := filetask.LoadDir(dir)
	if err != nil {
		return model.Ticket{}, false, err
	}
	for _, tk := range tickets {
		if tk.ID == target || fileSource+":"+tk.ID == target {
			return tk, true, nil
		}
	}
	return model.Ticket{}, false, nil
}

// dispatchBrakedReason 判定目标票是否被成本刹车拦下：全局 > 项目 > 单票，返回首个命中原因。
func dispatchBrakedReason(ctx context.Context, cfg RunOneConfig, d store.IssueDetail) (string, bool, error) {
	if g, err := cfg.Brake.GlobalState(ctx); err != nil {
		return "", false, fmt.Errorf("全局成本刹车评估失败：%w", err)
	} else if g.Braked {
		return g.Reason, true, nil
	}
	pid := projectIDOf(d.ProjectID)
	var proj store.Project
	if pid != "" {
		p, _, err := cfg.Store.GetProject(ctx, pid)
		if err != nil && !errors.Is(err, store.ErrProjectNotFound) {
			return "", false, fmt.Errorf("读取项目 %s 预算失败：%w", pid, err)
		}
		proj = p
		if ps, err := cfg.Brake.ProjectState(ctx, p); err != nil {
			return "", false, fmt.Errorf("项目成本刹车评估失败：%w", err)
		} else if ps.Braked {
			return ps.Reason, true, nil
		}
	}
	limits, err := IssueLimitsFromExtra(d.Extra)
	if err != nil {
		return "", false, fmt.Errorf("单票预算配置有误：%w", err)
	}
	if st, err := cfg.Brake.IssueState(ctx, d.ID, limits, proj.Budget.WarnPercent); err != nil {
		return "", false, fmt.Errorf("单票成本刹车评估失败：%w", err)
	} else if st.Braked {
		return st.Reason, true, nil
	}
	return "", false, nil
}

// claimTarget 认领已解析出的目标票（manual/auto 共用）；文件票已由调用方先同步进库。
func claimTarget(ctx context.Context, cfg RunOneConfig, issueID string) (string, error) {
	if _, err := cfg.Store.ClaimIssue(ctx, issueID, cfg.Holder, cfg.LeaseTTL); err != nil {
		return "", fmt.Errorf("认领工单 %s 失败：%w", issueID, err)
	}
	return issueID, nil
}

// projectMaxForIssue 返回目标票所属 active 项目的并发上限；未归项目或项目不在册时为 0（不限）。
func projectMaxForIssue(ctx context.Context, st *store.Store, d store.IssueDetail) (int, error) {
	pid := projectIDOf(d.ProjectID)
	if pid == "" {
		return 0, nil
	}
	projects, err := st.ListActiveProjects(ctx)
	if err != nil {
		return 0, fmt.Errorf("读取项目并发上限失败：%w", err)
	}
	for _, p := range projects {
		if p.ID == pid {
			return p.MaxConcurrent, nil
		}
	}
	return 0, nil
}

// planDispatch 基于真实配置与仓库定位算出「将要做什么」：checkout、worktree、分支、harness/模型、门禁、步骤。
func planDispatch(cfg RunOneConfig, mode DispatchMode, d store.IssueDetail) (DispatchPlan, error) {
	located, err := cfg.Locator.Locate(d.RepoURL)
	if err != nil {
		return DispatchPlan{}, fmt.Errorf("工单 %s：%w", d.ID, err)
	}
	name := workspace.WorkspaceKey(firstNonEmpty(d.Identifier, d.ID))
	wsPath := filepath.Join(cfg.WorkspaceRoot, name)
	// 演练计划展示的门禁清单与真跑判定用同一份解析（票级覆盖项目级 + 角色 gates，#114）。
	required, optional, err := cfg.gateCommandLists(d)
	if err != nil {
		return DispatchPlan{}, fmt.Errorf("工单 %s 门禁配置有误：%w", d.ID, err)
	}
	gates := append(append([]string(nil), required...), optional...)
	return DispatchPlan{
		Mode:          string(mode),
		IssueID:       d.ID,
		Identifier:    d.Identifier,
		Title:         d.Title,
		WorkType:      firstNonEmpty(d.WorkType, "code"),
		RepoURL:       d.RepoURL,
		RepoPath:      located.Checkout.Path,
		WorkspacePath: wsPath,
		Branch:        workspace.BranchName(name, d.Title),
		Harness:       "codex",
		Model:         cfg.Provider.Model,
		GateCommands:  gates,
		Reactions:     enabledReactions(d.WorkType),
		Steps: []string{
			"认领工单 " + d.ID,
			"定位本机 checkout：" + located.Checkout.Path,
			"建 git worktree 与私有 CODEX_HOME：" + wsPath,
			"用 codex 起线程并跑首回合（模型 " + cfg.Provider.Model + "）",
			"跑门禁命令（若有）",
			"读交接并推进到待确认",
		},
	}, nil
}

// outcomeOf 把一次真实跑通的完整产出压成可序列化的摘要。
func outcomeOf(r Result) *DispatchOutcome {
	return &DispatchOutcome{
		IssueID:       r.IssueID,
		WorkspacePath: r.Workspace.Path,
		Branch:        r.Workspace.Branch,
		ThreadID:      r.ThreadID,
		PRNumber:      r.Handoff.PRNumber,
	}
}
