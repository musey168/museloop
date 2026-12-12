package scheduler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
	"github.com/musey168/museloop/internal/workspace"
)

// reviewWireHarness 起一个假 driver + 一个已建好首回合的干活线程，
// 评审回合在假 driver 里写指定双轴结论（真实文件，模型侧的真跑在 e2e 用例里）。
type reviewWireHarness struct {
	st       *store.Store
	d        store.IssueDetail
	fake     *harnesstest.Fake
	cfg      RunOneConfig
	ws       string
	thread   harness.Thread
	firstRun string
}

func newReviewWireHarness(t *testing.T, id string) *reviewWireHarness {
	t.Helper()
	ctx := context.Background()
	st := openStore(t)
	d := seedVerifyIssue(t, st, id, "answer.txt 里必须是一行数字 5。")
	ws := t.TempDir()
	fake := harnesstest.New()
	if err := fake.Start(ctx); err != nil {
		t.Fatal(err)
	}
	fake.Usage = harness.Usage{InputTokens: 1000, OutputTokens: 500}
	fake.Events = []harness.Event{{Type: harness.EventText, Text: "评审原文-REVIEW-RAW"}}
	thread, err := fake.OpenThread(ctx, harness.OpenThreadParams{IssueID: d.ID, WorkspacePath: ws})
	if err != nil {
		t.Fatal(err)
	}
	firstRun, err := st.StartRun(ctx, store.Run{IssueID: d.ID, Attempt: d.Attempt, Model: "fake"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRunThread(ctx, firstRun, thread.ID, "fake"); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(ctx, firstRun, store.RunFinish{Status: store.RunOK, Model: "fake", Workspace: ws}); err != nil {
		t.Fatal(err)
	}
	return &reviewWireHarness{
		st: st, d: d, fake: fake, ws: ws, thread: thread, firstRun: firstRun,
		cfg: RunOneConfig{
			Store:    st,
			Provider: workspace.CodexProvider{Name: "fake", Model: "MiniMax-M2.7-highspeed"},
			Pricing:  loadTableForTest(t, `{"version":"t-review","updated_at":"2026-12-12T00:00:00Z","usd_cny_rate":7.2,"usd_cny_rate_source":"测试用","models":{"MiniMax-M2.7-highspeed":{"input_usd_per_mtok":3,"output_usd_per_mtok":12}}}`),
		},
	}
}

// setReviewVerdict 让评审回合在工作区写出指定双轴结论。
func (h *reviewWireHarness) setReviewVerdict(t *testing.T, verdictJSON string) {
	t.Helper()
	h.fake.OnTurn = func(ws string) error {
		if err := os.MkdirAll(filepath.Join(ws, ".museloop"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(ws, verify.ReviewVerdictFileRel), []byte(verdictJSON), 0o644)
	}
}

func (h *reviewWireHarness) layer() *verify.Review {
	return h.cfg.buildReviewLayer(h.fake, h.d, h.ws, h.thread, "reviewer", "你是独立评审角色")
}

// 验收①：评审由另一个角色在独立会话完成——评审线程标识与干活线程不同，
// 且评审回合单独落一行 runs（role=reviewer），运行行上记的就是那条评审线程。
func TestReviewLayerRunsInSeparateThreadWithReviewerRole(t *testing.T) {
	ctx := context.Background()
	h := newReviewWireHarness(t, "rw-independent")
	h.setReviewVerdict(t, `{"requirements_met":true,"requirements_reason":"已是 5","quality_ok":true,"quality_reason":"干净"}`)

	res, err := h.layer().Verify(ctx, verify.Input{
		IssueID: h.d.ID, ThreadID: h.thread.ID, WorkspacePath: h.ws,
		Title: h.d.Title, Body: h.d.Body, Diff: "DIFF-RAW",
	})
	if err != nil {
		t.Fatalf("评审不应报错：%v", err)
	}
	if res.Verdict != verify.VerdictPass {
		t.Fatalf("两轴都达成应判 pass，得到 %q（msg=%q）", res.Verdict, res.Message)
	}
	if res.Judge == "" || res.Judge == h.thread.ID {
		t.Fatalf("评审线程必须与干活线程 %q 不同，得到 %q", h.thread.ID, res.Judge)
	}
	if res.RunID == "" || res.RunID == h.firstRun {
		t.Fatalf("评审应单独一行运行，首回合=%s 评审=%s", h.firstRun, res.RunID)
	}
	run, err := h.st.GetRun(ctx, res.RunID)
	if err != nil {
		t.Fatalf("查评审运行失败：%v", err)
	}
	if run.Role != "reviewer" {
		t.Fatalf("评审运行行应记角色 reviewer（另一个角色），得到 %q", run.Role)
	}
	if run.ThreadID != res.Judge || run.ThreadID == h.thread.ID {
		t.Fatalf("评审运行行应记评审线程 %q，得到 %q（干活线程 %q）", res.Judge, run.ThreadID, h.thread.ID)
	}
	if run.Status != store.RunOK {
		t.Fatalf("评审回合应收敛为 ok，得到 %q", run.Status)
	}
	if run.TurnSeq != 2 {
		t.Fatalf("评审应是第 2 个回合，得到 %d", run.TurnSeq)
	}
}

// 事故拦阻：评审也是一个真回合、真花 token，必须和干活回合一样落成本账与回合事件，
// 否则成本刹车看不到评审花费，运行历史里也查不到评审 agent 说了什么。
func TestReviewSessionRecordsCostAndTurnEvents(t *testing.T) {
	ctx := context.Background()
	h := newReviewWireHarness(t, "rw-cost")
	h.setReviewVerdict(t, `{"requirements_met":true,"quality_ok":true}`)

	res, err := h.layer().Verify(ctx, verify.Input{IssueID: h.d.ID, ThreadID: h.thread.ID, WorkspacePath: h.ws})
	if err != nil {
		t.Fatalf("评审不应报错：%v", err)
	}
	usage, err := h.st.IssueCost(ctx, h.d.ID)
	if err != nil {
		t.Fatalf("查成本失败：%v", err)
	}
	if usage.Tokens != 1500 {
		t.Fatalf("评审回合的 1500 token 应落账，得到 %d", usage.Tokens)
	}
	if usage.USD <= 0 {
		t.Fatalf("评审回合应按价格表算出美元成本，得到 %v", usage.USD)
	}
	events, err := h.st.ListRunEventsByRun(ctx, res.RunID, 0)
	if err != nil {
		t.Fatalf("列评审回合事件失败：%v", err)
	}
	var hasText bool
	for _, e := range events {
		if e.Kind == store.RunEventText && strings.Contains(e.Message, "评审原文-REVIEW-RAW") {
			hasText = true
		}
	}
	if !hasText {
		t.Fatalf("评审回合的 agent 原文应作为 text 事件落在该运行行上，实际事件=%+v", events)
	}
}

// 验收③：评审不通过 → 评审原文整体回灌 → 干活 agent 在原线程续跑重试（不新开线程）。
func TestReviewFailRetriesOnOriginalWorkingThread(t *testing.T) {
	ctx := context.Background()
	h := newReviewWireHarness(t, "rw-retry")
	h.setReviewVerdict(t, `{"requirements_met":false,"requirements_reason":"answer=3 不是 5","quality_ok":true,"quality_reason":"改动干净"}`)

	h.fake.OnTurn = func(ws string) error {
		if err := os.MkdirAll(filepath.Join(ws, ".museloop"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(ws, verify.ReviewVerdictFileRel),
			[]byte(`{"requirements_met":false,"requirements_reason":"answer=3 不是 5","quality_ok":true}`), 0o644)
	}
	res, err := h.layer().Verify(ctx, verify.Input{
		IssueID: h.d.ID, ThreadID: h.thread.ID, WorkspacePath: h.ws, Title: "answer.txt 必须是 5",
	})
	if err != nil {
		t.Fatalf("评审不应报错：%v", err)
	}
	if res.Verdict != verify.VerdictFail || !res.Blocking {
		t.Fatalf("需求轴未达成应判 fail 且阻断，得到 %q blocking=%t", res.Verdict, res.Blocking)
	}

	events, err := h.st.ListRunEvents(ctx, h.d.ID)
	if err != nil {
		t.Fatalf("列运行事件失败：%v", err)
	}
	var retryEvent *store.RunEvent
	for i := range events {
		if events[i].Kind == verify.RunEventReviewRetry {
			retryEvent = &events[i]
		}
	}
	if retryEvent == nil {
		t.Fatal("评审不通过应落 review_retry 事件")
	}
	var data map[string]any
	if err := json.Unmarshal([]byte(retryEvent.Data), &data); err != nil {
		t.Fatalf("重试事件 data 非合法 JSON：%v", err)
	}
	if data["retry_thread"] != h.thread.ID {
		t.Fatalf("重试必须在干活原线程 %q 上，得到 %v", h.thread.ID, data["retry_thread"])
	}
	if data["reviewer_thread"] == h.thread.ID {
		t.Fatalf("评审线程不应等于干活线程，得到 %v", data["reviewer_thread"])
	}
	retryRunID, _ := data["retry_run_id"].(string)
	if retryRunID == "" {
		t.Fatalf("重试事件应带重试回合运行 ID，实际 %+v", data)
	}
	retryRun, err := h.st.GetRun(ctx, retryRunID)
	if err != nil {
		t.Fatalf("查重试回合失败：%v", err)
	}
	if retryRun.ThreadID != h.thread.ID {
		t.Fatalf("重试回合运行行应记原线程 %q，得到 %q", h.thread.ID, retryRun.ThreadID)
	}
	if retryRun.TurnSeq != 3 {
		t.Fatalf("重试应是第 3 个回合（干活1→评审2→重试3），得到 %d", retryRun.TurnSeq)
	}

	// 回灌证据里是评审原文整体，且带推送指令（PR 才能出现第二个提交）。
	arts, err := h.st.ListArtifactsByRun(ctx, res.RunID)
	if err != nil {
		t.Fatalf("列证据失败：%v", err)
	}
	var feedback *store.Artifact
	for i := range arts {
		if arts[i].Kind == verify.ArtifactReviewFeedback {
			feedback = &arts[i]
		}
	}
	if feedback == nil {
		t.Fatal("应落一条 review_feedback 回灌证据")
	}
	if !strings.Contains(feedback.Stdout, "评审原文-REVIEW-RAW") {
		t.Fatalf("回灌内容应含评审 agent 原文，实际：\n%s", feedback.Stdout)
	}
	if !strings.Contains(feedback.Stdout, "git push") {
		t.Fatalf("回灌内容应要求推送，PR 才能出现第二个提交，实际：\n%s", feedback.Stdout)
	}
}
