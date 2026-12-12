// @requires-live 依赖节点 git：用真实仓库与真实存储跑「认领→工作区→回合→交接→待确认」闭环，不用 mock。
package scheduler

import (
	"context"
	"fmt"
	"os"
	"os/exec"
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

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v 失败：%v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	return st
}

// newRepoWithRemote 建一个带一次提交、并配了 origin 远端的真实 checkout。
func newRepoWithRemote(t *testing.T, remote string) string {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.email", "t@example.com")
	runGit(t, dir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "commit", "-q", "-m", "init")
	runGit(t, dir, "remote", "add", "origin", remote)
	return dir
}

func writeTask(t *testing.T, dir, id, title, repoURL string) {
	t.Helper()
	body := fmt.Sprintf("title: %s\nrepo: %s\nstate: todo\n", title, repoURL)
	if err := os.WriteFile(filepath.Join(dir, id+".yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeTypedTask 写一张带交付类型的文件型票（workType 空则按 code 处理）。
func writeTypedTask(t *testing.T, dir, id, title, repoURL, workType string) {
	t.Helper()
	body := fmt.Sprintf("title: %s\nrepo: %s\nstate: todo\n", title, repoURL)
	if workType != "" {
		body += "work_type: " + workType + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, id+".yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestValidateHandoff 是交接字段校验的拦事故用例：按交付类型缺哪个字段就点名哪个。
// code 缺 PR 号判失败；research 缺结论或证据判失败；ops 缺动作/目标/回执判失败。
func TestValidateHandoff(t *testing.T) {
	cases := []struct {
		name     string
		workType string
		h        Handoff
		wantErr  string // 空表示应通过
	}{
		{"代码票齐全", "code", Handoff{PRNumber: float64(76), Repo: "git@x:o/r.git", Branch: "b"}, ""},
		{"workType 空按代码票", "", Handoff{PRNumber: 76, Repo: "r", Branch: "b"}, ""},
		{"缺 PR 号", "code", Handoff{Repo: "r", Branch: "b"}, "pr_number"},
		{"PR 号为零", "code", Handoff{PRNumber: float64(0), Repo: "r", Branch: "b"}, "pr_number"},
		{"缺仓库", "code", Handoff{PRNumber: float64(1), Branch: "b"}, "repo"},
		{"缺分支", "code", Handoff{PRNumber: float64(1), Repo: "r"}, "branch"},
		{"全缺", "code", Handoff{}, "pr_number"},
		{"调研票齐全", "research", Handoff{Summary: "结论：可行", Artifacts: []string{"docs/r.md"}}, ""},
		{"调研票缺结论", "research", Handoff{Artifacts: []string{"docs/r.md"}}, "summary"},
		{"调研票缺证据", "research", Handoff{Summary: "结论"}, "artifacts"},
		{"调研票证据全空", "research", Handoff{Summary: "结论", Artifacts: []string{"  "}}, "artifacts"},
		{"事务票齐全", "ops", Handoff{Action: "create_issue", Target: "musey168/museloop", URL: "https://github.com/musey168/museloop/issues/1"}, ""},
		{"事务票缺动作", "ops", Handoff{Target: "t", URL: "u"}, "action"},
		{"事务票缺目标", "ops", Handoff{Action: "a", URL: "u"}, "target"},
		{"事务票缺回执", "ops", Handoff{Action: "a", Target: "t"}, "url"},
		{"未知类型拒绝", "bogus", Handoff{}, "bogus"},
	}
	for _, c := range cases {
		err := validateHandoff(c.workType, c.h)
		if c.wantErr == "" {
			if err != nil {
				t.Errorf("%s：期望通过，得到错误 %v", c.name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Errorf("%s：期望错误含 %q，得到 %v", c.name, c.wantErr, err)
		}
	}
}

// setUpTicket 建一张默认（代码）文件票的跑通环境；见 setUpTicketFor。
func setUpTicket(t *testing.T, onTurn func(ws, remote string) error) (*store.Store, func() (Result, error)) {
	t.Helper()
	return setUpTicketFor(t, "76", "", onTurn)
}

// setUpTicketFor 建真实 repo + 真实 store + 一张指定交付类型的 file 票，返回 store 与
// 「跑一次」的闭包；onTurn 在回合里被调用（可写交接文件，也可故意不写）覆盖各分支。
func setUpTicketFor(t *testing.T, id, workType string, onTurn func(ws, remote string) error) (*store.Store, func() (Result, error)) {
	t.Helper()
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/e2e.git"
	repoDir := newRepoWithRemote(t, remote)
	tasksDir := t.TempDir()
	writeTypedTask(t, tasksDir, id, "任务"+id, remote, workType)

	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}

	cfg := RunOneConfig{
		Store:         st,
		Locator:       loc,
		TasksDir:      tasksDir,
		WorkspaceRoot: filepath.Join(t.TempDir(), "ws"),
		Provider: workspace.CodexProvider{
			Name: "minimax", BaseURL: "https://api.minimaxi.com/v1",
			Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY",
		},
		Holder:   "test",
		LeaseTTL: time.Minute,
		NewDriver: func(_ string, _ int) harness.Driver {
			f := harnesstest.New()
			f.OnTurn = func(ws string) error { return onTurn(ws, remote) }
			return f
		},
	}
	return st, func() (Result, error) { return RunOne(ctx, cfg) }
}

// TestRunOneHandoffMissing：agent 干了活却没写交接文件，必须当场报「反馈接不上」，
// 把票标记为失败、失败原因进运行事件，绝不静默放过。
func TestRunOneHandoffMissing(t *testing.T) {
	ctx := context.Background()
	st, run := setUpTicket(t, func(_, _ string) error {
		return nil // 故意不写 .museloop/handoff.json
	})

	_, err := run()
	if err == nil || !strings.Contains(err.Error(), "反馈接不上") {
		t.Fatalf("交接文件缺失应报「反馈接不上」，得到 err=%v", err)
	}
	t.Logf("缺文件错误信息：%v", err)

	gi, err := st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "failed" {
		t.Errorf("票应标记为 failed，得到 %q", gi.Status)
	}
	t.Logf("缺文件后票状态：%s", gi.Status)

	events, err := st.ListRunEvents(ctx, "file:76")
	if err != nil {
		t.Fatalf("查运行事件失败：%v", err)
	}
	if !anyEventContains(events, "反馈接不上") {
		t.Errorf("运行事件里应有「反馈接不上」的失败原因，得到 %+v", events)
	}
	for _, e := range events {
		t.Logf("运行事件：kind=%s message=%s", e.Kind, e.Message)
	}
}

// TestRunOneHandoffIncomplete：交接文件字段不全（漏 branch）时点名缺哪个字段，
// 同样把票标记为失败并落失败原因。
func TestRunOneHandoffIncomplete(t *testing.T) {
	ctx := context.Background()
	st, run := setUpTicket(t, func(ws, remote string) error {
		if err := os.MkdirAll(filepath.Join(ws, ".museloop"), 0o755); err != nil {
			return err
		}
		h := `{"pr_number":76,"repo":"` + remote + `"}` // 漏 branch
		return os.WriteFile(filepath.Join(ws, ".museloop", "handoff.json"), []byte(h), 0o644)
	})

	_, err := run()
	if err == nil || !strings.Contains(err.Error(), "反馈接不上") || !strings.Contains(err.Error(), "branch") {
		t.Fatalf("交接缺分支应报「反馈接不上」并点名 branch，得到 err=%v", err)
	}
	t.Logf("字段不全错误信息：%v", err)

	gi, err := st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "failed" {
		t.Errorf("票应标记为 failed，得到 %q", gi.Status)
	}
	t.Logf("字段不全后票状态：%s", gi.Status)
	events, err := st.ListRunEvents(ctx, "file:76")
	if err != nil {
		t.Fatalf("查运行事件失败：%v", err)
	}
	if !anyEventContains(events, "branch") {
		t.Errorf("运行事件里应点名缺 branch，得到 %+v", events)
	}
	for _, e := range events {
		t.Logf("运行事件：kind=%s message=%s", e.Kind, e.Message)
	}
}

func anyEventContains(events []store.RunEvent, sub string) bool {
	for _, e := range events {
		if strings.Contains(e.Message, sub) {
			return true
		}
	}
	return false
}

// TestRunOneFakeDriverClosedLoop 用假 driver 驱动一张文件型票从认领走到待确认，
// 不用真 Codex；交接字段的严格校验归 #78，这里只验证「被产出并读到」这一段接通。
func TestRunOneFakeDriverClosedLoop(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/e2e.git"
	repoDir := newRepoWithRemote(t, remote)
	tasksDir := t.TempDir()
	writeTask(t, tasksDir, "76", "实现登录", remote)

	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}

	var sawWS string
	cfg := RunOneConfig{
		Store:         st,
		Locator:       loc,
		TasksDir:      tasksDir,
		WorkspaceRoot: filepath.Join(t.TempDir(), "ws"),
		Provider: workspace.CodexProvider{
			Name: "minimax", BaseURL: "https://api.minimaxi.com/v1",
			Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY",
		},
		Holder:   "test",
		LeaseTTL: time.Minute,
		NewDriver: func(codexHome string, attempt int) harness.Driver {
			return newTurnScriptDriver(func(wsPath string) error {
				sawWS = wsPath
				if err := os.WriteFile(filepath.Join(wsPath, "AGENT.md"), []byte("agent\n"), 0o644); err != nil {
					return err
				}
				runGit(t, wsPath, "add", "AGENT.md")
				runGit(t, wsPath, "-c", "user.email=a@b.c", "-c", "user.name=agent", "commit", "-q", "-m", "museloop: agent 提交")
				branch := runGit(t, wsPath, "rev-parse", "--abbrev-ref", "HEAD")
				if err := os.MkdirAll(filepath.Join(wsPath, ".museloop"), 0o755); err != nil {
					return err
				}
				handoff := `{"pr_number":76,"repo":"` + remote + `","branch":"` + branch + `"}`
				return os.WriteFile(filepath.Join(wsPath, ".museloop", "handoff.json"), []byte(handoff), 0o644)
			})
		},
	}

	res, err := RunOne(ctx, cfg)
	if err != nil {
		t.Fatalf("RunOne 失败：%v", err)
	}

	if res.IssueID != "file:76" {
		t.Errorf("工单主键应为 file:76，得到 %q", res.IssueID)
	}
	if strings.Contains(res.Workspace.Branch, ":") || strings.Contains(res.Workspace.Branch, "/") {
		t.Errorf("分支名含非法字符：%q", res.Workspace.Branch)
	}
	if res.Workspace.Path != sawWS {
		t.Errorf("工作区路径 %q 与回合里的一致 %q 不符", res.Workspace.Path, sawWS)
	}

	// agent 的真实提交出现在该票自己的分支上。
	log := runGit(t, repoDir, "log", "--oneline", res.Workspace.Branch)
	if !strings.Contains(log, "museloop: agent 提交") {
		t.Errorf("分支 %s 上应有 agent 提交，实际 log：\n%s", res.Workspace.Branch, log)
	}

	// 交接文件被读到：PR 号 / 仓库 / 分支。
	if fmt.Sprint(res.Handoff.PRNumber) != "76" {
		t.Errorf("交接 PR 号应为 76，得到 %v", res.Handoff.PRNumber)
	}
	if res.Handoff.Repo != remote {
		t.Errorf("交接仓库应为 %q，得到 %q", remote, res.Handoff.Repo)
	}
	if res.Handoff.Branch != res.Workspace.Branch {
		t.Errorf("交交接分支 %q 应为工作区分支 %q", res.Handoff.Branch, res.Workspace.Branch)
	}

	// 票进入待确认状态。
	gi, err := st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "waiting_human" {
		t.Errorf("票状态应为 waiting_human，得到 %q", gi.Status)
	}
	t.Logf("成功路径票状态：%s 交接=%+v", gi.Status, res.Handoff)
}

// writeHandoff 在隔离工作区里写 .museloop/handoff.json。
func writeHandoff(t *testing.T, ws, content string) error {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(ws, ".museloop"), 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(ws, ".museloop", "handoff.json"), []byte(content), 0o644)
}

// TestRunOneResearchTicket 调研票交结论摘要 + 证据位置即可通过，不需要 PR，
// 派工到 waiting_human 且交付类型落为 research。
func TestRunOneResearchTicket(t *testing.T) {
	ctx := context.Background()
	st, run := setUpTicketFor(t, "101", "research", func(ws, _ string) error {
		return writeHandoff(t, ws, `{"summary":"方案 A 更省一次写放大","artifacts":["docs/research-101.md"]}`)
	})

	res, err := run()
	if err != nil {
		t.Fatalf("调研票应通过，得到错误：%v", err)
	}
	if res.Handoff.Summary == "" || len(res.Handoff.Artifacts) == 0 {
		t.Errorf("应读到结论摘要与证据位置，得到 %+v", res.Handoff)
	}
	gi, _ := st.GetIssue(ctx, "file:101")
	if gi.WorkType != "research" {
		t.Errorf("交付类型应为 research，得到 %q", gi.WorkType)
	}
	if gi.Status != "waiting_human" {
		t.Errorf("调研票应推进到 waiting_human，得到 %q", gi.Status)
	}
	t.Logf("调研票通过：类型=%s 状态=%s 交接=%+v", gi.WorkType, gi.Status, res.Handoff)
}

// TestRunOneResearchTicketEmptyConclusion 调研票结论为空判失败，错误点名 summary，票标 failed。
func TestRunOneResearchTicketEmptyConclusion(t *testing.T) {
	ctx := context.Background()
	st, run := setUpTicketFor(t, "102", "research", func(ws, _ string) error {
		return writeHandoff(t, ws, `{"summary":"  ","artifacts":["docs/research-102.md"]}`)
	})

	_, err := run()
	if err == nil || !strings.Contains(err.Error(), "反馈接不上") || !strings.Contains(err.Error(), "summary") {
		t.Fatalf("空结论应报「反馈接不上」并点名 summary，得到 err=%v", err)
	}
	gi, _ := st.GetIssue(ctx, "file:102")
	if gi.Status != "failed" {
		t.Errorf("空结论的调研票应标 failed，得到 %q", gi.Status)
	}
	t.Logf("空结论被拒：%v 状态=%s", err, gi.Status)
}

// TestRunOneOpsTicket 事务票交动作类型 + 目标 + 回执链接即可通过。
func TestRunOneOpsTicket(t *testing.T) {
	ctx := context.Background()
	st, run := setUpTicketFor(t, "103", "ops", func(ws, _ string) error {
		return writeHandoff(t, ws, `{"action":"create_issue","target":"musey168/museloop","url":"https://github.com/musey168/museloop/issues/999"}`)
	})

	res, err := run()
	if err != nil {
		t.Fatalf("事务票应通过，得到错误：%v", err)
	}
	if res.Handoff.Action == "" || res.Handoff.Target == "" || res.Handoff.URL == "" {
		t.Errorf("应读到动作/目标/回执，得到 %+v", res.Handoff)
	}
	gi, _ := st.GetIssue(ctx, "file:103")
	if gi.WorkType != "ops" {
		t.Errorf("交付类型应为 ops，得到 %q", gi.WorkType)
	}
	if gi.Status != "waiting_human" {
		t.Errorf("事务票应推进到 waiting_human，得到 %q", gi.Status)
	}
	t.Logf("事务票通过：类型=%s 状态=%s 交接=%+v", gi.WorkType, gi.Status, res.Handoff)
}

// TestRunOneCodeTicketMissingPR 代码票缺 PR 号判失败，错误明确点名 pr_number。
func TestRunOneCodeTicketMissingPR(t *testing.T) {
	ctx := context.Background()
	st, run := setUpTicketFor(t, "104", "code", func(ws, remote string) error {
		return writeHandoff(t, ws, `{"repo":"`+remote+`","branch":"feat/x"}`)
	})

	_, err := run()
	if err == nil || !strings.Contains(err.Error(), "反馈接不上") || !strings.Contains(err.Error(), "pr_number") {
		t.Fatalf("代码票缺 PR 号应报「反馈接不上」并点名 pr_number，得到 err=%v", err)
	}
	gi, _ := st.GetIssue(ctx, "file:104")
	if gi.Status != "failed" {
		t.Errorf("缺 PR 号的代码票应标 failed，得到 %q", gi.Status)
	}
	t.Logf("代码票缺 PR 被拒：%v 状态=%s", err, gi.Status)
}

// TestRunOneHandoffErrorMarksFailed：agent 明确报告失败（写 {"error":"..."}，如 push/gh 失败）时，
// 引擎必须把票标 failed 并透出 agent 给的失败原因，绝不能再把这种交接当成成功或拿票号冒充 PR 号。
func TestRunOneHandoffErrorMarksFailed(t *testing.T) {
	ctx := context.Background()
	const reason = "推送分支失败：origin 不可达"
	st, run := setUpTicketFor(t, "105", "code", func(ws, _ string) error {
		return writeHandoff(t, ws, `{"error":"`+reason+`"}`)
	})

	_, err := run()
	if err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("交接含 error 应把 agent 给的失败原因透出来，得到 err=%v", err)
	}
	if strings.Contains(err.Error(), "pr_number") {
		t.Errorf("明确失败不应再报「缺 pr_number」，应报 agent 给的失败原因，得到 err=%v", err)
	}
	gi, gerr := st.GetIssue(ctx, "file:105")
	if gerr != nil {
		t.Fatalf("查工单失败：%v", gerr)
	}
	if gi.Status != "failed" {
		t.Errorf("agent 报告失败的票应标 failed，得到 %q", gi.Status)
	}
	events, _ := st.ListRunEvents(ctx, "file:105")
	if !anyEventContains(events, reason) {
		t.Errorf("运行事件里应能看到 agent 给的失败原因，得到 %+v", events)
	}
	t.Logf("agent 明确失败：%v 状态=%s", err, gi.Status)
}
