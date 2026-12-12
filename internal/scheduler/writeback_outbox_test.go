// @requires-live 依赖节点 git：用真 SQLite 验证 #81 P2 写回 outbox 的入队、退避重试、达上限停止与启动补偿。
package scheduler

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/tracker"
)

// failingWriter 的每次写回都返回错误，用于验证退避重试与停止。
type failingWriter struct {
	mu    sync.Mutex
	calls int
}

func (w *failingWriter) WriteState(context.Context, string, string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	return errors.New("平台 500")
}

func (w *failingWriter) WriteComment(context.Context, string, string) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.calls++
	return "", errors.New("平台 500")
}

func (w *failingWriter) callCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.calls
}

// seedGithubForOutbox 落一张 github 票并直接设定内部状态（不写回、不认领），供 outbox 用例构造场景。
func seedGithubForOutbox(t *testing.T, st *store.Store, ident, repoURL, status string) string {
	t.Helper()
	id, err := st.SyncIssue(context.Background(), store.IssueInput{
		Ticket: model.Ticket{ID: ident, Title: "云端票 " + ident, State: "open", RepoURL: repoURL, Extra: map[string]any{}},
		Source: githubSource,
		Status: status,
	})
	if err != nil {
		t.Fatalf("落 github 票 %s 失败：%v", ident, err)
	}
	return id
}

func mustEnqueue(t *testing.T, st *store.Store, id, repoURL, state string, at time.Time) {
	t.Helper()
	if err := st.EnqueueWriteback(context.Background(), store.WritebackOutbox{
		IssueID: id, Source: githubSource, Repo: repoURL, IssueIdentifier: "#outbox",
		State: state, Detail: "PR #7", NextAttemptAt: at,
	}); err != nil {
		t.Fatalf("入队失败：%v", err)
	}
}

// TestWritebackOutboxProcessDueSuccess：入队 → tick 处理 → 写回成功标记 done，不再到期。
func TestWritebackOutboxProcessDueSuccess(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const repoURL = "https://github.com/o/r"
	id := seedGithubForOutbox(t, st, "o/r#1", repoURL, "waiting_human")
	now := time.Now()
	mustEnqueue(t, st, id, repoURL, "waiting_human", now.Add(-time.Second))

	w := &recordingWriter{}
	done, failed, err := processDueWritebacks(ctx, st, map[string]tracker.Writer{githubSource: w}, nil, now, defaultOutboxConfig())
	if err != nil || done != 1 || failed != 0 {
		t.Fatalf("应成功处理 1 条：done=%d failed=%d err=%v", done, failed, err)
	}
	if s, c := w.called(); s != 1 || c != 1 {
		t.Fatalf("应各写回一次：state=%d comment=%d", s, c)
	}
	got, ok, _ := st.GetWriteback(ctx, id)
	if !ok || got.Status != store.WritebackDone {
		t.Fatalf("写回成功应标记 done，得到 %+v ok=%v", got, ok)
	}
	if due, _ := st.ListDueWritebacks(ctx, now.Add(time.Hour), 10); len(due) != 0 {
		t.Fatalf("done 后不应再到期，得到 %+v", due)
	}
}

// TestWritebackOutboxFailureBacksOffAndGrows：失败 → attempts++、退避后重试，attempts 持续增长。
func TestWritebackOutboxFailureBacksOffAndGrows(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const repoURL = "https://github.com/o/r"
	id := seedGithubForOutbox(t, st, "o/r#2", repoURL, "waiting_human")
	now := time.Now()
	mustEnqueue(t, st, id, repoURL, "waiting_human", now.Add(-time.Second))

	fw := &failingWriter{}
	writers := map[string]tracker.Writer{githubSource: fw}
	cfg := outboxConfig{MaxAttempts: 5, BaseBackoff: time.Minute, MaxBackoff: time.Hour}

	if _, failed, _ := processDueWritebacks(ctx, st, writers, nil, now, cfg); failed != 1 {
		t.Fatalf("首次应失败 1 条")
	}
	got, _, _ := st.GetWriteback(ctx, id)
	if got.Attempts != 1 || got.Status != store.WritebackPending {
		t.Fatalf("首次失败后应 pending/attempts=1，得到 %+v", got)
	}
	firstNext := got.NextAttemptAt

	// 同一时刻再跑：未到期，不处理，attempts 不变。
	if done, failed, _ := processDueWritebacks(ctx, st, writers, nil, now, cfg); done != 0 || failed != 0 {
		t.Fatalf("未到期不应处理：done=%d failed=%d", done, failed)
	}
	if got, _, _ = st.GetWriteback(ctx, id); got.Attempts != 1 {
		t.Fatalf("未到期不应增长 attempts，得到 %d", got.Attempts)
	}

	// 到了退避时间：第 2 次失败，attempts=2，下次退避更晚。
	at := firstNext.Add(time.Second)
	if _, failed, _ := processDueWritebacks(ctx, st, writers, nil, at, cfg); failed != 1 {
		t.Fatalf("到期后应重试失败 1 条")
	}
	got, _, _ = st.GetWriteback(ctx, id)
	if got.Attempts != 2 {
		t.Fatalf("第 2 次失败后 attempts 应为 2，得到 %d", got.Attempts)
	}
	if !got.NextAttemptAt.After(firstNext) {
		t.Fatalf("退避应增长：first=%v next=%v", firstNext, got.NextAttemptAt)
	}
}

// TestWritebackOutboxStopsAtLimit：失败达上限后标 dead、留「停止重试」可见事件，且不再重试。
func TestWritebackOutboxStopsAtLimit(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const repoURL = "https://github.com/o/r"
	id := seedGithubForOutbox(t, st, "o/r#3", repoURL, "waiting_human")
	now := time.Now()
	mustEnqueue(t, st, id, repoURL, "waiting_human", now.Add(-time.Second))

	fw := &failingWriter{}
	writers := map[string]tracker.Writer{githubSource: fw}
	cfg := outboxConfig{MaxAttempts: 3, BaseBackoff: time.Minute, MaxBackoff: time.Hour}

	for i := 0; i < 5; i++ {
		_, _, _ = processDueWritebacks(ctx, st, writers, nil, now, cfg)
		got, _, _ := st.GetWriteback(ctx, id)
		if got.Status == store.WritebackDead {
			break
		}
		now = got.NextAttemptAt.Add(time.Second)
	}
	got, _, _ := st.GetWriteback(ctx, id)
	if got.Status != store.WritebackDead || got.Attempts != 3 {
		t.Fatalf("达上限应 dead 且 attempts=3，得到 %+v", got)
	}
	events, _ := st.ListRunEvents(ctx, id)
	if !anyEventContains(events, "停止重试") {
		t.Fatalf("应留下「停止重试」可见事件，实际 %+v", events)
	}
	// dead 之后即便时间再晚也不再处理。
	if done, failed, _ := processDueWritebacks(ctx, st, writers, nil, now.Add(100*time.Hour), cfg); done != 0 || failed != 0 {
		t.Fatalf("dead 后不应再处理：done=%d failed=%d", done, failed)
	}
	if got, _, _ = st.GetWriteback(ctx, id); got.Attempts != 3 {
		t.Fatalf("dead 后 attempts 不应再增长，得到 %d", got.Attempts)
	}
}

// TestReconcileWritebackOutboxFillsGaps：启动补偿补上「状态已推进但没写回」的 GitHub 票；
// 已写回（done）的票、文件型票都不动。
func TestReconcileWritebackOutboxFillsGaps(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const repoURL = "https://github.com/o/r"

	waiting := seedGithubForOutbox(t, st, "o/r#10", repoURL, "waiting_human")
	failed := seedGithubForOutbox(t, st, "o/r#11", repoURL, "todo")
	if err := st.MarkFailed(ctx, failed, "门禁失败：exit 7"); err != nil {
		t.Fatalf("标失败失败：%v", err)
	}
	doneAlready := seedGithubForOutbox(t, st, "o/r#12", repoURL, "waiting_human")
	mustEnqueue(t, st, doneAlready, repoURL, "waiting_human", time.Now().Add(-time.Hour))
	if err := st.MarkWritebackDone(ctx, doneAlready); err != nil {
		t.Fatalf("标 done 失败：%v", err)
	}
	// 文件型 waiting_human 不该被补偿入队。
	fileID, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "f1", Title: "本地票", State: "open", RepoURL: repoURL, Extra: map[string]any{}},
		Source: "file", Status: "waiting_human",
	})
	if err != nil {
		t.Fatalf("落文件型票失败：%v", err)
	}

	w := &recordingWriter{}
	writers := map[string]tracker.Writer{githubSource: w}
	now := time.Now()
	n, err := reconcileWritebackOutbox(ctx, st, writers, nil, now)
	if err != nil {
		t.Fatalf("补偿扫描失败：%v", err)
	}
	if n != 2 {
		t.Fatalf("应补入队 2 张（waiting + failed），得到 %d", n)
	}
	for _, id := range []string{waiting, failed} {
		got, ok, _ := st.GetWriteback(ctx, id)
		if !ok || got.Status != store.WritebackPending {
			t.Fatalf("%s 应补入队为 pending，得到 %+v ok=%v", id, got, ok)
		}
	}
	if got, _, _ := st.GetWriteback(ctx, doneAlready); got.Status != store.WritebackDone {
		t.Fatalf("已写回的票不应被重置，得到 %+v", got)
	}
	if _, ok, _ := st.GetWriteback(ctx, fileID); ok {
		t.Fatalf("文件型票不该入队")
	}
	fg, _, _ := st.GetWriteback(ctx, failed)
	if !strings.Contains(fg.Detail, "门禁失败") {
		t.Fatalf("失败票补偿应带上失败原因，得到 detail=%q", fg.Detail)
	}

	// 补偿入队的条目应能被正常写出。
	done, failedCnt, err := processDueWritebacks(ctx, st, writers, nil, now, defaultOutboxConfig())
	if err != nil || done != 2 || failedCnt != 0 {
		t.Fatalf("补偿条目应成功写回 2 条：done=%d failed=%d err=%v", done, failedCnt, err)
	}
}

// TestReconcileWritebackOutboxIncludesGitLab：崩溃补偿扫描不只 GitHub，也要补 GitLab 票。
func TestReconcileWritebackOutboxIncludesGitLab(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const repoURL = "https://gitlab.example.com/o/r"
	id, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "gitlab.example.com/o/r#9", Title: "GitLab 票", State: "open",
			RepoURL: repoURL, Extra: map[string]any{}},
		Source: gitlabSource, Status: "waiting_human",
	})
	if err != nil {
		t.Fatalf("落 GitLab 票失败：%v", err)
	}

	w := &recordingWriter{}
	now := time.Now()
	n, err := reconcileWritebackOutbox(ctx, st, map[string]tracker.Writer{gitlabSource: w}, nil, now)
	if err != nil {
		t.Fatalf("补偿扫描失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("应补入队 1 张 GitLab 票，得到 %d", n)
	}
	done, failed, err := processDueWritebacks(ctx, st, map[string]tracker.Writer{gitlabSource: w}, nil, now, defaultOutboxConfig())
	if err != nil || done != 1 || failed != 0 {
		t.Fatalf("GitLab 补偿条目应成功写回：done=%d failed=%d err=%v", done, failed, err)
	}
	if _, ok, _ := st.GetWriteback(ctx, id); !ok {
		t.Fatal("GitLab 票应留下写回记录")
	}
}
