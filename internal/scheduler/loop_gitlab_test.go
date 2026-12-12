// @requires-live 依赖节点 git：真 SQLite + 真仓库 + httptest 假 GitLab 平台 + 假 driver，
// 验证 #82「主循环同步 GitLab 源 → 新票不用人碰就进库并派工」。默认不真打 GitLab。
package scheduler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/tracker/gitlab"
)

// TestSyncGitLabTruncationForcesFullNextTick（#82 分页截断）：issue 列表触达 MaxPages 截断时，
// 记录持久化「未完成」标记，下一跳 gitlabCursor 必须强制全量而不是切增量；完整同步后清除标记。
func TestSyncGitLabTruncationForcesFullNextTick(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)

	items := make([]map[string]any, 100) // 满一页：perPage=100
	for i := range items {
		items[i] = map[string]any{
			"iid": i + 1, "title": "票", "state": "opened", "issue_type": "issue",
			"user_notes_count": 0, "web_url": "u", "updated_at": "2024-05-01T10:00:00Z",
		}
	}
	body, _ := json.Marshal(items)
	var fullPage atomic.Bool
	fullPage.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !fullPage.Load() {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	r := GitLabRepo{Project: "o/r", BaseURL: srv.URL, MaxPages: 1}
	if err := syncGitLab(ctx, st, []GitLabRepo{r}); err != nil {
		t.Fatalf("截断不应让同步返回错误：%v", err)
	}
	if v, ok, _ := st.GetSetting(ctx, gitlabIncompleteKey(r)); !ok || v != "1" {
		t.Fatalf("分页截断后应登记未完成标记，实际 value=%q ok=%v", v, ok)
	}
	if _, inc, err := gitlabCursor(ctx, st, r); err != nil {
		t.Fatalf("读游标失败：%v", err)
	} else if inc {
		t.Fatal("上次分页截断后，下一跳必须强制全量，不能切增量（否则尾部更旧的票永久漏）")
	}

	// 平台恢复、返回完整结果后再同步一轮，应清除未完成标记。
	fullPage.Store(false)
	if err := syncGitLab(ctx, st, []GitLabRepo{r}); err != nil {
		t.Fatalf("完整同步失败：%v", err)
	}
	if v, ok, _ := st.GetSetting(ctx, gitlabIncompleteKey(r)); ok && v == "1" {
		t.Fatalf("完整同步后应清除未完成标记，实际仍为 %q", v)
	}
}

// TestLoopSyncsGitLabAndDispatches：httptest 假 GitLab 返回一张 issue，跑两跳后票应入库、
// 被认领派工并推进到待确认；同步请求必须带 PRIVATE-TOKEN。
func TestLoopSyncsGitLabAndDispatches(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	tasksDir := t.TempDir()
	wsRoot := filepath.Join(t.TempDir(), "ws")

	var gotToken string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotToken = r.Header.Get("PRIVATE-TOKEN")
		if strings.HasSuffix(r.URL.Path, "/notes") {
			_, _ = io.WriteString(w, "[]")
			return
		}
		if strings.HasSuffix(r.URL.Path, "/issues") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{
				"iid": 7, "title": "GitLab 云端新票", "description": "按票面把活干了",
				"state": "opened", "issue_type": "issue", "user_notes_count": 0,
				"web_url": "https://gitlab.example.com/o/r/-/issues/7",
				"labels": ["ready-for-agent"], "updated_at": "2024-05-01T10:00:00Z"
			}]`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	remote := srv.URL + "/o/r"
	loop, err := NewLoop(LoopConfig{
		RunOne: loopTestConfig(t, st, remote, tasksDir, wsRoot, nil),
		GitLabRepos: []GitLabRepo{{
			Project: "o/r", BaseURL: srv.URL, Token: "test-token",
		}},
	})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}

	loop.Tick(ctx) // 同步 GitLab + 认领派工（假 driver 跑完、交接落盘）
	loop.wg.Wait()
	loop.Tick(ctx) // 回收阶段读交接，推进到待确认

	issueID := "gitlab:" + strings.TrimPrefix(srv.URL, "http://") + "/o/r#7"
	gi, err := st.GetIssue(ctx, issueID)
	if err != nil {
		t.Fatalf("GitLab 票未入库 %s：%v", issueID, err)
	}
	if gi.Source != gitlabSource {
		t.Errorf("来源应为 gitlab，得到 %q", gi.Source)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("GitLab 新票应被自动派工并推进到 waiting_human，得到 %q", gi.Status)
	}
	if gi.Runs < 1 {
		t.Errorf("应至少有 1 次运行记录，得到 %d", gi.Runs)
	}
	if gotToken != "test-token" {
		t.Errorf("同步应带上配置的 token，PRIVATE-TOKEN=%q", gotToken)
	}
	t.Logf("GitLab 自动开工：id=%s 来源=%s 状态=%s 运行次数=%d", gi.ID, gi.Source, gi.Status, gi.Runs)
}

// TestSyncGitLabIsolatesRepoFailure：一个 GitLab 项目 500 只记错误并继续同步另一个项目，
// 不让单仓抖动挡住全量。
func TestSyncGitLabIsolatesRepoFailure(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `[{"iid": 1, "title": "好项目", "state": "opened", "issue_type": "issue", "web_url": "u"}]`)
	}))
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()

	err := syncGitLab(ctx, st, []GitLabRepo{
		{Project: "o/bad", BaseURL: bad.URL},
		{Project: "o/good", BaseURL: good.URL},
	})
	if err == nil {
		t.Fatal("单仓 500 应返回错误供调用方可见")
	}
	issues, lerr := st.ListIssues(ctx, store.IssueFilter{Source: gitlabSource})
	if lerr != nil {
		t.Fatalf("列工单失败：%v", lerr)
	}
	if len(issues) != 1 || !strings.HasSuffix(issues[0].ID, "/o/good#1") {
		t.Fatalf("坏仓不应挡住好仓同步，实际 %+v", issues)
	}
}

// TestGitLabRepoURLUsesCoreSiteParsing：接线层的 RepoURL 必须与 core 同口径，
// 自建的 http、端口与子路径都要保留（不能硬拼 https://host）。
func TestGitLabRepoURLUsesCoreSiteParsing(t *testing.T) {
	cases := []struct {
		base, project, want string
	}{
		{"http://gitlab.example.com:8080/gitlab", "group/sub/proj", "http://gitlab.example.com:8080/gitlab/group/sub/proj"},
		{"https://gitlab.com", "group/proj", "https://gitlab.com/group/proj"},
		{"", "group/proj", "https://gitlab.com/group/proj"},
	}
	for _, c := range cases {
		r := GitLabRepo{BaseURL: c.base, Project: c.project}
		got := GitLabRepoURL(r)
		if want := gitlab.RepoURL(c.base, c.project); got != want {
			t.Errorf("GitLabRepoURL(%q, %q) = %q，core 口径为 %q", c.base, c.project, got, want)
		}
		if got != c.want {
			t.Errorf("GitLabRepoURL(%q, %q) = %q，期望 %q", c.base, c.project, got, c.want)
		}
	}
}
