// @requires-live 依赖本机 git 与 sh：#114 第三层命令门禁的四条验收，用真实仓库、真实 SQLite、
// 真实命令退出码跑通派工主流程。模型侧用假 driver 脚本化回合（门禁是引擎状态机，与模型无关）；
// 真 codex + 真 MiniMax 的端到端见 gate_e2e_test.go。
package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
	"github.com/musey168/museloop/internal/workspace"
	"gopkg.in/yaml.v3"
)

// indentYAML 给每行加缩进，便于把命令清单嵌进票面 YAML 的 checks: 段。
func indentYAML(body, pad string) string {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	for i, l := range lines {
		lines[i] = pad + l
	}
	return strings.Join(lines, "\n") + "\n"
}

// gateFlowFixture 是一套真环境：真 checkout + 真 SQLite + 一张文件票，命令清单由 cfg 注入。
type gateFlowFixture struct {
	st       *store.Store
	cfg      RunOneConfig
	tasksDir string
	repoDir  string
	issueID  string
	turns    *int
	prompts  *[]string
}

// newGateFlowFixture 建环境；ticketExtra 是票面 YAML 追加段（如 checks:），onTurn 按回合序号干活。
func newGateFlowFixture(t *testing.T, id, ticketExtra string, onTurn func(ws string, turn int) error) *gateFlowFixture {
	t.Helper()
	ctx := context.Background()
	st := openStore(t)
	remote := "https://example.com/museloop/gateflow.git"
	repoDir := newRepoWithRemote(t, remote)
	tasksDir := t.TempDir()
	body := "title: 门禁票" + id + "\nrepo: " + remote + "\nstate: todo\n" + ticketExtra
	if err := os.WriteFile(filepath.Join(tasksDir, id+".yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	rec := &turnRecorder{}
	cfg := RunOneConfig{
		Store:         st,
		Locator:       loc,
		TasksDir:      tasksDir,
		WorkspaceRoot: filepath.Join(t.TempDir(), "ws"),
		Provider: workspace.CodexProvider{
			Name: "minimax", BaseURL: "https://api.minimaxi.com/v1",
			Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY",
		},
		Holder:   "gate-flow",
		LeaseTTL: time.Minute,
		NewDriver: func(string, int) harness.Driver {
			return &recordingDriver{Fake: harnesstest.New(), rec: rec, onTurn: onTurn}
		},
	}
	return &gateFlowFixture{
		st: st, cfg: cfg, tasksDir: tasksDir, repoDir: repoDir,
		issueID: "file:" + id, turns: &rec.turns, prompts: &rec.prompts,
	}
}

// turnRecorder 记录真派工里每个回合的序号与提示词（提示词就是 agent 真读到的内容）。
type turnRecorder struct {
	turns   int
	prompts []string
}

// recordingDriver 在假 driver 外面记下每回合的提示词，再按回合序号调用干活脚本。
// 只包 RunTurn，其余行为原样透传（不改变 driver 契约）。
type recordingDriver struct {
	*harnesstest.Fake
	rec    *turnRecorder
	onTurn func(ws string, turn int) error
}

func (d *recordingDriver) RunTurn(ctx context.Context, th harness.Thread, p harness.RunTurnParams) (harness.TurnResult, error) {
	d.rec.turns++
	d.rec.prompts = append(d.rec.prompts, p.Prompt)
	turn := d.rec.turns
	d.Fake.OnTurn = func(ws string) error { return d.onTurn(ws, turn) }
	return d.Fake.RunTurn(ctx, th, p)
}

// gateArtifactsOfKind 取某工单某 kind 的产物快照。
func gateArtifactsOfKind(t *testing.T, st *store.Store, issueID, kind string) []store.Artifact {
	t.Helper()
	arts, err := st.ListArtifacts(context.Background(), issueID)
	if err != nil {
		t.Fatalf("查产物快照失败：%v", err)
	}
	var out []store.Artifact
	for _, a := range arts {
		if a.Kind == kind {
			out = append(out, a)
		}
	}
	return out
}

// eventsOfKind 取某工单某类运行事件。
func eventsOfKind(t *testing.T, st *store.Store, issueID, kind string) []store.RunEvent {
	t.Helper()
	events, err := st.ListRunEvents(context.Background(), issueID)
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

// 验收①：一张票配两条真命令（一成一败）——引擎真跑、退出码与判定一致、运行记录有执行痕迹，
// 且票绝不进入待确认（硬失败挡在人工验收之前）。
func TestGateTwoRealCommandsExitCodeDecidesAndLeavesTrace(t *testing.T) {
	ctx := context.Background()
	fx := newGateFlowFixture(t, "114a", "checks:\n  - \"echo GATE-OK-LINE\"\n  - \"sh -c 'echo boom-line >&2; exit 7'\"\n",
		func(ws string, _ int) error {
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	fx.cfg.GateRetryLimit = 1

	_, err := RunOne(ctx, fx.cfg)
	if err == nil || !strings.Contains(err.Error(), "门禁失败") {
		t.Fatalf("一成一败应判门禁失败，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "退出码 7") {
		t.Fatalf("失败原因应带真实退出码 7，得到 %v", err)
	}

	// 真跑痕迹：成功命令 gate_pass + 失败命令 gate_fail，退出码与输出都在。
	pass := eventsOfKind(t, fx.st, fx.issueID, store.RunEventGatePass)
	fail := eventsOfKind(t, fx.st, fx.issueID, store.RunEventGateFail)
	if len(pass) == 0 || !strings.Contains(pass[0].Data, "GATE-OK-LINE") {
		t.Fatalf("成功命令应有 gate_pass 且带原始输出，实际 %+v", pass)
	}
	if len(fail) == 0 || !strings.Contains(fail[0].Data, `"exit_code":7`) || !strings.Contains(fail[0].Data, "boom-line") {
		t.Fatalf("失败命令应有 gate_fail 且带退出码 7 与原始 stderr，实际 %+v", fail)
	}

	// 产物快照：两条命令都留痕（成功与失败都落）。
	arts := gateArtifactsOfKind(t, fx.st, fx.issueID, "gate")
	var sawOK, sawFail bool
	for _, a := range arts {
		if strings.Contains(a.Command, "GATE-OK-LINE") && a.ExitCode == 0 && strings.Contains(a.Stdout, "GATE-OK-LINE") {
			sawOK = true
		}
		if a.ExitCode == 7 && strings.Contains(a.Stderr, "boom-line") {
			sawFail = true
		}
	}
	if !sawOK || !sawFail {
		t.Fatalf("两条命令都应落产物快照（成功 exit 0 / 失败 exit 7），实际 %+v", arts)
	}

	// 判定与退出码一致：门禁层结论事件为 fail。
	verdicts := eventsOfKind(t, fx.st, fx.issueID, verify.RunEventGate)
	if len(verdicts) != 1 {
		t.Fatalf("应有一条门禁层结论事件，得到 %d", len(verdicts))
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(verdicts[0].Data), &data); err != nil {
		t.Fatalf("门禁结论事件 data 非合法 JSON：%v", err)
	}
	if data["verdict"] != "fail" {
		t.Fatalf("退出码非 0 应判 fail，得到 %v", data["verdict"])
	}

	// 硬失败挡在人工验收之前：票不是 waiting_human。
	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status == "waiting_human" {
		t.Fatalf("门禁失败绝不能进入待确认，实际 %q", gi.Status)
	}
	t.Logf("验收①：状态=%s 判定=%v pass=%d fail=%d 快照=%d 回合=%d",
		gi.Status, data["verdict"], len(pass), len(fail), len(arts), *fx.turns)
}

// 验收②：命令清单来自配置——同一份代码，只改配置，判定随之改变。
func TestGateCommandsComeFromConfigAndChangeVerdict(t *testing.T) {
	ctx := context.Background()
	// 工作区里放一个 VALUE=3 的文件；命令清单决定它算不算通过。
	onTurn := func(ws string, _ int) error {
		if err := os.WriteFile(filepath.Join(ws, "value.txt"), []byte("3\n"), 0o644); err != nil {
			return err
		}
		return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
	}

	// 配置甲：要求 VALUE=5 → 门禁红。
	strict := newGateFlowFixture(t, "114b", "", onTurn)
	strict.cfg.GateCommands = []string{`sh -c 'test "$(cat value.txt)" = 5'`}
	if _, err := RunOne(ctx, strict.cfg); err == nil || !strings.Contains(err.Error(), "门禁失败") {
		t.Fatalf("严格配置应判门禁失败，得到 %v", err)
	}
	giStrict, err := strict.st.GetIssue(ctx, strict.issueID)
	if err != nil {
		t.Fatal(err)
	}

	// 配置乙：只要求 VALUE=3 → 同一份产出，门禁绿、进待确认。
	loose := newGateFlowFixture(t, "114b", "", onTurn)
	loose.cfg.GateCommands = []string{`sh -c 'test "$(cat value.txt)" = 3'`}
	if _, err := RunOne(ctx, loose.cfg); err != nil {
		t.Fatalf("宽松配置应通过，得到 %v", err)
	}
	giLoose, err := loose.st.GetIssue(ctx, loose.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if giLoose.Status != "waiting_human" {
		t.Fatalf("门禁绿应进待确认，得到 %q", giLoose.Status)
	}
	if giStrict.Status == giLoose.Status {
		t.Fatalf("改配置应改判定：严格=%s 宽松=%s", giStrict.Status, giLoose.Status)
	}

	// 演练计划里的命令清单也来自配置（不是硬编码）。
	plan, err := planDispatch(loose.cfg, DispatchAuto, mustIssue(t, loose.st, loose.issueID))
	if err != nil {
		t.Fatalf("出计划失败：%v", err)
	}
	if len(plan.GateCommands) != 1 || !strings.Contains(plan.GateCommands[0], "= 3") {
		t.Fatalf("计划应展示配置里的命令清单，实际 %v", plan.GateCommands)
	}
	t.Logf("验收②：严格配置=%s，宽松配置=%s；计划命令=%v", giStrict.Status, giLoose.Status, plan.GateCommands)
}

// 验收③：喂回 agent 的是命令原始输出（看得出哪条命令、哪一行挂了），且在续跑回合里被 agent 读到。
func TestGateFeedsRawOutputIntoContinuationTurn(t *testing.T) {
	ctx := context.Background()
	const rawLine = "value_test.go:42: want 5 got 3"
	failCmd := `sh -c 'if [ ! -f FIXED ]; then echo "` + rawLine + `" >&2; exit 1; fi'`
	quoted, err := yaml.Marshal([]string{failCmd})
	if err != nil {
		t.Fatal(err)
	}
	fx := newGateFlowFixture(t, "114c", "checks:\n"+indentYAML(string(quoted), "  "),
		func(ws string, turn int) error {
			if turn >= 3 { // 首回合干活、第二回合自审、第三回合才是收到门禁反馈的续跑
				if err := os.WriteFile(filepath.Join(ws, "FIXED"), []byte("ok\n"), 0o644); err != nil {
					return err
				}
			}
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	fx.cfg.GateRetryLimit = 1

	if _, err := RunOne(ctx, fx.cfg); err != nil {
		t.Fatalf("回灌修好后应通过，得到 %v", err)
	}

	// 续跑回合的提示词里有失败命令与原始输出行。
	var fed string
	for _, p := range *fx.prompts {
		if strings.Contains(p, rawLine) {
			fed = p
		}
	}
	if fed == "" {
		t.Fatalf("续跑回合应收到含原始失败行的提示词，实际回合提示词 %d 条", len(*fx.prompts))
	}
	if !strings.Contains(fed, "exit 1") && !strings.Contains(fed, "退出码：1") {
		t.Fatalf("回灌应带退出码，实际：\n%s", fed)
	}
	if !strings.Contains(fed, failCmd) {
		t.Fatalf("回灌应点名是哪条命令，实际：\n%s", fed)
	}

	// 回灌原文落证据 + 回灌事件，且续跑在原线程（无新线程）。
	feedback := gateArtifactsOfKind(t, fx.st, fx.issueID, verify.ArtifactGateFeedback)
	if len(feedback) != 1 || !strings.Contains(feedback[0].Stdout, rawLine) {
		t.Fatalf("回灌原文应落一条 gate_feedback 证据，实际 %+v", feedback)
	}
	retries := eventsOfKind(t, fx.st, fx.issueID, verify.RunEventGateRetry)
	if len(retries) != 1 {
		t.Fatalf("应有一条回灌续跑事件，得到 %d", len(retries))
	}
	runs, err := fx.st.ListRuns(ctx, store.RunFilter{IssueID: fx.issueID})
	if err != nil {
		t.Fatal(err)
	}
	thread := ""
	for _, r := range runs {
		if r.ThreadID == "" {
			t.Fatalf("每个回合都应记线程：%+v", r)
		}
		if thread == "" {
			thread = r.ThreadID
		}
		if r.ThreadID != thread {
			t.Fatalf("续跑必须在原线程，出现新线程 %q vs %q", r.ThreadID, thread)
		}
	}
	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("修好后应进待确认，得到 %q", gi.Status)
	}
	t.Logf("验收③：回合=%d 线程=%s 状态=%s 回灌原文含 %q", *fx.turns, thread, gi.Status, rawLine)
}

// mustIssue 读一张已入库的工单详情。
func mustIssue(t *testing.T, st *store.Store, id string) store.IssueDetail {
	t.Helper()
	d, err := st.GetIssue(context.Background(), id)
	if err != nil {
		t.Fatalf("读工单 %s 失败：%v", id, err)
	}
	return d
}

// 验收④之一：门禁硬失败时链停在门禁层，人工验收层根本不执行（人工验收在门禁之后）。
func TestGateBlocksBeforeHumanLayer(t *testing.T) {
	ctx := context.Background()
	fx := newGateFlowFixture(t, "114d", "checks:\n  - \"exit 9\"\n",
		func(ws string, _ int) error {
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	fx.cfg.GateRetryLimit = 1

	if _, err := RunOne(ctx, fx.cfg); err == nil {
		t.Fatal("门禁红应让派工失败")
	}
	// 门禁结论存在、人工层没有任何执行痕迹。
	if len(eventsOfKind(t, fx.st, fx.issueID, verify.RunEventGate)) == 0 {
		t.Fatal("门禁必须真执行并留结论")
	}
	for _, e := range allEvents(t, fx.st, fx.issueID) {
		if strings.Contains(e.Kind, "human") {
			t.Fatalf("门禁未过时人工层不该被执行，出现事件 %+v", e)
		}
	}
	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status == "waiting_human" {
		t.Fatalf("门禁未过绝不能进待确认，实际 %q", gi.Status)
	}
	t.Logf("验收④之一：门禁红→状态=%s，人工层无执行痕迹", gi.Status)
}

// 验收④之二（关键绕过路径）：遗留 claimed 票 + 工作区已有交接，回收阶段不得直接推进待确认——
// 必须先过门禁。门禁红则挡住并标失败；改配置让门禁绿后才允许进待确认。
func TestReclaimCannotBypassGate(t *testing.T) {
	ctx := context.Background()
	const remote = "https://example.com/museloop/gateflow.git"
	fx := newGateFlowFixture(t, "114e", "", func(string, int) error { return nil })
	fx.cfg.GateCommands = []string{"test -f MUST_EXIST"}

	if err := syncFileTasks(ctx, fx.st, fx.tasksDir); err != nil {
		t.Fatalf("同步票失败：%v", err)
	}
	if _, err := fx.st.ClaimIssue(ctx, fx.issueID, "previous-run", time.Hour); err != nil {
		t.Fatalf("认领失败：%v", err)
	}
	wsPath := filepath.Join(fx.cfg.WorkspaceRoot, workspace.WorkspaceKey("114e"))
	if err := os.MkdirAll(filepath.Join(wsPath, ".museloop"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wsPath, ".museloop", "handoff.json"),
		[]byte(`{"pr_number":114,"repo":"`+remote+`","branch":"feat-114e"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	loop, err := NewLoop(LoopConfig{RunOne: fx.cfg})
	if err != nil {
		t.Fatalf("建主循环失败：%v", err)
	}
	loop.Tick(ctx) // 回收阶段：读到交接，但门禁没跑过
	loop.wg.Wait()

	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status == "waiting_human" {
		t.Fatalf("没有门禁记录就推进待确认＝绕过门禁，实际 %q", gi.Status)
	}
	// 门禁真跑过并留下失败痕迹（不是静默跳过）。
	if len(eventsOfKind(t, fx.st, fx.issueID, store.RunEventGateFail)) == 0 {
		t.Fatal("回收阶段应真跑门禁并留 gate_fail 痕迹")
	}
	t.Logf("验收④之二：无门禁记录时回收被挡，状态=%s", gi.Status)
}

// 验收④之三：门禁通过后工作区又改了代码，回收阶段必须重跑门禁，不能吃旧结论放行。
func TestReclaimRerunsGateAfterWorkspaceChanged(t *testing.T) {
	ctx := context.Background()
	fx := newGateFlowFixture(t, "114f", "checks:\n  - \"test -f READY\"\n",
		func(ws string, _ int) error {
			if err := os.WriteFile(filepath.Join(ws, "READY"), []byte("ok\n"), 0o644); err != nil {
				return err
			}
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	if _, err := RunOne(ctx, fx.cfg); err != nil {
		t.Fatalf("首次派工应通过：%v", err)
	}
	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("门禁绿应进待确认，得到 %q", gi.Status)
	}
	passed, why, err := fx.cfg.gatePassedForIssue(ctx, fx.issueID,
		filepath.Join(fx.cfg.WorkspaceRoot, workspace.WorkspaceKey("114f")), []string{"test -f READY"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !passed {
		t.Fatalf("刚过门禁且工作区未变应认账，得到 %q", why)
	}

	// 门禁通过后工作区又改动：旧结论不再算数。
	wsPath := filepath.Join(fx.cfg.WorkspaceRoot, workspace.WorkspaceKey("114f"))
	if err := os.WriteFile(filepath.Join(wsPath, "LATER_EDIT"), []byte("改了\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	passed, why, err = fx.cfg.gatePassedForIssue(ctx, fx.issueID, wsPath, []string{"test -f READY"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if passed {
		t.Fatal("门禁通过后工作区又改动，旧结论不该继续放行")
	}
	if !strings.Contains(why, "改动") {
		t.Fatalf("应说明为何要重跑，得到 %q", why)
	}
	t.Logf("验收④之三：工作区改动后旧门禁结论失效，原因=%q", why)
}

// 验收④之四（拦事故）：门禁通过后只改配置（判定依据变严），回收阶段不得吃旧放行结论——
// 必须按新清单重跑并挡住。工作区一个字节没动，只有配置变了。
func TestReclaimRerunsGateAfterConfigChanged(t *testing.T) {
	ctx := context.Background()
	fx := newGateFlowFixture(t, "114k", "checks:\n  - \"test -f READY\"\n",
		func(ws string, _ int) error {
			if err := os.WriteFile(filepath.Join(ws, "READY"), []byte("ok\n"), 0o644); err != nil {
				return err
			}
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	if _, err := RunOne(ctx, fx.cfg); err != nil {
		t.Fatalf("首次派工应通过：%v", err)
	}
	wsPath := filepath.Join(fx.cfg.WorkspaceRoot, workspace.WorkspaceKey("114k"))

	// 只改配置：把票面 checks 换成更严的一条（工作区内容不变）。
	ticket := filepath.Join(fx.tasksDir, "114k.yaml")
	body, err := os.ReadFile(ticket)
	if err != nil {
		t.Fatal(err)
	}
	newBody := strings.Replace(string(body), "test -f READY", "test -f ALSO_REQUIRED", 1)
	if newBody == string(body) {
		t.Fatal("票面应含原命令，替换失败")
	}
	if err := os.WriteFile(ticket, []byte(newBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syncFileTasks(ctx, fx.st, fx.tasksDir); err != nil {
		t.Fatalf("重新同步票失败：%v", err)
	}
	d := mustIssue(t, fx.st, fx.issueID)
	required, optional, err := fx.cfg.gateCommandLists(d)
	if err != nil {
		t.Fatal(err)
	}
	if len(required) != 1 || required[0] != "test -f ALSO_REQUIRED" {
		t.Fatalf("改配置后清单应变，实际 %v", required)
	}
	passed, why, err := fx.cfg.gatePassedForIssue(ctx, fx.issueID, wsPath, required, optional)
	if err != nil {
		t.Fatal(err)
	}
	if passed {
		t.Fatal("改了门禁清单还认旧放行结论＝绕过门禁")
	}
	if !strings.Contains(why, "清单") {
		t.Fatalf("应说明是清单变了，得到 %q", why)
	}

	// 回收阶段真按新清单重跑：ALSO_REQUIRED 不存在 → 挡住并标失败，绝不进待确认。
	if _, err := fx.st.ClaimIssue(ctx, fx.issueID, "reclaim", time.Hour); err != nil {
		t.Fatalf("重新认领失败：%v", err)
	}
	loop, err := NewLoop(LoopConfig{RunOne: fx.cfg})
	if err != nil {
		t.Fatal(err)
	}
	loop.Tick(ctx)
	loop.wg.Wait()
	gi, err := fx.st.GetIssue(ctx, fx.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status == "waiting_human" {
		t.Fatalf("新清单未过不得进待确认，实际 %q", gi.Status)
	}
	if len(eventsOfKind(t, fx.st, fx.issueID, store.RunEventGateFail)) == 0 {
		t.Fatal("应按新清单真跑并留 gate_fail 痕迹")
	}
	t.Logf("验收④之四：改配置后旧结论失效（%q），回收重跑后状态=%s", why, gi.Status)
}

// 重试上限语义：不配置（0 值以外的未设）沿用默认 2；明确配 0 就是不回灌、一次判定即止。
// 这条拦的是「配 0 却偷偷回灌」——回灌会多花真金白银的回合，且掩盖门禁红。
func TestGateRetryLimitZeroMeansNoRetry(t *testing.T) {
	ctx := context.Background()
	fx := newGateFlowFixture(t, "114l", "checks:\n  - \"exit 4\"\n",
		func(ws string, _ int) error {
			return writeGateHandoff(t, ws, "https://example.com/museloop/gateflow.git")
		})
	fx.cfg.GateRetryLimit = 0

	_, err := RunOne(ctx, fx.cfg)
	if err == nil || !strings.Contains(err.Error(), "退出码 4") {
		t.Fatalf("门禁应判失败并带退出码 4，得到 %v", err)
	}
	if n := len(eventsOfKind(t, fx.st, fx.issueID, verify.RunEventGateRetry)); n != 0 {
		t.Fatalf("配 0 不应回灌续跑，得到 %d 次", n)
	}
	if *fx.turns != 2 {
		t.Fatalf("配 0 应只跑 2 个回合（干活 + 自审），实际 %d", *fx.turns)
	}
	if !strings.Contains(err.Error(), "已重试 0 次") {
		t.Fatalf("结论应写明重试 0 次，得到 %v", err)
	}
	t.Logf("重试上限 0：回合=%d 回灌=0 错误=%v", *fx.turns, err)
}

// allEvents 取某工单全部运行事件。
func allEvents(t *testing.T, st *store.Store, issueID string) []store.RunEvent {
	t.Helper()
	events, err := st.ListRunEvents(context.Background(), issueID)
	if err != nil {
		t.Fatalf("查运行事件失败：%v", err)
	}
	return events
}
