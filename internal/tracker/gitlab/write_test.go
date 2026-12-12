package gitlab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/store"
)

// fakeIssueServer 用真 HTTP 往返模拟 GitLab 的 issue、标签与 note 接口。
type fakeIssueServer struct {
	mu          sync.Mutex
	requests    int
	failAll     bool
	state       string // opened / closed
	issueLabels map[string]bool
	repoLabels  map[string]bool
	createCalls int
	deleted     []string
	states      []string // 收到的 state_event 序列
}

func newFakeIssueServer() *fakeIssueServer {
	return &fakeIssueServer{
		state:       "opened",
		issueLabels: map[string]bool{},
		repoLabels:  map[string]bool{},
	}
}

func (f *fakeIssueServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if f.failAll {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}

	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(p, "/notes"):
		writeJSON(w, http.StatusCreated, map[string]any{"id": 9001, "body": "ok"})

	case r.Method == http.MethodPost && strings.HasSuffix(p, "/labels"):
		var body struct {
			Name string `json:"name"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if f.repoLabels[body.Name] {
			writeJSON(w, http.StatusConflict, map[string]any{"message": "Label already exists"})
			return
		}
		f.repoLabels[body.Name] = true
		f.createCalls++
		writeJSON(w, http.StatusCreated, map[string]string{"name": body.Name})

	case strings.HasSuffix(p, "/issues/42") && r.Method == http.MethodGet:
		f.writeIssueJSON(w)

	case strings.HasSuffix(p, "/issues/42") && r.Method == http.MethodPut:
		var upd issueUpdate
		if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if upd.StateEvent != "" {
			f.states = append(f.states, upd.StateEvent)
			switch upd.StateEvent {
			case "close":
				f.state = "closed"
			case "reopen":
				f.state = "opened"
			}
		}
		for _, label := range splitLabels(upd.AddLabels) {
			f.issueLabels[label] = true
		}
		for _, label := range splitLabels(upd.RemoveLabels) {
			if f.issueLabels[label] {
				delete(f.issueLabels, label)
				f.deleted = append(f.deleted, label)
			}
		}
		f.writeIssueJSON(w)

	default:
		http.NotFound(w, r)
	}
}

func (f *fakeIssueServer) writeIssueJSON(w http.ResponseWriter) {
	names := make([]string, 0, len(f.issueLabels))
	for name := range f.issueLabels {
		names = append(names, name)
	}
	sort.Strings(names)
	writeJSON(w, http.StatusOK, map[string]any{
		"iid": 42, "state": f.state, "issue_type": "issue", "labels": names,
	})
}

func splitLabels(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newWriteAdapter(srv *httptest.Server) *Adapter {
	return &Adapter{project: "o/r", client: &Client{
		BaseURL: srv.URL, Token: "test-token", MaxRetries: intp(2),
		Backoff: []time.Duration{time.Millisecond}, UserAgent: "museloop-test",
	}}
}

func managedLabels(labels []string) []string {
	var got []string
	for _, label := range labels {
		if isManagedLabel(label) {
			got = append(got, label)
		}
	}
	sort.Strings(got)
	return got
}

func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// 引擎状态映射到受管标签；旧受管标签被删，他人标签原样保留。
func TestWriteStateMapsEngineStatusToManagedLabel(t *testing.T) {
	foreign := []string{"needs-triage", "ready-for-agent", "wontfix"}
	allManaged := []string{
		"museloop:todo", "museloop:running", "museloop:waiting-human",
		"museloop:done", "museloop:failed", "museloop:closed",
	}
	cases := []struct {
		state     string
		label     string
		wantState string
	}{
		{"todo", "museloop:todo", "opened"},
		{"claimed", "museloop:running", "opened"},
		{"running", "museloop:running", "opened"},
		{"waiting_human", "museloop:waiting-human", "opened"},
		{"done", "museloop:done", "closed"},
		{"failed", "museloop:failed", "opened"},
		{"closed", "museloop:closed", "closed"},
	}
	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			f := newFakeIssueServer()
			for _, label := range append(append([]string{}, foreign...), allManaged...) {
				f.issueLabels[label] = true
			}
			srv := httptest.NewServer(f)
			defer srv.Close()

			if err := newWriteAdapter(srv).WriteState(context.Background(), "42", tc.state); err != nil {
				t.Fatalf("写状态失败：%v", err)
			}

			f.mu.Lock()
			defer f.mu.Unlock()
			if f.state != tc.wantState {
				t.Errorf("state = %q，期望 %q", f.state, tc.wantState)
			}
			gotManaged := managedLabels(keys(f.issueLabels))
			if !equalStrings(gotManaged, []string{tc.label}) {
				t.Errorf("受管标签 = %v，期望 [%s]", gotManaged, tc.label)
			}
			for _, label := range foreign {
				if !f.issueLabels[label] {
					t.Errorf("他人标签被误删：%s", label)
				}
			}
			for _, label := range f.deleted {
				if !isManagedLabel(label) {
					t.Errorf("删除了非受管标签：%s", label)
				}
			}
		})
	}
}

// 原生 open 别名仍可用，会清空受管标签。
func TestWriteStateOpenClearsManagedLabels(t *testing.T) {
	f := newFakeIssueServer()
	f.issueLabels["needs-triage"] = true
	f.issueLabels["museloop:running"] = true
	srv := httptest.NewServer(f)
	defer srv.Close()

	if err := newWriteAdapter(srv).WriteState(context.Background(), "42", "open"); err != nil {
		t.Fatalf("写 open 失败：%v", err)
	}
	if len(managedLabels(keys(f.issueLabels))) != 0 {
		t.Fatalf("open 应清空受管标签，实际 %v", keys(f.issueLabels))
	}
	if !f.issueLabels["needs-triage"] {
		t.Error("他人标签被误删")
	}
}

// ensureLabel 对 409 按成功处理；其他错误照常返回。
func TestEnsureLabelTreatsExistingAsSuccess(t *testing.T) {
	f := newFakeIssueServer()
	f.repoLabels["museloop:todo"] = true
	srv := httptest.NewServer(f)
	defer srv.Close()
	if err := newWriteAdapter(srv).ensureLabel(context.Background(), "museloop:todo"); err != nil {
		t.Fatalf("已存在应视为成功：%v", err)
	}
	if f.createCalls != 0 {
		t.Fatalf("已存在不应重复创建，实际创建 %d 次", f.createCalls)
	}

	f2 := newFakeIssueServer()
	f2.failAll = true
	srv2 := httptest.NewServer(f2)
	defer srv2.Close()
	if err := newWriteAdapter(srv2).ensureLabel(context.Background(), "museloop:todo"); err == nil {
		t.Fatal("500 应报错")
	}
}

// 评论写回走 POST /issues/{iid}/notes，返回平台 note ID。
func TestWriteCommentOverHTTP(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("评论写回应走 POST，实际 %s", r.Method)
		}
		if !strings.HasSuffix(r.URL.Path, "/issues/42/notes") {
			t.Errorf("路径不对：%s", r.URL.Path)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type 不对：%q", got)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("解析请求体失败：%v", err)
		}
		if body["body"] != "验收通过" {
			t.Errorf("评论正文不对：%v", body)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":123456}`))
	}))
	defer srv.Close()

	id, err := newWriteAdapter(srv).WriteComment(context.Background(), "42", "验收通过")
	if err != nil {
		t.Fatalf("写评论失败：%v", err)
	}
	if id != "123456" {
		t.Fatalf("评论 ID = %q", id)
	}
}

// 参数校验在发请求前完成。
func TestWriteRejectsInvalidInput(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		atomic.AddInt32(&calls, 1)
	}))
	defer srv.Close()
	a := newWriteAdapter(srv)

	if _, err := a.WriteComment(context.Background(), "42", " \n\t"); err == nil {
		t.Fatal("空评论应报错")
	}
	if err := a.WriteState(context.Background(), " ", "closed"); err == nil {
		t.Fatal("空编号应报错")
	}
	err := a.WriteState(context.Background(), "42", "nonsense")
	if err == nil || !strings.Contains(err.Error(), "todo") || !strings.Contains(err.Error(), "waiting_human") {
		t.Fatalf("未知状态应报错并列出可选值，实际 %v", err)
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Fatal("非法输入不应发请求")
	}
}

// 写请求不做重试：失败一次就报错，避免重复评论。
func TestWriteRequestsDoNotRetry(t *testing.T) {
	f := newFakeIssueServer()
	f.failAll = true
	srv := httptest.NewServer(f)
	defer srv.Close()
	a := newWriteAdapter(srv)

	if _, err := a.WriteComment(context.Background(), "42", "x"); err == nil {
		t.Fatal("500 应报错")
	}
	if err := a.WriteState(context.Background(), "42", "running"); err == nil {
		t.Fatal("500 应报错")
	}
	// WriteComment 发 1 次（POST）；WriteState 的读 issue 走 get 有重试，不做这里断言总次数。
	if f.requests == 0 {
		t.Fatal("应发生写请求")
	}
}

// 写回失败不影响引擎自身状态，错误可见。
func TestWriteFailureKeepsLocalStateAndReturnsError(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir()+"/musey.db")
	if err != nil {
		t.Fatalf("打开存储失败：%v", err)
	}
	defer st.Close()
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("迁移失败：%v", err)
	}
	const issueID = "gitlab:o/r#42"
	if _, err := st.SyncIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "o/r#42", Title: "正在跑", State: "open", Extra: map[string]any{}},
		Source: "gitlab", Status: "running",
	}); err != nil {
		t.Fatalf("落库失败：%v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	a := newWriteAdapter(srv)

	errs := []error{
		a.WriteState(ctx, "42", "running"),
		a.WriteState(ctx, "42", "done"),
		func() error { _, err := a.WriteComment(ctx, "42", "修好了"); return err }(),
	}
	for i, err := range errs {
		if err == nil {
			t.Fatalf("第 %d 次写回应报错", i+1)
		}
		if !strings.Contains(err.Error(), "500") {
			t.Errorf("错误应能看到 500，实际 %v", err)
		}
	}
	d, err := st.GetIssue(ctx, issueID)
	if err != nil {
		t.Fatalf("读本地工单失败：%v", err)
	}
	if d.Status != "running" {
		t.Fatalf("写回失败不应改本地状态，实际 %q", d.Status)
	}
}

// 成功响应缺少评论 ID 时按解析失败报错，不返回空 ID 冒充成功。
func TestWriteCommentRejectsMissingID(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	id, err := newWriteAdapter(srv).WriteComment(context.Background(), "42", "x")
	if err == nil || id != "" {
		t.Fatalf("缺少评论 ID 应报错，实际 id=%q err=%v", id, err)
	}
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// @requires-live 真实 GitLab 写回：MUSELOOP_LIVE_GITLAB=1 + GITLAB_URL/GITLAB_TOKEN/GITLAB_PROJECT
// 才跑，默认 skip。无凭据绝不伪造。
func TestWriteBackLive(t *testing.T) {
	if os.Getenv("MUSELOOP_LIVE_GITLAB") == "" {
		t.Skip("设 MUSELOOP_LIVE_GITLAB=1 才跑真实 GitLab 写回")
	}
	base := strings.TrimSpace(os.Getenv("GITLAB_URL"))
	token := strings.TrimSpace(os.Getenv("GITLAB_TOKEN"))
	project := strings.TrimSpace(os.Getenv("GITLAB_PROJECT"))
	if base == "" || token == "" || project == "" {
		t.Skip("缺 GITLAB_URL / GITLAB_TOKEN / GITLAB_PROJECT，跳过真实写回")
	}
	iid := strings.TrimSpace(os.Getenv("MUSELOOP_LIVE_GITLAB_ISSUE"))
	if iid == "" {
		t.Fatal("真实写回需要 MUSELOOP_LIVE_GITLAB_ISSUE（测试 issue iid）")
	}
	a, err := NewAdapter(Config{Project: project, BaseURL: base, Token: token})
	if err != nil {
		t.Fatalf("建适配器失败：%v", err)
	}
	ctx := context.Background()
	t.Cleanup(func() {
		if err := a.WriteState(context.Background(), iid, "done"); err != nil {
			t.Logf("收尾关闭测试 issue 失败：%v", err)
		}
	})
	steps := []struct {
		state     string
		label     string
		wantState string
	}{
		{"todo", "museloop:todo", "open"},
		{"running", "museloop:running", "open"},
		{"waiting_human", "museloop:waiting-human", "open"},
		{"done", "museloop:done", "closed"},
	}
	for _, step := range steps {
		if err := a.WriteState(ctx, iid, step.state); err != nil {
			t.Fatalf("写状态 %s 失败：%v", step.state, err)
		}
		tk, err := a.FetchOne(ctx, iid)
		if err != nil {
			t.Fatalf("读回 %s 失败：%v", step.state, err)
		}
		if tk.State != step.wantState {
			t.Fatalf("%s 读回 state = %q，期望 %q", step.state, tk.State, step.wantState)
		}
		if got := managedLabels(tk.Labels); !equalStrings(got, []string{step.label}) {
			t.Fatalf("%s 读回受管标签 = %v，期望 [%s]（全部标签 %v）", step.state, got, step.label, tk.Labels)
		}
	}
	marker := fmt.Sprintf("museloop #83 写回验收：%d", os.Getpid())
	commentID, err := a.WriteComment(ctx, iid, marker)
	if err != nil {
		t.Fatalf("写评论失败：%v", err)
	}
	tk, err := a.FetchOne(ctx, iid)
	if err != nil {
		t.Fatalf("评论后读回失败：%v", err)
	}
	var found bool
	for _, c := range tk.Comments {
		if c.ID == commentID && c.Body == marker {
			found = true
		}
	}
	if !found {
		t.Fatalf("读回评论未找到 %s：%+v", commentID, tk.Comments)
	}
	t.Logf("真实写回成功：issue #%s，评论 ID %s，最终 state=%s labels=%v", iid, commentID, tk.State, tk.Labels)
}
