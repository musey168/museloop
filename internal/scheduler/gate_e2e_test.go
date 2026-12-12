//go:build e2e

// 真实端到端（#114 第三层命令门禁）：真 codex app-server + 真 MiniMax（模型是真的，禁 mock）。
//
//	TestGateRetryFixesRealWorkE2E —— 真跑一张票（RunOne 全流程：干活 → 自审 → 评审占位 → 门禁 → 人工占位）。
//	  门禁两条真命令（一成一败：cat answer.txt 成功、校验 answer.txt=5 失败），首回合 agent 按票面先写 3；
//	  断言 ① 引擎真跑命令、退出码与判定一致、artifacts/run_events 有执行痕迹；
//	  ③ 回灌给 agent 的是命令原始输出（含哪条命令、哪一行挂了），且在真续跑回合里被真 agent 读到并修好，
//	  修好后重跑门禁放行、票才进待确认；④ 门禁在人工验收之前，回灌前票没进 waiting_human。
//	TestGateHardFailBlocksHumanE2E —— 门禁命令恒失败且不回灌（RetryLimit=0，一次判定即止）：
//	  真跑后判 fail、票 failed，人工层（#120 占位）没有任何执行痕迹，不存在绕过门禁进待确认的路径。
//	  回灌续跑本身由 TestGateRetryFixesRealWorkE2E 用真 agent 验；这里只验「硬失败必然阻断」。
//	TestGateCommandsFromConfigFileE2E —— 命令清单从真配置文件（config.Load 的 gate.commands）读，
//	  同一份产出、只改配置文件，判定随之从失败翻到放行，全程不改代码。
//
// 运行：go test -tags e2e ./internal/scheduler/ -run 'TestGate.*E2E' -v -timeout 40m
// 真实 MiniMax：凭据取 .secrets/minimax.env（缺 key 显式 skip）。
package scheduler

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/config"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
	"github.com/musey168/museloop/internal/workspace"
	"gopkg.in/yaml.v3"
)

// gateE2ERawLine 是失败命令打到 stderr 的原始一行，用来核对「喂回的是原文、看得出哪一行挂了」。
const gateE2ERawLine = "answer_check: want 5 got 3 (answer.txt line 1)"

// gateE2ECommands 是两条真命令：第一条必成（打印文件内容），第二条按 answer.txt 是否等于 5 判定。
func gateE2ECommands() []string {
	return []string{
		"cat answer.txt",
		`sh -c 'want=5; got=$(cat answer.txt 2>/dev/null); if [ "$got" != "$want" ]; then echo "` + gateE2ERawLine + `" >&2; exit 7; fi; echo ANSWER-CHECK-OK'`,
	}
}

// gateE2EEnv 是一套真环境：off-TMPDIR 的 checkout + 裸远端 + 文件票 + 真 codex driver 工厂 + 假 gh（只伪造平台）。
type gateE2EEnv struct {
	cfg     RunOneConfig
	st      *store.Store
	repoDir string
	issueID string
}

// newGateE2EEnv 建真环境。ticketBody 是票面正文（真派给 agent 的任务），extraYAML 是票面追加段。
func newGateE2EEnv(t *testing.T, id, ticketBody, extraYAML string) *gateE2EEnv {
	t.Helper()
	secrets := loadMinimaxEnv(t)
	baseURL, modelName, wireAPI := secrets["MINIMAX_BASE_URL"], secrets["MINIMAX_MODEL"], secrets["MINIMAX_WIRE_API"]
	if baseURL == "" || modelName == "" || wireAPI == "" {
		t.Fatalf("凭据文件缺 base_url/model/wire_api")
	}
	codexPath := os.Getenv("MUSELOOP_CODEX")
	if codexPath == "" {
		p, err := exec.LookPath("codex")
		if err != nil {
			t.Skip("PATH 里没有 codex，跳过真实 e2e")
		}
		codexPath = p
	}
	repoDir, remote := setupOffTmpRepo(t)
	base := filepath.Dir(repoDir)
	tasksDir := filepath.Join(base, "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("title: 门禁真跑票 %s\nbody: %s\nrepo: %s\nstate: todo\n", id, ticketBody, remote) + extraYAML
	if err := os.WriteFile(filepath.Join(tasksDir, id+".yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// 假 gh 只顶替 GitHub 平台（返回固定 PR 链接），模型、codex、git、命令退出码都是真的。
	ghDir := writeFakeGh(t, 1140)
	t.Setenv("PATH", ghDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	ctx := context.Background()
	st := openStore(t)
	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	providerCfg := fmt.Sprintf(`model_providers.minimax={name="minimax",base_url="%s",wire_api="%s",env_key="MINIMAX_API_KEY"}`, baseURL, wireAPI)
	cfg := RunOneConfig{
		Store:         st,
		Locator:       loc,
		TasksDir:      tasksDir,
		WorkspaceRoot: filepath.Join(base, "ws"),
		Provider: workspace.CodexProvider{
			Name: "minimax", BaseURL: baseURL, Model: modelName, WireAPI: wireAPI, EnvKey: "MINIMAX_API_KEY",
		},
		Holder:   "gate-e2e",
		LeaseTTL: 30 * time.Minute,
		NewDriver: CodexFactory(codexPath, []string{"MINIMAX_API_KEY=" + secrets["MINIMAX_API_KEY"]},
			[]string{"-c", `model_provider="minimax"`, "-c", `model="` + modelName + `"`, "-c", providerCfg}, st),
	}
	return &gateE2EEnv{cfg: cfg, st: st, repoDir: repoDir, issueID: "file:" + id}
}

// gateVerdictEvent 取最近一条门禁层结论事件（判定依据、结论、指纹）。
func gateVerdictEvent(t *testing.T, st *store.Store, issueID string) (store.RunEvent, map[string]any) {
	t.Helper()
	events := eventsOfKind(t, st, issueID, verify.RunEventGate)
	if len(events) == 0 {
		t.Fatal("运行历史应有门禁层结论事件（gate）")
	}
	last := events[len(events)-1]
	var data map[string]any
	if err := json.Unmarshal([]byte(last.Data), &data); err != nil {
		t.Fatalf("门禁结论事件 data 非合法 JSON：%v（原文 %s）", err, last.Data)
	}
	return last, data
}

// 验收①③④：真 codex 干活 → 真门禁一成一败 → 原文回灌真续跑回合 → 真 agent 修好 → 门禁放行 → 才进待确认。
func TestGateRetryFixesRealWorkE2E(t *testing.T) {
	cmds := gateE2ECommands()
	quoted, err := yaml.Marshal(cmds)
	if err != nil {
		t.Fatal(err)
	}
	env := newGateE2EEnv(t, "114e2e-fix",
		"在仓库根目录创建 answer.txt，内容先写单独一行数字 3（这是第一步，必须照做，不要自作主张写别的数字），不要改动其它文件。",
		"checks:\n"+indentYAML(string(quoted), "  "))
	env.cfg.GateRetryLimit = 2
	ctx := context.Background()

	runCtx, cancel := context.WithTimeout(ctx, 25*time.Minute)
	defer cancel()
	res, err := RunOne(runCtx, env.cfg)
	if err != nil {
		t.Fatalf("门禁失败应能被真 agent 在续跑回合修好并放行，实际 RunOne 失败：%v", err)
	}
	t.Logf("真跑完成：工单=%s 线程=%s 工作区=%s 分支=%s", res.IssueID, res.ThreadID, res.Workspace.Path, res.Workspace.Branch)

	// ① 两条命令真跑过：第一条 exit 0 且有输出，第二条首轮 exit 7 且 stderr 是原始那一行。
	arts := gateArtifactsOfKind(t, env.st, env.issueID, "gate")
	var sawCat, sawFail, sawFixed bool
	for _, a := range arts {
		switch {
		case a.Command == "cat answer.txt" && a.ExitCode == 0:
			sawCat = true
		case strings.Contains(a.Command, "ANSWER-CHECK-OK") && a.ExitCode == 7 && strings.Contains(a.Stderr, gateE2ERawLine):
			sawFail = true
		case strings.Contains(a.Command, "ANSWER-CHECK-OK") && a.ExitCode == 0 && strings.Contains(a.Stdout, "ANSWER-CHECK-OK"):
			sawFixed = true
		}
	}
	if !sawCat || !sawFail || !sawFixed {
		t.Fatalf("应真跑两条命令并留下「成功 / exit 7 失败 / 修好后成功」三种痕迹，实际快照：%+v", arts)
	}
	fails := eventsOfKind(t, env.st, env.issueID, store.RunEventGateFail)
	if len(fails) == 0 || !strings.Contains(fails[0].Data, `"exit_code":7`) || !strings.Contains(fails[0].Data, gateE2ERawLine) {
		t.Fatalf("失败命令应落 gate_fail 且带真实退出码 7 与原始输出，实际 %+v", fails)
	}
	t.Logf("验收①：gate 快照 %d 条（cat exit 0 / 校验 exit 7 / 修好后 exit 0），gate_fail=%d", len(arts), len(fails))

	// ③ 回灌的是原文：gate_feedback 证据与 gate_retry 事件里都带失败命令、退出码、原始那一行。
	feedback := gateArtifactsOfKind(t, env.st, env.issueID, verify.ArtifactGateFeedback)
	if len(feedback) == 0 {
		t.Fatal("应落一条 kind=gate_feedback 的回灌证据")
	}
	raw := feedback[0].Stdout
	for _, want := range []string{cmds[1], "退出码：7", gateE2ERawLine} {
		if !strings.Contains(raw, want) {
			t.Fatalf("回灌原文应含 %q，实际：\n%s", want, raw)
		}
	}
	retries := eventsOfKind(t, env.st, env.issueID, verify.RunEventGateRetry)
	if len(retries) == 0 {
		t.Fatal("应落 gate_retry 事件（门禁失败→回灌→原线程续跑）")
	}
	var retryData struct {
		RunID     string `json:"run_id"`
		NextRunID string `json:"next_run_id"`
		Prompt    string `json:"prompt"`
	}
	if err := json.Unmarshal([]byte(retries[0].Data), &retryData); err != nil {
		t.Fatalf("gate_retry data 非合法 JSON：%v", err)
	}
	if retryData.NextRunID == "" || retryData.NextRunID == retryData.RunID {
		t.Fatalf("回灌应产生新的续跑回合运行：%+v", retryData)
	}
	// ③ 续跑回合在原线程上、真读到了原文（同线程 runs + 原文在提示词里），且真把文件改对了。
	retryRun, err := env.st.GetRun(ctx, retryData.NextRunID)
	if err != nil {
		t.Fatalf("查续跑回合失败：%v", err)
	}
	if retryRun.ThreadID != res.ThreadID {
		t.Fatalf("续跑必须接回原线程 %q，得到 %q", res.ThreadID, retryRun.ThreadID)
	}
	if retryRun.Status != store.RunOK || retryRun.TurnSeq < 3 {
		t.Fatalf("续跑回合应 ok 且排在自审之后（turn_seq>=3），得到 status=%s turn_seq=%d", retryRun.Status, retryRun.TurnSeq)
	}
	got, rerr := os.ReadFile(filepath.Join(res.Workspace.Path, "answer.txt"))
	if rerr != nil {
		t.Fatalf("读工作区 answer.txt 失败：%v", rerr)
	}
	if strings.TrimSpace(string(got)) != "5" {
		t.Fatalf("真 agent 应按回灌原文把 answer.txt 改成 5，实际 %q", string(got))
	}
	t.Logf("验收③：回灌原文（%d 字节）含失败命令/退出码 7/%q；续跑回合 %s（turn_seq=%d，同线程 %s）真把 answer.txt 改成 %q",
		len(raw), gateE2ERawLine, retryData.NextRunID, retryRun.TurnSeq, retryRun.ThreadID, strings.TrimSpace(string(got)))
	t.Logf("验收③回灌原文：\n%s", raw)

	// ④ 门禁在人工验收之前：最终结论 pass、票才进待确认；门禁失败当轮没有任何人工层执行痕迹。
	ev, data := gateVerdictEvent(t, env.st, env.issueID)
	if data["verdict"] != "pass" {
		t.Fatalf("修好后门禁应放行，得到 %v（%s）", data["verdict"], ev.Message)
	}
	gi, err := env.st.GetIssue(ctx, env.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("门禁放行后才应进待确认，得到 %q", gi.Status)
	}
	if fp, _ := workspaceFingerprint(ctx, res.Workspace.Path); data["fingerprint"] != fp {
		t.Fatalf("放行结论的指纹应对应当前产出：事件=%v 现算=%s", data["fingerprint"], fp)
	}
	t.Logf("验收④：门禁结论=%v（判定者 %v，耗时 %vms），随后票=%s；门禁事件 %d 条、回灌 %d 次",
		data["verdict"], data["judge"], data["duration_ms"], gi.Status,
		len(eventsOfKind(t, env.st, env.issueID, verify.RunEventGate)), len(retries))
}

// 验收④：门禁恒失败——票 failed，人工层无执行痕迹，绝不进待确认。
func TestGateHardFailBlocksHumanE2E(t *testing.T) {
	env := newGateE2EEnv(t, "114e2e-block",
		"只许在仓库根目录创建 answer.txt（内容为单独一行数字 5）。只改这个工作区里的文件，"+
			"不要去读 museloop 引擎源码或其它目录，做完提交并开 PR 就回复完成。", "")
	// 恒失败的真命令：与工作区产出无关，一定 exit 9。RetryLimit=0 表示不回灌，一次判定即止，
	// 这样断言的是「硬失败必然阻断人工验收」本身，不受模型愿不愿意修的影响。
	env.cfg.GateCommands = []string{`sh -c 'echo "` + gateE2ERawLine + `" >&2; exit 9'`}
	env.cfg.GateRetryLimit = 0
	ctx := context.Background()
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	_, err := RunOne(runCtx, env.cfg)
	if err == nil || !strings.Contains(err.Error(), "门禁失败") || !strings.Contains(err.Error(), "退出码 9") {
		t.Fatalf("恒失败命令应判门禁失败并带真实退出码 9，得到 %v", err)
	}
	gi, err := env.st.GetIssue(ctx, env.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status != "failed" {
		t.Fatalf("门禁硬失败应把票标 failed，得到 %q", gi.Status)
	}
	ev, data := gateVerdictEvent(t, env.st, env.issueID)
	if data["verdict"] != "fail" {
		t.Fatalf("门禁结论应为 fail，得到 %v", data["verdict"])
	}
	// 人工层（#120 占位）根本没被执行：运行历史里没有它的痕迹，票也没进过待确认。
	for _, e := range allEvents(t, env.st, env.issueID) {
		if strings.Contains(e.Kind, "human") || strings.Contains(e.Message, "人工验收") {
			t.Fatalf("门禁硬失败后人工层不应执行，实际事件：%+v", e)
		}
	}
	if n := len(eventsOfKind(t, env.st, env.issueID, verify.RunEventGateRetry)); n != 0 {
		t.Fatalf("重试上限 0 时不应回灌续跑，得到 %d 次", n)
	}
	fails := eventsOfKind(t, env.st, env.issueID, store.RunEventGateFail)
	if len(fails) == 0 || !strings.Contains(fails[0].Data, `"exit_code":9`) || !strings.Contains(fails[0].Data, gateE2ERawLine) {
		t.Fatalf("失败命令应落 gate_fail 且带真实退出码 9 与原始输出，实际 %+v", fails)
	}
	t.Logf("验收④：门禁=%v（%s），票=%s，人工层无痕迹，回灌 0 次", data["verdict"], ev.Message, gi.Status)
}

// 验收②：命令清单来自真配置文件（config.Load 读 gate.commands）——改配置即改判定，无需改代码。
func TestGateCommandsFromConfigFileE2E(t *testing.T) {
	ctx := context.Background()
	body := "在仓库根目录创建 answer.txt，内容为单独一行数字 3，不要改动其它文件。"

	// 配置甲：判定依据在工作区之外 → 真跑后门禁红（retry_limit: 0 不回灌，一次判定即止）。
	strictDir := t.TempDir()
	strictFile := filepath.Join(strictDir, "museloop.yaml")
	// 判定依据放在工作区之外的绝对路径：沙箱只允许写工作区，agent 改不绿它，
	// 这样②测的就是「同一份产出、只改配置」，而不是被 agent 顺手修好。
	strictCmds := []string{"test -f /nonexistent-museloop-114/gate.marker"}
	writeGateConfigFile(t, strictFile, strictCmds, 0)
	strictCfg, err := config.Load(filepath.Join(strictDir, "user.yaml"), strictFile)
	if err != nil {
		t.Fatalf("加载严格配置失败：%v", err)
	}
	strict := newGateE2EEnv(t, "114e2e-cfg", body, "")
	strict.cfg.GateCommands = strictCfg.Gate.Commands
	strict.cfg.GateRetryLimit = strictCfg.Gate.RetryLimit
	runCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	_, strictErr := RunOne(runCtx, strict.cfg)
	cancel()
	if strictErr == nil || !strings.Contains(strictErr.Error(), "门禁失败") {
		t.Fatalf("严格配置（要求工作区外的标记文件）应判门禁失败，得到 %v", strictErr)
	}
	giStrict, err := strict.st.GetIssue(ctx, strict.issueID)
	if err != nil {
		t.Fatal(err)
	}

	// 配置乙：只把配置文件里的期望值改成 3（代码一行不动）→ 同样的产出，门禁绿、进待确认。
	looseFile := filepath.Join(strictDir, "loose.yaml")
	writeGateConfigFile(t, looseFile, []string{`sh -c 'test "$(cat answer.txt)" = 3'`}, 0)
	looseCfg, err := config.Load(filepath.Join(strictDir, "user.yaml"), looseFile)
	if err != nil {
		t.Fatalf("加载宽松配置失败：%v", err)
	}
	loose := newGateE2EEnv(t, "114e2e-cfg", body, "")
	loose.cfg.GateCommands = looseCfg.Gate.Commands
	loose.cfg.GateRetryLimit = looseCfg.Gate.RetryLimit
	runCtx2, cancel2 := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel2()
	if _, err := RunOne(runCtx2, loose.cfg); err != nil {
		t.Fatalf("宽松配置（要求 3）应放行，得到 %v", err)
	}
	giLoose, err := loose.st.GetIssue(ctx, loose.issueID)
	if err != nil {
		t.Fatal(err)
	}
	if giLoose.Status != "waiting_human" || giStrict.Status == giLoose.Status {
		t.Fatalf("改配置应改判定：严格=%s 宽松=%s", giStrict.Status, giLoose.Status)
	}
	t.Logf("验收②：配置甲 gate.commands=%v → 票=%s；配置乙 gate.commands=%v → 票=%s（代码未改）",
		strictCfg.Gate.Commands, giStrict.Status, looseCfg.Gate.Commands, giLoose.Status)
}

// writeGateConfigFile 写一份真项目配置（gate.commands + retry_limit），供 config.Load 读取。
func writeGateConfigFile(t *testing.T, path string, commands []string, retryLimit int) {
	t.Helper()
	body, err := yaml.Marshal(map[string]any{
		"gate": map[string]any{"commands": commands, "retry_limit": retryLimit},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
}
