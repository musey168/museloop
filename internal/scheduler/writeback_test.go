// @requires-live 依赖节点 git：用真 SQLite + httptest 假 GitHub 平台，验证 #81「引擎动作回到平台」：
// 回合进 waiting_human / failed 后把状态标签与一条评论写回 GitHub；写回失败只留事件、不改本地状态。
package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/tracker"
	"github.com/musey168/museloop/internal/tracker/github"
)

// writebackRecorder 记录写回 GitHub 的 PATCH / 评论请求；fail=true 时一律 500，模拟平台不可写。
type writebackRecorder struct {
	mu            sync.Mutex
	fail          bool
	patchBodies   []map[string]string
	commentBodies []string
}

func (f *writebackRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	const issue = "/repos/o/r/issues/42"
	switch {
	case r.Method == http.MethodPatch && r.URL.Path == issue:
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.patchBodies = append(f.patchBodies, b)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"number": 42, "state": b["state"]})
	case r.Method == http.MethodPost && r.URL.Path == issue+"/comments":
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.commentBodies = append(f.commentBodies, b["body"])
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":999}`))
	case r.Method == http.MethodPost && r.URL.Path == "/repos/o/r/labels":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"name":"label"}`))
	case r.Method == http.MethodGet && r.URL.Path == issue+"/labels":
		_, _ = w.Write([]byte(`[]`))
	case r.Method == http.MethodPost && r.URL.Path == issue+"/labels":
		_, _ = w.Write([]byte(`[]`))
	default:
		http.NotFound(w, r)
	}
}

func githubWriter(t *testing.T, baseURL string) tracker.Writer {
	t.Helper()
	a, err := github.NewAdapter(github.Config{Owner: "o", Repo: "r", BaseURL: baseURL, Token: "test-token"})
	if err != nil {
		t.Fatalf("建 GitHub 适配器失败：%v", err)
	}
	return a
}

// newGitHubIssue 落一张 github 票并认领它，返回主键与一个写好合法交接的工作区目录。
func newGitHubIssue(t *testing.T, st *store.Store) (string, string) {
	t.Helper()
	ctx := context.Background()
	id, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "o/r#42", Title: "云端票", State: "open", Extra: map[string]any{}},
		Source: "github",
	})
	if err != nil {
		t.Fatalf("落 github 票失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, id, "loop", time.Minute); err != nil {
		t.Fatalf("认领失败：%v", err)
	}
	wsPath := t.TempDir()
	if err := writeHandoff(t, wsPath, `{"pr_number":321,"repo":"https://github.com/o/r","branch":"feat-42-x"}`); err != nil {
		t.Fatalf("写交接失败：%v", err)
	}
	return id, wsPath
}

// TestAdvanceHandoffWritesBackToGitHub：进 waiting_human 后 PATCH 状态、POST 评论都被调用，评论含 PR 信息。
func TestAdvanceHandoffWritesBackToGitHub(t *testing.T) {
	ctx := context.Background()
	rec := &writebackRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	st := openStore(t)
	id, wsPath := newGitHubIssue(t, st)
	writers := map[string]tracker.Writer{"github": githubWriter(t, srv.URL)}

	h, err := advanceHandoff(ctx, st, writers, nil, id, wsPath)
	if err != nil {
		t.Fatalf("推进待确认失败：%v", err)
	}
	if sum := handoffSummary(h); !strings.Contains(sum, "321") {
		t.Errorf("交接摘要应含 PR 号 321，得到 %q", sum)
	}
	gi, _ := st.GetIssue(ctx, id)
	if gi.Status != "waiting_human" {
		t.Fatalf("本地状态应为 waiting_human，得到 %q", gi.Status)
	}

	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.patchBodies) == 0 || rec.patchBodies[0]["state"] != "open" {
		t.Errorf("应向 GitHub PATCH 状态（waiting_human 重开为 open），实际 %+v", rec.patchBodies)
	}
	if len(rec.commentBodies) != 1 || !strings.Contains(rec.commentBodies[0], "321") {
		t.Errorf("应写回 1 条含 PR 号的评论，实际 %+v", rec.commentBodies)
	}
	t.Logf("写回成功：patch=%+v comment=%q", rec.patchBodies, rec.commentBodies)
}

// TestFailIssueWritesBackReason：进 failed 后写回失败状态与原因评论。
func TestFailIssueWritesBackReason(t *testing.T) {
	ctx := context.Background()
	rec := &writebackRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	st := openStore(t)
	id, _ := newGitHubIssue(t, st)
	writers := map[string]tracker.Writer{"github": githubWriter(t, srv.URL)}

	const reason = "门禁失败：exit 7"
	if err := failIssue(ctx, st, writers, nil, id, reason); err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("failIssue 应返回失败原因，得到 %v", err)
	}
	gi, _ := st.GetIssue(ctx, id)
	if gi.Status != "failed" {
		t.Fatalf("本地状态应为 failed，得到 %q", gi.Status)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.commentBodies) != 1 || !strings.Contains(rec.commentBodies[0], reason) {
		t.Errorf("写完的评论应含失败原因，实际 %+v", rec.commentBodies)
	}
	t.Logf("失败写回：comment=%q", rec.commentBodies)
}

// TestWritebackFailureKeepsLocalState：平台写回失败时本地状态照常推进，并留下可见的写回失败事件。
func TestWritebackFailureKeepsLocalState(t *testing.T) {
	ctx := context.Background()
	rec := &writebackRecorder{fail: true}
	srv := httptest.NewServer(rec)
	defer srv.Close()

	st := openStore(t)
	id, wsPath := newGitHubIssue(t, st)
	writers := map[string]tracker.Writer{"github": githubWriter(t, srv.URL)}

	if _, err := advanceHandoff(ctx, st, writers, nil, id, wsPath); err != nil {
		t.Fatalf("写回失败不应让本地推进失败：%v", err)
	}
	gi, _ := st.GetIssue(ctx, id)
	if gi.Status != "waiting_human" {
		t.Fatalf("写回失败后本地状态应仍为 waiting_human，得到 %q", gi.Status)
	}
	events, _ := st.ListRunEvents(ctx, id)
	if !anyEventContains(events, "写回状态到 github 失败") {
		t.Errorf("应留下写回失败的可见事件，实际 %+v", events)
	}
	t.Logf("写回失败但本地状态不变：状态=%s", gi.Status)
}

// recordingWriter 记录 WriteState / WriteComment 的调用，供多仓库、单源兜底、无匹配三路测试断言命中哪个写回器。
type recordingWriter struct {
	mu       sync.Mutex
	states   []string
	comments []string
}

func (w *recordingWriter) WriteState(_ context.Context, id, state string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.states = append(w.states, id+"#"+state)
	return nil
}

func (w *recordingWriter) WriteComment(_ context.Context, id, body string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.comments = append(w.comments, id+"#"+body)
	return "c1", nil
}

func (w *recordingWriter) called() (states, comments int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.states), len(w.comments)
}

// newGitHubIssueAt 落一张指定仓库地址、来源 github 的票，写一份合法代码交接并认领；返回主键与工作区。
func newGitHubIssueAt(t *testing.T, st *store.Store, id, repoURL string) (string, string) {
	t.Helper()
	ctx := context.Background()
	issueID, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: id, Title: "云端票", State: "open", RepoURL: repoURL, Extra: map[string]any{}},
		Source: "github",
	})
	if err != nil {
		t.Fatalf("落 github 票失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, issueID, "loop", time.Minute); err != nil {
		t.Fatalf("认领失败：%v", err)
	}
	wsPath := t.TempDir()
	if err := writeHandoff(t, wsPath, `{"pr_number":7,"repo":"`+repoURL+`","branch":"feat-x"}`); err != nil {
		t.Fatalf("写交接失败：%v", err)
	}
	return issueID, wsPath
}

// TestWritebackSingleSourceFallback：只配 Writers、无 RepoWriters 命中时按来源兜底写回。
func TestWritebackSingleSourceFallback(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	id, wsPath := newGitHubIssueAt(t, st, "o/r#1", "https://github.com/o/r")
	w := &recordingWriter{}

	if _, err := advanceHandoff(ctx, st, map[string]tracker.Writer{"github": w}, nil, id, wsPath); err != nil {
		t.Fatalf("推进待确认失败：%v", err)
	}
	if states, comments := w.called(); states != 1 || comments != 1 {
		t.Fatalf("单源兜底应各调用一次，得到 state=%d comment=%d", states, comments)
	}
}

// TestWritebackMultiRepoPicksByRepo：多仓库时按票的仓库地址命中正确写回器，另一个不被调用。
func TestWritebackMultiRepoPicksByRepo(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const repoA = "https://github.com/o/a"
	const repoB = "https://github.com/o/b"
	id, wsPath := newGitHubIssueAt(t, st, "o/a#1", repoA)
	wA, wB := &recordingWriter{}, &recordingWriter{}
	repoWriters := map[string]tracker.Writer{
		repo.NormalizeRemote(repoA): wA,
		repo.NormalizeRemote(repoB): wB,
	}

	if _, err := advanceHandoff(ctx, st, nil, repoWriters, id, wsPath); err != nil {
		t.Fatalf("推进待确认失败：%v", err)
	}
	if aStates, _ := wA.called(); aStates != 1 {
		t.Errorf("票据仓库 A 应命中 wA 写回一次，得到 %d", aStates)
	}
	if bStates, bComments := wB.called(); bStates != 0 || bComments != 0 {
		t.Errorf("仓库 B 的写回器不该被调用，得到 state=%d comment=%d", bStates, bComments)
	}
}

// TestWritebackGitLabPicksByRepo：GitLab 来源也按仓库地址命中 RepoWriters（不是只认 github）。
func TestWritebackGitLabPicksByRepo(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const repoURL = "https://gitlab.example.com/o/r"
	issueID, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "gitlab.example.com/o/r#7", Title: "GitLab 票", State: "open", RepoURL: repoURL, Extra: map[string]any{}},
		Source: gitlabSource,
	})
	if err != nil {
		t.Fatalf("落 GitLab 票失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, issueID, "loop", time.Minute); err != nil {
		t.Fatalf("认领失败：%v", err)
	}
	wsPath := t.TempDir()
	if err := writeHandoff(t, wsPath, `{"pr_number":7,"repo":"`+repoURL+`","branch":"feat-x"}`); err != nil {
		t.Fatalf("写交接失败：%v", err)
	}

	w := &recordingWriter{}
	repoWriters := map[string]tracker.Writer{repo.NormalizeRemote(repoURL): w}
	if _, err := advanceHandoff(ctx, st, nil, repoWriters, issueID, wsPath); err != nil {
		t.Fatalf("推进待确认失败：%v", err)
	}
	if states, comments := w.called(); states != 1 || comments != 1 {
		t.Fatalf("GitLab 票应各写回一次，得到 state=%d comment=%d", states, comments)
	}
}

// TestWritebackNoMatchRecordsEvent：有写回目标但都不命中时记一条可见事件，且不调用任何写回器。
func TestWritebackNoMatchRecordsEvent(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	id, wsPath := newGitHubIssueAt(t, st, "o/a#1", "https://github.com/o/a")
	wOther := &recordingWriter{}
	// 只登记仓库 B 的写回器；票在仓库 A，来源也不在 Writers 里 → 无匹配。
	repoWriters := map[string]tracker.Writer{
		repo.NormalizeRemote("https://github.com/o/b"): wOther,
	}

	if _, err := advanceHandoff(ctx, st, nil, repoWriters, id, wsPath); err != nil {
		t.Fatalf("无匹配也应正常推进本地状态：%v", err)
	}
	if states, comments := wOther.called(); states != 0 || comments != 0 {
		t.Errorf("无匹配时不该调用任何写回器，得到 state=%d comment=%d", states, comments)
	}
	events, _ := st.ListRunEvents(ctx, id)
	if !anyEventContains(events, "无匹配写回器") {
		t.Errorf("无匹配应留下可见事件，实际 %+v", events)
	}
	gi, _ := st.GetIssue(ctx, id)
	if gi.Status != "waiting_human" {
		t.Fatalf("无匹配不影响本地状态推进，应为 waiting_human，得到 %q", gi.Status)
	}
}

// TestWritebackSkipsFileSourceEvenIfRepoMatches：文件型票即使仓库地址命中某个 GitHub 仓库，也绝不写回
// 远端（否则会拿本地票号误改 GitHub issue），且不刷「无匹配」事件。
func TestWritebackSkipsFileSourceEvenIfRepoMatches(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const repoURL = "https://github.com/o/a"
	issueID, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "77", Title: "本地票", State: "todo", RepoURL: repoURL, Extra: map[string]any{}},
		Source: "file",
	})
	if err != nil {
		t.Fatalf("落文件型票失败：%v", err)
	}
	if _, err := st.ClaimIssue(ctx, issueID, "loop", time.Minute); err != nil {
		t.Fatalf("认领失败：%v", err)
	}
	wsPath := t.TempDir()
	if err := writeHandoff(t, wsPath, `{"pr_number":7,"repo":"`+repoURL+`","branch":"feat-x"}`); err != nil {
		t.Fatalf("写交接失败：%v", err)
	}
	w := &recordingWriter{}
	repoWriters := map[string]tracker.Writer{repo.NormalizeRemote(repoURL): w}

	if _, err := advanceHandoff(ctx, st, nil, repoWriters, issueID, wsPath); err != nil {
		t.Fatalf("推进待确认失败：%v", err)
	}
	if states, comments := w.called(); states != 0 || comments != 0 {
		t.Errorf("文件型票不该写回 GitHub，得到 state=%d comment=%d", states, comments)
	}
	events, _ := st.ListRunEvents(ctx, issueID)
	if anyEventContains(events, "无匹配写回器") {
		t.Errorf("文件型票不该刷「无匹配」事件，实际 %+v", events)
	}
}
