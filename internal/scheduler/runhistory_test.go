// @requires-live 依赖节点 git：用真实仓库与真实存储跑派工，验证运行历史（回合 + 事件）真落库，存储不 mock。
package scheduler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

// 一次派工应留下一条运行历史（状态/线程/模型/起止），回合的文本与工具事件按 run_id 入库。
func TestRunOneRecordsRunHistory(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://example.com/museloop/history.git"
	repoDir := newRepoWithRemote(t, remote)
	tasksDir := t.TempDir()
	writeTask(t, tasksDir, "91", "运行历史", remote)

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
			d := newTurnScriptDriver(func(ws string) error {
				if err := os.WriteFile(filepath.Join(ws, "AGENT.md"), []byte("agent\n"), 0o644); err != nil {
					return err
				}
				runGit(t, ws, "add", "AGENT.md")
				runGit(t, ws, "-c", "user.email=a@b.c", "-c", "user.name=agent", "commit", "-q", "-m", "museloop: agent 提交")
				branch := runGit(t, ws, "rev-parse", "--abbrev-ref", "HEAD")
				if err := os.MkdirAll(filepath.Join(ws, ".museloop"), 0o755); err != nil {
					return err
				}
				handoff := `{"pr_number":91,"repo":"` + remote + `","branch":"` + branch + `"}`
				return os.WriteFile(filepath.Join(ws, ".museloop", "handoff.json"), []byte(handoff), 0o644)
			})
			d.Fake.Events = []harness.Event{
				{Type: harness.EventText, Text: "先看看文件"},
				{Type: harness.EventTool, Text: "commandExecution"},
				{Type: harness.EventText, Text: "写好了"},
			}
			return d
		},
	}

	res, err := RunOne(ctx, cfg)
	if err != nil {
		t.Fatalf("RunOne 失败：%v", err)
	}

	runs, err := st.ListRuns(ctx, store.RunFilter{IssueID: res.IssueID})
	if err != nil {
		t.Fatalf("列运行失败：%v", err)
	}
	// 一次派工每个回合一行 runs：干活 1 行 + 第一层自审 1 行（#110/#114）。
	if len(runs) != 2 {
		t.Fatalf("一次派工应留 2 条运行历史（干活 + 自审），得到 %d", len(runs))
	}
	var r store.Run
	for _, cand := range runs {
		if cand.TurnSeq == 1 {
			r = cand
		}
	}
	if r.ID == "" {
		t.Fatalf("应有 turn_seq=1 的干活回合运行：%+v", runs)
	}
	if r.Status != store.RunOK {
		t.Errorf("成功派工后运行状态应为 ok，得到 %q", r.Status)
	}
	if r.ThreadID == "" || r.ThreadID != res.ThreadID {
		t.Errorf("运行线程应等于回合线程 %q，得到 %q", res.ThreadID, r.ThreadID)
	}
	if r.Model != "MiniMax-M2.7-highspeed" {
		t.Errorf("运行模型应为配置模型，得到 %q", r.Model)
	}
	if r.FinishedAt == "" || r.Workspace == "" {
		t.Errorf("运行应有结束时间与工作区：%+v", r)
	}

	events, err := st.ListRunEventsByRun(ctx, r.ID, 0)
	if err != nil {
		t.Fatalf("列运行事件失败：%v", err)
	}
	var texts, tools []string
	for _, e := range events {
		switch e.Kind {
		case store.RunEventText:
			texts = append(texts, e.Message)
		case store.RunEventTool:
			tools = append(tools, e.Message)
		}
	}
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "先看看文件") || !strings.Contains(joined, "写好了") {
		t.Errorf("文本事件应含两段输出，得到 %v", texts)
	}
	if len(tools) != 1 || tools[0] != "commandExecution" {
		t.Errorf("工具事件应为一次 commandExecution，得到 %v", tools)
	}
}
