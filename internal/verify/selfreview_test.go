package verify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildSelfReviewPromptIncludesRawDiffAndOutput(t *testing.T) {
	const diff = "diff --git a/x.txt b/x.txt\n+hello-world-diff"
	in := Input{
		Title: "改点东西",
		Body:  "把 x.txt 加上 hello",
		Diff:  diff,
		Commands: []CommandResult{
			{Command: "cat x.txt", ExitCode: 0, Stdout: "RAW-STDOUT-XYZ", Stderr: "RAW-STDERR-ABC"},
		},
	}
	prompt := BuildSelfReviewPrompt(in)
	for _, want := range []string{diff, "RAW-STDOUT-XYZ", "RAW-STDERR-ABC", "cat x.txt", VerdictFileRel} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("自审提示词应原样包含 %q，实际缺：\n%s", want, prompt)
		}
	}
}

func TestParseSelfReviewVerdict(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    Verdict
		wantErr bool
	}{
		{name: "pass", raw: `{"verdict":"pass","message":"ok"}`, want: VerdictPass},
		{name: "fail", raw: `{"verdict":"FAIL","message":"bug"}`, want: VerdictFail},
		{name: "soft", raw: `{"verdict":" soft_fail "}`, want: VerdictSoftFail},
		{name: "invalid verdict", raw: `{"verdict":"maybe"}`, wantErr: true},
		{name: "bad json", raw: `not json`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _, err := ParseSelfReviewVerdict([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("应报错，得到 verdict=%q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错：%v", err)
			}
			if got != tc.want {
				t.Fatalf("verdict=%q，期望 %q", got, tc.want)
			}
		})
	}
}

// fakeTurn 在评审回合里把判定文件写进工作区，返回固定运行 ID 与回合序号。
type fakeTurn struct {
	wsPath  string
	verdict string
	runID   string
	turnSeq int
	err     error
}

func (f *fakeTurn) RunReviewTurn(context.Context, string) (string, int, error) {
	if f.err != nil {
		return f.runID, 0, f.err
	}
	if f.verdict == "" {
		return f.runID, f.turnSeq, nil
	}
	if err := os.MkdirAll(filepath.Join(f.wsPath, ".museloop"), 0o755); err != nil {
		return f.runID, 0, err
	}
	if err := os.WriteFile(filepath.Join(f.wsPath, VerdictFileRel), []byte(f.verdict), 0o644); err != nil {
		return f.runID, 0, err
	}
	return f.runID, f.turnSeq, nil
}

// fakeRecorder 捕获落库的产物与事件，供断言。
type fakeRecorder struct {
	artifact *ArtifactInput
	event    map[string]any
	eventMsg string
	eventRun string
}

func (r *fakeRecorder) RecordArtifact(_ context.Context, a ArtifactInput) (int64, error) {
	cp := a
	r.artifact = &cp
	return 99, nil
}

func (r *fakeRecorder) AppendRunEvent(_ context.Context, runID, _ string, _ string, message string, data map[string]any) error {
	r.event = data
	r.eventMsg = message
	r.eventRun = runID
	return nil
}

func TestSelfReviewVerifyRecordsRawEvidenceAndVerdict(t *testing.T) {
	ws := t.TempDir()
	const diff = "diff --git a/x b/x\n+the-diff-body"
	rec := &fakeRecorder{}
	sr := &SelfReview{
		Turn:     &fakeTurn{wsPath: ws, verdict: `{"verdict":"pass","message":"看着没问题"}`, runID: "run-2", turnSeq: 2},
		Evidence: rec,
	}
	in := Input{
		IssueID: "file:1", ThreadID: "thread-A", WorkspacePath: ws, Diff: diff,
		Commands: []CommandResult{{Command: "cat x", ExitCode: 0, Stdout: "STDOUT-BODY", Stderr: "STDERR-BODY"}},
	}
	res, err := sr.Verify(context.Background(), in)
	if err != nil {
		t.Fatalf("Verify 不应报错：%v", err)
	}
	if res.Verdict != VerdictPass {
		t.Fatalf("判定应为 pass，得到 %q", res.Verdict)
	}
	if res.Judge != "thread-A" {
		t.Fatalf("判定者应为干活线程 thread-A，得到 %q", res.Judge)
	}
	if res.Blocking {
		t.Fatalf("自审层不应阻断")
	}
	if res.TurnSeq != 2 || res.RunID != "run-2" {
		t.Fatalf("回合序号/运行 ID 记录错：%d / %s", res.TurnSeq, res.RunID)
	}
	if len(res.Evidence) != 1 || res.Evidence[0].ID != 99 {
		t.Fatalf("应有一条证据指向产物 99，得到 %+v", res.Evidence)
	}
	if rec.artifact == nil {
		t.Fatal("应落一条证据产物")
	}
	// 证据里必须是 diff 与命令输出原文，不是二次摘要。
	for _, want := range []string{diff, "STDOUT-BODY", "STDERR-BODY", "exit 0"} {
		if !strings.Contains(rec.artifact.Stdout, want) {
			t.Fatalf("证据 stdout 应原样包含 %q，实际：\n%s", want, rec.artifact.Stdout)
		}
	}
	if !strings.Contains(rec.artifact.Stderr, "pass") || !strings.Contains(rec.artifact.Stderr, "看着没问题") {
		t.Fatalf("证据 stderr 应含原始判定，实际：\n%s", rec.artifact.Stderr)
	}
	// 运行历史事件应含判定者、结论、耗时。
	if rec.event["judge"] != "thread-A" || rec.event["verdict"] != "pass" {
		t.Fatalf("事件应含 judge/verdict，实际 %+v", rec.event)
	}
	if _, ok := rec.event["duration_ms"]; !ok {
		t.Fatalf("事件应含 duration_ms，实际 %+v", rec.event)
	}
}

func TestSelfReviewNonPassDoesNotBlock(t *testing.T) {
	ws := t.TempDir()
	sr := &SelfReview{
		Turn:     &fakeTurn{wsPath: ws, verdict: `{"verdict":"fail","message":"有 bug"}`, runID: "run-3", turnSeq: 3},
		Evidence: &fakeRecorder{},
	}
	res, err := sr.Verify(context.Background(), Input{IssueID: "file:1", ThreadID: "t", WorkspacePath: ws, Diff: "d"})
	if err != nil {
		t.Fatalf("Verify 不应报错：%v", err)
	}
	if res.Verdict != VerdictFail {
		t.Fatalf("应如实记为 fail，得到 %q", res.Verdict)
	}
	if res.Blocking {
		t.Fatalf("自审 fail 也必须按软失败不阻断")
	}
}

func TestSelfReviewMissingVerdictFallsBackToSoftFail(t *testing.T) {
	ws := t.TempDir()
	// 回合成功但没写判定文件。
	sr := &SelfReview{
		Turn:     &fakeTurn{wsPath: ws, runID: "run-4", turnSeq: 4, err: nil},
		Evidence: &fakeRecorder{},
	}
	res, err := sr.Verify(context.Background(), Input{IssueID: "file:1", ThreadID: "t", WorkspacePath: ws, Diff: "d"})
	if err != nil {
		t.Fatalf("Verify 不应报错：%v", err)
	}
	if res.Verdict != VerdictSoftFail {
		t.Fatalf("缺判定文件应退化为 soft_fail，得到 %q", res.Verdict)
	}
	if res.Blocking {
		t.Fatalf("soft_fail 不阻断")
	}
}
