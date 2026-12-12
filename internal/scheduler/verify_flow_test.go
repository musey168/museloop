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
	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/verify"
	"github.com/musey168/museloop/internal/workspace"
)

func TestGitDiffRawIncludesChangesExcludingMuseloop(t *testing.T) {
	repo := t.TempDir()
	runGit(t, repo, "init", "-q")
	runGit(t, repo, "config", "user.email", "a@b.c")
	runGit(t, repo, "config", "user.name", "a")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-q", "-m", "init")
	base := runGit(t, repo, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "answer.txt"), []byte("VALUE-42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".museloop"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".museloop", "self_review.json"), []byte(`{"verdict":"pass"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	diff := gitDiffRaw(context.Background(), repo, base)
	if !strings.Contains(diff, "VALUE-42") || !strings.Contains(diff, "answer.txt") {
		t.Fatalf("diff 应包含新文件改动，实际：\n%s", diff)
	}
	if strings.Contains(diff, "self_review.json") {
		t.Fatalf("diff 不应包含 .museloop 控制目录内容，实际：\n%s", diff)
	}
}

func TestCollectKeyCommandOutputsCapturesRaw(t *testing.T) {
	dir := t.TempDir()
	res := collectKeyCommandOutputs(context.Background(), dir, []string{"sh -c 'echo OUT-X; echo ERR-Y >&2; exit 3'"})
	if len(res) != 1 {
		t.Fatalf("应采集 1 条命令结果，得到 %d", len(res))
	}
	r := res[0]
	if r.ExitCode != 3 {
		t.Fatalf("退出码应为 3，得到 %d", r.ExitCode)
	}
	if !strings.Contains(r.Stdout, "OUT-X") || !strings.Contains(r.Stderr, "ERR-Y") {
		t.Fatalf("stdout/stderr 应原样捕获，得到 stdout=%q stderr=%q", r.Stdout, r.Stderr)
	}
}

// seedVerifyIssue 建一张真工单并认领，返回详情。
func seedVerifyIssue(t *testing.T, st *store.Store, id, body string) store.IssueDetail {
	t.Helper()
	ctx := context.Background()
	if _, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: id, Title: id, Body: body, State: "todo"}, Source: "file", WorkType: "code",
	}); err != nil {
		t.Fatalf("建工单失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, "file:"+id, "e2e", time.Minute); err != nil {
		t.Fatalf("认领失败：%v", err)
	}
	d, err := st.GetIssue(ctx, "file:"+id)
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	return d
}

// runChainWithFakeVerdict 用假 driver 跑一遍四层链，假 driver 在评审回合写指定判定。
func runChainWithFakeVerdict(t *testing.T, st *store.Store, d store.IssueDetail, ws, verdictJSON string) ([]verify.Result, error) {
	t.Helper()
	ctx := context.Background()
	fake := harnesstest.New()
	if err := fake.Start(ctx); err != nil {
		t.Fatal(err)
	}
	fake.OnTurn = func(p string) error {
		if err := os.MkdirAll(filepath.Join(p, ".museloop"), 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(p, verify.VerdictFileRel), []byte(verdictJSON), 0o644)
	}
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
	cfg := RunOneConfig{
		Store:        st,
		Provider:     workspace.CodexProvider{Name: "fake", Model: "fake"},
		GateCommands: []string{"sh -c 'echo KEY-CMD-OUT'"},
	}
	return cfg.runVerifyChain(ctx, fake, d, ws, "HEAD", firstRun, thread)
}

func TestRunVerifyChainPassContinuesAllLayersAndRecords(t *testing.T) {
	st := openStore(t)
	d := seedVerifyIssue(t, st, "ve-pass", "把开关设成 1")
	ws := t.TempDir()
	results, err := runChainWithFakeVerdict(t, st, d, ws, `{"verdict":"pass","message":"ok"}`)
	if err != nil {
		t.Fatalf("跑链失败：%v", err)
	}
	if len(results) != 4 {
		t.Fatalf("四层骨架应跑出 4 条结果，得到 %d", len(results))
	}
	if results[0].Layer != verify.LayerSelfReview || results[0].Verdict != verify.VerdictPass {
		t.Fatalf("第一层应为自审且 pass，得到 %+v", results[0])
	}
	if results[0].Judge == "" || results[0].TurnSeq == 0 || results[0].RunID == "" {
		t.Fatalf("自审结果应带判定者/回合/运行 ID，得到 %+v", results[0])
	}

	// 运行历史可查判定者/结论/耗时。
	ctx := context.Background()
	events, err := st.ListRunEvents(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, e := range events {
		if e.Kind != verify.RunEventSelfReview {
			continue
		}
		found = true
		var data map[string]any
		if err := json.Unmarshal([]byte(e.Data), &data); err != nil {
			t.Fatalf("自审事件 data 非合法 JSON：%v", err)
		}
		if data["verdict"] != "pass" || data["judge"] == "" {
			t.Fatalf("事件应含 verdict/judge，实际 %+v", data)
		}
		if _, ok := data["duration_ms"]; !ok {
			t.Fatalf("事件应含 duration_ms，实际 %+v", data)
		}
	}
	if !found {
		t.Fatal("运行历史应含 self_review 事件")
	}

	// 证据产物应落库。
	arts, err := st.ListArtifacts(ctx, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	var hasArtifact bool
	for _, a := range arts {
		if a.Kind == verify.ArtifactSelfReview {
			hasArtifact = true
		}
	}
	if !hasArtifact {
		t.Fatal("应落一条 kind=self_review 的证据产物")
	}
}

func TestRunVerifyChainFailStillContinuesAndIssueNotFailed(t *testing.T) {
	st := openStore(t)
	d := seedVerifyIssue(t, st, "ve-fail", "把开关设成 1")
	ws := t.TempDir()
	results, err := runChainWithFakeVerdict(t, st, d, ws, `{"verdict":"fail","message":"明显有问题"}`)
	if err != nil {
		t.Fatalf("自审 fail 不应让跑链报错：%v", err)
	}
	if results[0].Verdict != verify.VerdictFail {
		t.Fatalf("应如实记为 fail，得到 %q", results[0].Verdict)
	}
	if results[0].Blocking {
		t.Fatal("自审 fail 不应阻断")
	}
	if len(results) != 4 {
		t.Fatalf("自审 fail 应继续跑完后续层（4 条结果），得到 %d", len(results))
	}
	// 票状态不应因自审失败而变成 failed。
	gi, err := st.GetIssue(context.Background(), d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if gi.Status == "failed" {
		t.Fatalf("自审失败不应把票置为 failed，实际 %q", gi.Status)
	}
}
