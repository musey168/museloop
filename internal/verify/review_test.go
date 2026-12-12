package verify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeReviewSession 在独立会话里写双轴结论文件，并返回固定的原始输出与线程标识。
type fakeReviewSession struct {
	wsPath   string
	verdict  string // 写进 ReviewVerdictFileRel 的内容；空表示不写文件
	raw      string // agent 看到的原始文本输出
	threadID string
	runID    string
	turnSeq  int
	err      error
}

func (f *fakeReviewSession) RunReviewSession(context.Context, string) (ReviewSessionResult, error) {
	if f.err != nil {
		// 真实调度侧适配器在回合失败时也会带回已建好的运行行与已捕获的原文，
		// 假会话照同一契约返回，避免测试对着不存在的行为验绿。
		return ReviewSessionResult{RunID: f.runID, TurnSeq: f.turnSeq, ThreadID: f.threadID, RawOutput: f.raw}, f.err
	}
	if f.verdict != "" {
		if err := os.MkdirAll(filepath.Join(f.wsPath, ".museloop"), 0o755); err != nil {
			return ReviewSessionResult{}, err
		}
		if err := os.WriteFile(filepath.Join(f.wsPath, ReviewVerdictFileRel), []byte(f.verdict), 0o644); err != nil {
			return ReviewSessionResult{}, err
		}
	}
	return ReviewSessionResult{RunID: f.runID, TurnSeq: f.turnSeq, ThreadID: f.threadID, RawOutput: f.raw}, nil
}

// capturingRecorder 捕获所有落库产物与事件，供断言。
type capturingRecorder struct {
	artifacts []ArtifactInput
	events    []capturedEvent
	nextID    int64
}

type capturedEvent struct {
	RunID   string
	Kind    string
	Message string
	Data    map[string]any
}

func (r *capturingRecorder) RecordArtifact(_ context.Context, a ArtifactInput) (int64, error) {
	r.nextID++
	r.artifacts = append(r.artifacts, a)
	return r.nextID, nil
}

func (r *capturingRecorder) AppendRunEvent(_ context.Context, runID, _ string, kind string, message string, data map[string]any) error {
	r.events = append(r.events, capturedEvent{RunID: runID, Kind: kind, Message: message, Data: data})
	return nil
}

func (r *capturingRecorder) artifactOf(kind string) *ArtifactInput {
	for i := range r.artifacts {
		if r.artifacts[i].Kind == kind {
			return &r.artifacts[i]
		}
	}
	return nil
}

func (r *capturingRecorder) eventOf(kind string) *capturedEvent {
	for i := range r.events {
		if r.events[i].Kind == kind {
			return &r.events[i]
		}
	}
	return nil
}

func TestBuildReviewPromptIncludesRawInputsAndTwoAxes(t *testing.T) {
	const diff = "diff --git a/x.txt b/x.txt\n+hello-diff"
	in := Input{
		Title: "做点事",
		Body:  "把 x.txt 改成 hello",
		Diff:  diff,
		Commands: []CommandResult{
			{Command: "cat x.txt", ExitCode: 0, Stdout: "RAW-STDOUT-XYZ", Stderr: "RAW-STDERR-ABC"},
		},
	}
	prompt := BuildReviewPrompt(in, "你是独立评审角色：双轴审查")
	for _, want := range []string{diff, "RAW-STDOUT-XYZ", "RAW-STDERR-ABC", "cat x.txt", ReviewVerdictFileRel,
		"requirements_met", "quality_ok", "双轴审查"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("评审提示词应原样包含 %q，实际缺：\n%s", want, prompt)
		}
	}
}

func TestParseReviewVerdict(t *testing.T) {
	cases := []struct {
		name     string
		raw      string
		wantPass bool
		wantErr  bool
	}{
		{name: "both ok", raw: `{"requirements_met":true,"quality_ok":true}`, wantPass: true},
		{name: "req missing", raw: `{"requirements_met":false,"quality_ok":true}`, wantPass: false},
		{name: "quality missing", raw: `{"requirements_met":true,"quality_ok":false}`, wantPass: false},
		{name: "missing axis field", raw: `{"requirements_met":true}`, wantErr: true},
		{name: "bad json", raw: `nope`, wantErr: true},
		{name: "wrong type", raw: `{"requirements_met":"yes","quality_ok":true}`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := ParseReviewVerdict([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("应报错，得到 %+v", v)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错：%v", err)
			}
			if v.Pass() != tc.wantPass {
				t.Fatalf("Pass()=%t，期望 %t（%+v）", v.Pass(), tc.wantPass, v)
			}
		})
	}
}

func TestReviewVerifyPassRecordsTwoAxesAndIndependentJudge(t *testing.T) {
	ws := t.TempDir()
	rec := &capturingRecorder{}
	const raw = "两轴都通过：需求已满足，质量达标。"
	rv := &Review{
		Role: "reviewer",
		Session: &fakeReviewSession{
			wsPath: ws, threadID: "review-thread", runID: "review-run", turnSeq: 2, raw: raw,
			verdict: `{"requirements_met":true,"requirements_reason":"加了 5","quality_ok":true,"quality_reason":"无 bug"}`,
		},
		Evidence: rec,
	}
	in := Input{IssueID: "file:1", ThreadID: "work-thread", WorkspacePath: ws, Diff: "DIFF-BODY",
		Commands: []CommandResult{{Command: "cat x", ExitCode: 0, Stdout: "STDOUT-BODY", Stderr: "STDERR-BODY"}}}

	res, err := rv.Verify(context.Background(), in)
	if err != nil {
		t.Fatalf("Verify 不应报错：%v", err)
	}
	if res.Verdict != VerdictPass {
		t.Fatalf("两轴都 true 应判 pass，得到 %q", res.Verdict)
	}
	if res.Judge != "review-thread" || res.Judge == in.ThreadID {
		t.Fatalf("判定者应是在独立会话的评审线程，且不等于干活线程 %q，得到 %q", in.ThreadID, res.Judge)
	}
	if res.RunID != "review-run" || res.TurnSeq != 2 {
		t.Fatalf("应记录评审回合作运行，得到 run=%q turn=%d", res.RunID, res.TurnSeq)
	}

	// 证据 stdout 是 diff+命令原文，stderr 是评审原文输出与双轴结论原文（非摘要）。
	art := rec.artifactOf(ArtifactReview)
	if art == nil {
		t.Fatal("应落一条 kind=review 的证据")
	}
	for _, want := range []string{"DIFF-BODY", "STDOUT-BODY", "STDERR-BODY", "exit 0"} {
		if !strings.Contains(art.Stdout, want) {
			t.Fatalf("证据 stdout 应原样含 %q，实际：\n%s", want, art.Stdout)
		}
	}
	for _, want := range []string{raw, "requirements_met", "review-thread", "work-thread"} {
		if !strings.Contains(art.Stderr, want) {
			t.Fatalf("证据 stderr 应含评审原文/两轴/线程，缺 %q，实际：\n%s", want, art.Stderr)
		}
	}

	// 运行历史事件含 judge/work_thread/independent/verdict/两轴。
	ev := rec.eventOf(RunEventReview)
	if ev == nil {
		t.Fatal("应落一条 review 事件")
	}
	if ev.Data["judge"] != "review-thread" || ev.Data["work_thread"] != "work-thread" {
		t.Fatalf("事件应含评审/干活线程，实际 %+v", ev.Data)
	}
	if ev.Data["independent"] != true {
		t.Fatalf("事件应标 independent=true，实际 %+v", ev.Data["independent"])
	}
	if ev.Data["verdict"] != "pass" {
		t.Fatalf("事件 verdict 应为 pass，实际 %+v", ev.Data["verdict"])
	}
	if _, ok := ev.Data["duration_ms"]; !ok {
		t.Fatalf("事件应含 duration_ms，实际 %+v", ev.Data)
	}
	// 验收②：两轴各自有明确判断，且以可查字段写进运行记录（不只塞在一句话里）。
	if ev.Data["requirements_met"] != true || ev.Data["quality_ok"] != true {
		t.Fatalf("事件应分别记两轴判断，实际 %+v", ev.Data)
	}
	if ev.Data["requirements_reason"] != "加了 5" || ev.Data["quality_reason"] != "无 bug" {
		t.Fatalf("事件应记两轴各自的判断依据原文，实际 %+v", ev.Data)
	}
	// 通过时不应触发回灌。
	if rec.eventOf(RunEventReviewRetry) != nil {
		t.Fatal("评审通过不应产生 review_retry 事件")
	}
}

// fakeReviewRetrier 记录被回灌的提示词，返回固定的重试回合信息。
type fakeReviewRetrier struct {
	prompt   string
	runID    string
	turnSeq  int
	threadID string
	err      error
}

func (f *fakeReviewRetrier) RetryAfterReview(_ context.Context, prompt string) (ReviewRetryResult, error) {
	f.prompt = prompt
	if f.err != nil {
		return ReviewRetryResult{}, f.err
	}
	return ReviewRetryResult{RunID: f.runID, TurnSeq: f.turnSeq, ThreadID: f.threadID}, nil
}

func TestReviewVerifyFailFeedsRawBackAndRetriesOriginalThread(t *testing.T) {
	ws := t.TempDir()
	rec := &capturingRecorder{}
	const raw = "需求未达成：answer.txt 是 3，要求是 5。质量尚可但结论不通过。"
	retrier := &fakeReviewRetrier{runID: "retry-run", turnSeq: 3, threadID: "work-thread"}
	rv := &Review{
		Role: "reviewer",
		Session: &fakeReviewSession{
			wsPath: ws, threadID: "review-thread", runID: "review-run", turnSeq: 2, raw: raw,
			verdict: `{"requirements_met":false,"requirements_reason":"answer=3 不是 5","quality_ok":true,"quality_reason":"改动本身干净"}`,
		},
		Retrier:  retrier,
		Evidence: rec,
	}
	in := Input{IssueID: "file:1", ThreadID: "work-thread", WorkspacePath: ws, Title: "answer.txt 必须是 5", Diff: "DIFF-BODY"}

	res, err := rv.Verify(context.Background(), in)
	if err != nil {
		t.Fatalf("Verify 不应报错：%v", err)
	}
	if res.Verdict != VerdictFail {
		t.Fatalf("需求轴未达成应判 fail，得到 %q", res.Verdict)
	}
	if !res.Blocking {
		t.Fatal("独立评审不通过应阻断（Blocking=true）")
	}
	// 回灌的提示词必须完整包含评审原文，且指向原线程续跑。
	if !strings.Contains(retrier.prompt, raw) {
		t.Fatalf("回灌给干活 agent 的提示词应原样包含评审原文，实际：\n%s", retrier.prompt)
	}
	// 回灌证据落档，供核对回灌内容。
	fb := rec.artifactOf(ArtifactReviewFeedback)
	if fb == nil {
		t.Fatal("应落一条 kind=review_feedback 的回灌证据")
	}
	if !strings.Contains(fb.Stdout, raw) {
		t.Fatalf("回灌证据应含评审原文，实际：\n%s", fb.Stdout)
	}
	// 重试事件记录原线程与重试回合。
	ev := rec.eventOf(RunEventReviewRetry)
	if ev == nil {
		t.Fatal("应落一条 review_retry 事件")
	}
	if ev.Data["retry_run_id"] != "retry-run" || ev.Data["retry_thread"] != "work-thread" {
		t.Fatalf("重试事件应含重试回合与原线程，实际 %+v", ev.Data)
	}
	if ev.Data["reviewer_thread"] != "review-thread" {
		t.Fatalf("重试事件应记录评审线程，实际 %+v", ev.Data)
	}
}

func TestReviewVerifyFailWithoutRetrierDoesNotRetry(t *testing.T) {
	ws := t.TempDir()
	rec := &capturingRecorder{}
	rv := &Review{
		Role: "reviewer",
		Session: &fakeReviewSession{
			wsPath: ws, threadID: "review-thread", runID: "review-run", turnSeq: 2, raw: "不达标",
			verdict: `{"requirements_met":true,"quality_ok":false,"quality_reason":"命令失败"}`,
		},
		Evidence: rec,
	}
	res, err := rv.Verify(context.Background(), Input{IssueID: "file:1", ThreadID: "work-thread", WorkspacePath: ws, Diff: "d"})
	if err != nil {
		t.Fatalf("Verify 不应报错：%v", err)
	}
	if res.Verdict != VerdictFail {
		t.Fatalf("质量轴未达成应判 fail，得到 %q", res.Verdict)
	}
	if rec.eventOf(RunEventReviewRetry) != nil {
		t.Fatal("无 Retrier 时不应产生回灌重试")
	}
}

func TestReviewVerifySessionErrorIsSoftFail(t *testing.T) {
	rec := &capturingRecorder{}
	rv := &Review{
		Role:     "reviewer",
		Session:  &fakeReviewSession{err: context.DeadlineExceeded},
		Evidence: rec,
	}
	res, err := rv.Verify(context.Background(), Input{IssueID: "file:1", ThreadID: "work", WorkspacePath: t.TempDir()})
	if err != nil {
		t.Fatalf("评审会话失败不应让 Verify 报错：%v", err)
	}
	if res.Verdict != VerdictSoftFail || res.Blocking {
		t.Fatalf("评审会话失败应软失败不阻断，得到 %q blocking=%t", res.Verdict, res.Blocking)
	}
}

func TestReviewVerifyFallsBackToRawOutputJSON(t *testing.T) {
	ws := t.TempDir() // 故意不写结论文件，只能从原始输出抽取 JSON
	rec := &capturingRecorder{}
	rv := &Review{
		Role: "reviewer",
		Session: &fakeReviewSession{
			wsPath: ws, threadID: "review-thread", runID: "review-run", turnSeq: 2,
			raw: "我的结论如下：\n```json\n{\"requirements_met\":true,\"quality_ok\":true}\n```\n以上。",
		},
		Evidence: rec,
	}
	res, err := rv.Verify(context.Background(), Input{IssueID: "file:1", ThreadID: "work", WorkspacePath: ws})
	if err != nil {
		t.Fatalf("Verify 不应报错：%v", err)
	}
	if res.Verdict != VerdictPass {
		t.Fatalf("应从原始输出抽取到双轴 JSON 判 pass，得到 %q（msg=%q）", res.Verdict, res.Message)
	}
}

// 事故拦阻：工作区在重试时复用，上一轮评审留下的结论文件必须在开跑前清掉。
// 否则本轮评审即使没写结论，也会读到上一轮的「通过」，把不合格改动盖章放行。
// 参考 Sortie internal/orchestrator/self_review.go:544（每轮评审前 RemoveSortieFile 清判定文件）。
func TestReviewVerifyIgnoresStaleVerdictFromPreviousRound(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".museloop"), 0o755); err != nil {
		t.Fatal(err)
	}
	// 上一轮评审留下的「两轴都通过」结论。
	if err := os.WriteFile(filepath.Join(ws, ReviewVerdictFileRel),
		[]byte(`{"requirements_met":true,"quality_ok":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := &capturingRecorder{}
	rv := &Review{
		Role: "reviewer",
		// 本轮评审跑完了，但既没写结论文件、也没在输出里给结论。
		Session:  &fakeReviewSession{wsPath: ws, threadID: "review-thread", runID: "review-run", turnSeq: 3, raw: "我看完了，但没给结论。"},
		Evidence: rec,
	}
	res, err := rv.Verify(context.Background(), Input{IssueID: "file:1", ThreadID: "work-thread", WorkspacePath: ws})
	if err != nil {
		t.Fatalf("Verify 不应报错：%v", err)
	}
	if res.Verdict == VerdictPass {
		t.Fatalf("本轮没给结论，绝不能拿上一轮残留的结论文件判 pass（msg=%q）", res.Message)
	}
	if res.Verdict != VerdictSoftFail {
		t.Fatalf("读不到本轮结论应按软失败留档，得到 %q", res.Verdict)
	}
}

// 事故拦阻：评审会话失败时调度侧已建好运行行并捕获了部分原文，
// 结果与事件必须挂在那个运行行上，否则这次失败的评审在运行历史里成了孤儿。
func TestReviewVerifySessionErrorKeepsRunAndEvidence(t *testing.T) {
	rec := &capturingRecorder{}
	rv := &Review{
		Role: "reviewer",
		Session: &fakeReviewSession{
			threadID: "review-thread", runID: "review-run", turnSeq: 2,
			raw: "评审跑到一半的原文", err: context.DeadlineExceeded,
		},
		Evidence: rec,
	}
	res, err := rv.Verify(context.Background(), Input{IssueID: "file:1", ThreadID: "work-thread", WorkspacePath: t.TempDir()})
	if err != nil {
		t.Fatalf("评审会话失败不应让 Verify 报错：%v", err)
	}
	if res.RunID != "review-run" {
		t.Fatalf("失败评审也应带上已建的运行行 ID，得到 %q", res.RunID)
	}
	ev := rec.eventOf(RunEventReview)
	if ev == nil {
		t.Fatal("失败评审也应落 review 事件")
	}
	if ev.RunID != "review-run" {
		t.Fatalf("review 事件应挂在评审运行行上，得到 %q", ev.RunID)
	}
	art := rec.artifactOf(ArtifactReview)
	if art == nil {
		t.Fatal("失败评审也应留证据（含已捕获原文），便于查为什么没结论")
	}
	if !strings.Contains(art.Stderr, "评审跑到一半的原文") {
		t.Fatalf("证据应含已捕获的评审原文，实际：\n%s", art.Stderr)
	}
}

// 验收③的前置：回灌提示词必须让 agent 把整改提交推到远端，
// 否则第二个提交只留在本地工作区，PR 上永远看不到。
func TestBuildReviewFeedbackPromptAsksForCommitAndPush(t *testing.T) {
	in := Input{Title: "answer.txt 必须是 5", Body: "内容一行 5"}
	prompt := BuildReviewFeedbackPrompt(in, "reviewer", "评审原文：answer=3 不是 5",
		ReviewVerdict{RequirementsMet: false, QualityOK: true})
	for _, want := range []string{"git push", "评审原文：answer=3 不是 5", "commit"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("回灌提示词应含 %q（提交并推送才能让 PR 出现第二个提交），实际：\n%s", want, prompt)
		}
	}
}
