// @requires-live 依赖节点 git：用真 SQLite + httptest 假 GitLab 平台，验证 #83 GitLab 写回：
// 引擎把 waiting_human 状态与一条评论经真实 gitlab.Adapter 写回 GitLab，走既有 writeBack/outbox
// 真实路径（不绕过），并覆盖失败退避重试与多仓库按 RepoURL 命中正确站点。
package scheduler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/tracker"
	"github.com/musey168/museloop/internal/tracker/gitlab"
)

// fakeGitLab 是最小 GitLab REST v4 假实现，只覆盖写回用到的端点：
//
//	GET  /api/v4/projects/:id/issues/:iid        返回当前 issue（state / labels）
//	PUT  /api/v4/projects/:id/issues/:iid        应用 state_event 与 add_labels / remove_labels
//	POST /api/v4/projects/:id/labels             标签已存在返回 409（适配器视为幂等成功）
//	POST /api/v4/projects/:id/issues/:iid/notes  记录评论并返回 note id
//
// 内部状态用互斥锁保护：httptest handler 在独立 goroutine 跑，断言与 setFail 也并发读取。
type fakeGitLab struct {
	mu      sync.Mutex
	fail    bool
	state   string // opened / closed
	labels  []string
	noteSeq int64

	stateEvents []string         // 依次记录的 state_event（close / reopen）
	notes       []string         // 收到的评论正文
	puts        []map[string]any // 收到的 issue PUT 请求体，便于排查
}

func (f *fakeGitLab) setFail(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail = v
}

func (f *fakeGitLab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	p := r.URL.Path // 已解码：/api/v4/projects/<project>/issues/<iid>...
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(p, "/notes"):
		var b struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.notes = append(f.notes, b.Body)
		f.noteSeq++
		writeJSONResp(w, http.StatusCreated, map[string]any{"id": f.noteSeq})
	case r.Method == http.MethodPost && strings.HasSuffix(p, "/labels"):
		// ensureLabel：标签已存在，GitLab 返回 409，适配器据 409 判定已存在。
		writeJSONResp(w, http.StatusConflict, map[string]any{"message": "Label already exists"})
	case r.Method == http.MethodPut && strings.Contains(p, "/issues/"):
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.puts = append(f.puts, b)
		if ev, _ := b["state_event"].(string); ev != "" {
			f.stateEvents = append(f.stateEvents, ev)
			switch ev {
			case "close":
				f.state = "closed"
			case "reopen":
				f.state = "opened"
			}
		}
		if add, _ := b["add_labels"].(string); add != "" {
			f.labels = applyLabelDelta(f.labels, splitLabelCSV(add), true)
		}
		if rem, _ := b["remove_labels"].(string); rem != "" {
			f.labels = applyLabelDelta(f.labels, splitLabelCSV(rem), false)
		}
		writeJSONResp(w, http.StatusOK, f.issue())
	case r.Method == http.MethodGet && strings.Contains(p, "/issues/"):
		writeJSONResp(w, http.StatusOK, f.issue())
	default:
		http.NotFound(w, r)
	}
}

// issue 返回适配器 getCurrentIssue / 标签写回校验所需的 issue JSON。
func (f *fakeGitLab) issue() map[string]any {
	labels := append([]string(nil), f.labels...)
	return map[string]any{
		"state":      f.state,
		"labels":     labels,
		"issue_type": "issue",
	}
}

func writeJSONResp(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func splitLabelCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// applyLabelDelta 把 GitLab add_labels / remove_labels 语义作用到标签集合（大小写不敏感去重）。
func applyLabelDelta(cur, delta []string, add bool) []string {
	out := append([]string(nil), cur...)
	for _, d := range delta {
		found := false
		for _, c := range out {
			if strings.EqualFold(c, d) {
				found = true
				break
			}
		}
		if add && !found {
			out = append(out, d)
		} else if !add && found {
			kept := out[:0]
			for _, c := range out {
				if !strings.EqualFold(c, d) {
					kept = append(kept, c)
				}
			}
			out = kept
		}
	}
	return out
}

// gitlabTestAdapter 建一个指向 httptest 假站点的真实 GitLab 适配器。
// MaxRetries 压到 1、退避压到 1ms：失败用例也能快速走完一次重试，不拖慢测试。
func gitlabTestAdapter(t *testing.T, baseURL, project string) *gitlab.Adapter {
	t.Helper()
	a, err := gitlab.NewAdapter(gitlab.Config{
		Project:    project,
		BaseURL:    baseURL,
		Token:      "test-token",
		MaxRetries: intp(1),
		Backoff:    []time.Duration{time.Millisecond},
	})
	if err != nil {
		t.Fatalf("建 GitLab 适配器失败：%v", err)
	}
	return a
}

// seedGitLabTicket 落一张 GitLab 来源票（source=gitlab），返回主键与一个空工作区目录。
func seedGitLabTicket(t *testing.T, st *store.Store, identifier, repoURL string) (string, string) {
	t.Helper()
	id, err := st.SyncIssue(context.Background(), store.IssueInput{
		Ticket: model.Ticket{
			ID: identifier, Title: "GitLab 票 " + identifier,
			State: "open", RepoURL: repoURL, Extra: map[string]any{},
		},
		Source: "gitlab",
	})
	if err != nil {
		t.Fatalf("落 GitLab 票 %s 失败：%v", identifier, err)
	}
	return id, t.TempDir()
}

// TestGitLabWritebackWaitingHuman：GitLab 来源票进 waiting_human 后，经真实适配器把状态与一条评论
// 写回平台：outbox 落一行并 done、标签切到 museloop:waiting-human、已关闭的 issue 被重开（state_event）、
// 评论含交接摘要；本地票状态仍 waiting_human。
func TestGitLabWritebackWaitingHuman(t *testing.T) {
	ctx := context.Background()
	fake := &fakeGitLab{state: "closed", labels: []string{"museloop:done"}}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	st := openStore(t)
	const repoURL = "https://gitlab.com/owner/repo"
	repoWriters := map[string]tracker.Writer{
		repo.NormalizeRemote(repoURL): gitlabTestAdapter(t, srv.URL, "owner/repo"),
	}

	id, ws := seedGitLabTicket(t, st, "gitlab.com/owner/repo#42", repoURL)
	if err := writeHandoff(t, ws, `{"pr_number":321,"repo":"`+repoURL+`","branch":"feat-42-x"}`); err != nil {
		t.Fatalf("写交接失败：%v", err)
	}

	if _, err := advanceHandoff(ctx, st, nil, repoWriters, id, ws); err != nil {
		t.Fatalf("推进待确认失败：%v", err)
	}

	gi, _ := st.GetIssue(ctx, id)
	if gi.Status != "waiting_human" {
		t.Fatalf("本地票状态应为 waiting_human，得到 %q", gi.Status)
	}

	ob, ok, err := st.GetWriteback(ctx, id)
	if err != nil || !ok {
		t.Fatalf("应留下 outbox 行：ok=%v err=%v", ok, err)
	}
	if ob.Source != "gitlab" || ob.State != "waiting_human" || ob.Status != store.WritebackDone {
		t.Fatalf("outbox 行不符：source=%q state=%q status=%q", ob.Source, ob.State, ob.Status)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !reflect.DeepEqual(fake.stateEvents, []string{"reopen"}) {
		t.Errorf("waiting_human 遇到已关闭 issue 应且仅应重开一次，得到 %v", fake.stateEvents)
	}
	if !reflect.DeepEqual(fake.labels, []string{"museloop:waiting-human"}) {
		t.Errorf("标签应切为 [museloop:waiting-human]，得到 %v", fake.labels)
	}
	if len(fake.notes) != 1 || !strings.Contains(fake.notes[0], "321") || !strings.Contains(fake.notes[0], "feat-42-x") {
		t.Errorf("评论应含交接摘要（PR #321 / 分支 feat-42-x），得到 %+v", fake.notes)
	}
	t.Logf("waiting_human 写回：state=%s labels=%v notes=%v", fake.state, fake.labels, fake.notes)
}

// TestGitLabWritebackFailureBacksOffThenSucceeds：平台 500 时本地状态不变（仍 waiting_human）、
// outbox 保留并退避重试；下一次 tick 平台恢复则写回成功、标 done、评论落。
func TestGitLabWritebackFailureBacksOffThenSucceeds(t *testing.T) {
	ctx := context.Background()
	fake := &fakeGitLab{state: "opened", labels: []string{}, fail: true}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	st := openStore(t)
	const repoURL = "https://gitlab.com/owner/repo"
	repoWriters := map[string]tracker.Writer{
		repo.NormalizeRemote(repoURL): gitlabTestAdapter(t, srv.URL, "owner/repo"),
	}

	id, ws := seedGitLabTicket(t, st, "gitlab.com/owner/repo#7", repoURL)
	if err := writeHandoff(t, ws, `{"pr_number":7,"repo":"`+repoURL+`","branch":"feat-7"}`); err != nil {
		t.Fatalf("写交接失败：%v", err)
	}

	t0 := time.Now()
	if _, err := advanceHandoff(ctx, st, nil, repoWriters, id, ws); err != nil {
		t.Fatalf("写回失败不应影响本地推进：%v", err)
	}

	gi, _ := st.GetIssue(ctx, id)
	if gi.Status != "waiting_human" {
		t.Fatalf("写回失败后本地状态应仍为 waiting_human，得到 %q", gi.Status)
	}
	ob, ok, _ := st.GetWriteback(ctx, id)
	if !ok {
		t.Fatal("写回失败应保留 outbox 行")
	}
	if ob.Status != store.WritebackPending || ob.Attempts != 1 {
		t.Fatalf("首次失败应 pending/attempts=1，得到 status=%q attempts=%d", ob.Status, ob.Attempts)
	}
	if !ob.NextAttemptAt.After(t0.Add(30 * time.Second)) {
		t.Fatalf("失败应排真正的退避（默认分钟量级），next=%v t0=%v", ob.NextAttemptAt, t0)
	}
	fake.mu.Lock()
	notesAfterFail := len(fake.notes)
	fake.mu.Unlock()
	if notesAfterFail != 0 {
		t.Fatalf("失败时不该落评论，得到 %d 条", notesAfterFail)
	}

	// 平台恢复，到退避时间跑下一跳：写回成功、标 done、评论落、标签切到 waiting-human。
	fake.setFail(false)
	due := ob.NextAttemptAt.Add(time.Second)
	done, failed, err := processDueWritebacks(ctx, st, nil, repoWriters, due, defaultOutboxConfig())
	if err != nil || done != 1 || failed != 0 {
		t.Fatalf("平台恢复后应成功写回 1 条：done=%d failed=%d err=%v", done, failed, err)
	}
	if ob, _, _ = st.GetWriteback(ctx, id); ob.Status != store.WritebackDone {
		t.Fatalf("写回成功应标 done，得到 status=%q attempts=%d", ob.Status, ob.Attempts)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.notes) != 1 || !strings.Contains(fake.notes[0], "feat-7") {
		t.Errorf("恢复后评论应落且含分支，得到 %+v", fake.notes)
	}
	if !reflect.DeepEqual(fake.labels, []string{"museloop:waiting-human"}) {
		t.Errorf("恢复后标签应切为 [museloop:waiting-human]，得到 %v", fake.labels)
	}
}

// TestGitLabWritebackMultiRepoRoutesByRepoURL：两个 GitLab 源分处不同站点，写回时按票的 RepoURL
// 命中各自 server，互不串台。
func TestGitLabWritebackMultiRepoRoutesByRepoURL(t *testing.T) {
	ctx := context.Background()
	fakeA := &fakeGitLab{state: "opened", labels: []string{}}
	fakeB := &fakeGitLab{state: "opened", labels: []string{}}
	srvA := httptest.NewServer(fakeA)
	defer srvA.Close()
	srvB := httptest.NewServer(fakeB)
	defer srvB.Close()

	st := openStore(t)
	const urlA = "https://gitlab.com/owner/a"
	const urlB = "https://gitlab.com/owner/b"
	repoWriters := map[string]tracker.Writer{
		repo.NormalizeRemote(urlA): gitlabTestAdapter(t, srvA.URL, "owner/a"),
		repo.NormalizeRemote(urlB): gitlabTestAdapter(t, srvB.URL, "owner/b"),
	}

	idA, wsA := seedGitLabTicket(t, st, "gitlab.com/owner/a#1", urlA)
	idB, wsB := seedGitLabTicket(t, st, "gitlab.com/owner/b#2", urlB)
	if err := writeHandoff(t, wsA, `{"pr_number":111,"repo":"`+urlA+`","branch":"feat-a"}`); err != nil {
		t.Fatalf("写 A 交接失败：%v", err)
	}
	if err := writeHandoff(t, wsB, `{"pr_number":222,"repo":"`+urlB+`","branch":"feat-b"}`); err != nil {
		t.Fatalf("写 B 交接失败：%v", err)
	}

	if _, err := advanceHandoff(ctx, st, nil, repoWriters, idA, wsA); err != nil {
		t.Fatalf("A 推进失败：%v", err)
	}
	if _, err := advanceHandoff(ctx, st, nil, repoWriters, idB, wsB); err != nil {
		t.Fatalf("B 推进失败：%v", err)
	}

	fakeA.mu.Lock()
	defer fakeA.mu.Unlock()
	fakeB.mu.Lock()
	defer fakeB.mu.Unlock()
	if len(fakeA.notes) != 1 || !strings.Contains(fakeA.notes[0], "111") || strings.Contains(fakeA.notes[0], "222") {
		t.Errorf("站点 A 应只收到 A 票写回（PR #111），得到 %v", fakeA.notes)
	}
	if len(fakeB.notes) != 1 || !strings.Contains(fakeB.notes[0], "222") || strings.Contains(fakeB.notes[0], "111") {
		t.Errorf("站点 B 应只收到 B 票写回（PR #222），得到 %v", fakeB.notes)
	}
	for _, id := range []string{idA, idB} {
		if ob, ok, _ := st.GetWriteback(ctx, id); !ok || ob.Status != store.WritebackDone {
			t.Errorf("票 %s 应写回 done，得到 %+v ok=%v", id, ob, ok)
		}
	}
}

// TestGitLabWritebackKeepsPortDistinct（#6）：同一 host、同一路径、仅端口不同的两个自建实例，
// 若用会丢端口的 NormalizeRemote 会撞键、写回错实例；GitLab 源键保留 host:port 后必须各走各的 server。
func TestGitLabWritebackKeepsPortDistinct(t *testing.T) {
	ctx := context.Background()
	fakeA := &fakeGitLab{state: "opened", labels: []string{}}
	fakeB := &fakeGitLab{state: "opened", labels: []string{}}
	srvA := httptest.NewServer(fakeA)
	defer srvA.Close()
	srvB := httptest.NewServer(fakeB)
	defer srvB.Close()

	hostA := strings.TrimPrefix(srvA.URL, "http://")
	hostB := strings.TrimPrefix(srvB.URL, "http://")
	if hostA == hostB {
		t.Fatal("前提：两个 httptest 实例应为同 host 不同端口")
	}
	urlA := "http://" + hostA + "/owner/repo"
	urlB := "http://" + hostB + "/owner/repo"
	if repo.NormalizeRemote(urlA) != repo.NormalizeRemote(urlB) {
		t.Fatalf("前提：普通归一化应把两者撞到同一键，实际 %q vs %q", repo.NormalizeRemote(urlA), repo.NormalizeRemote(urlB))
	}
	if repo.NormalizeRemoteKeepPort(urlA) == repo.NormalizeRemoteKeepPort(urlB) {
		t.Fatalf("保留端口的归一本应区分两个实例，实际撞键")
	}

	st := openStore(t)
	repoWriters := map[string]tracker.Writer{
		repo.NormalizeRemoteKeepPort(urlA): gitlabTestAdapter(t, srvA.URL, "owner/repo"),
		repo.NormalizeRemoteKeepPort(urlB): gitlabTestAdapter(t, srvB.URL, "owner/repo"),
	}

	idA, wsA := seedGitLabTicket(t, st, hostA+"/owner/repo#1", urlA)
	idB, wsB := seedGitLabTicket(t, st, hostB+"/owner/repo#2", urlB)
	if err := writeHandoff(t, wsA, `{"pr_number":111,"repo":"`+urlA+`","branch":"feat-a"}`); err != nil {
		t.Fatalf("写 A 交接失败：%v", err)
	}
	if err := writeHandoff(t, wsB, `{"pr_number":222,"repo":"`+urlB+`","branch":"feat-b"}`); err != nil {
		t.Fatalf("写 B 交接失败：%v", err)
	}
	if _, err := advanceHandoff(ctx, st, nil, repoWriters, idA, wsA); err != nil {
		t.Fatalf("A 推进失败：%v", err)
	}
	if _, err := advanceHandoff(ctx, st, nil, repoWriters, idB, wsB); err != nil {
		t.Fatalf("B 推进失败：%v", err)
	}

	fakeA.mu.Lock()
	defer fakeA.mu.Unlock()
	fakeB.mu.Lock()
	defer fakeB.mu.Unlock()
	if len(fakeA.notes) != 1 || !strings.Contains(fakeA.notes[0], "111") || strings.Contains(fakeA.notes[0], "222") {
		t.Errorf("端口 A 应只收到 A 票写回（PR #111），得到 %v", fakeA.notes)
	}
	if len(fakeB.notes) != 1 || !strings.Contains(fakeB.notes[0], "222") || strings.Contains(fakeB.notes[0], "111") {
		t.Errorf("端口 B 应只收到 B 票写回（PR #222），得到 %v", fakeB.notes)
	}
}

// TestGitLabWritebackTerminalLabelsBeforeClose（评审 #12）：终态写回必须先切受管标签、再发 close，
// 锁住 WriteState 的既有顺序，避免将来把两者合并或颠倒（GitLab 会先执行 state_event）。
func TestGitLabWritebackTerminalLabelsBeforeClose(t *testing.T) {
	fake := &fakeGitLab{state: "opened", labels: []string{}}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	a := gitlabTestAdapter(t, srv.URL, "owner/repo")
	if err := a.WriteState(context.Background(), "1", "done"); err != nil {
		t.Fatalf("写终态失败：%v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	labelIdx, closeIdx := -1, -1
	for i, p := range fake.puts {
		if s, _ := p["add_labels"].(string); s != "" && labelIdx == -1 {
			labelIdx = i
		}
		if ev, _ := p["state_event"].(string); ev == "close" && closeIdx == -1 {
			closeIdx = i
		}
	}
	if labelIdx == -1 || closeIdx == -1 {
		t.Fatalf("应各有一条标签更新与关闭请求，puts=%+v", fake.puts)
	}
	if labelIdx > closeIdx {
		t.Fatalf("终态应先切受管标签再关闭，实际标签@%d 关闭@%d，puts=%+v", labelIdx, closeIdx, fake.puts)
	}
	if fake.state != "closed" {
		t.Errorf("最终 issue 应为 closed，实际 %q", fake.state)
	}
}
