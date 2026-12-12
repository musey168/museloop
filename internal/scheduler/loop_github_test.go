// @requires-live 依赖节点 git：用真 SQLite、真仓库 + httptest 假 GitHub 平台 + 假 driver 驱动主循环，
// 验证 #84「主循环同步 GitHub 源 → 新票不用人碰就认领派工 → 回收推进」。默认不真打 GitHub。
package scheduler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/musey168/museloop/internal/store"
)

// 增量游标从 DB 初始化：首次全量同步后，第二次同步（等价于重启后重算）应带
// since = 库内该 repo 远端 updated_at - 1 分钟，不再全量。
func TestSyncGitHubInitializesCursorFromDBAndSendsSince(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const issueJSON = `[{"number":1,"title":"票","state":"open","html_url":"u1","comments":0,"updated_at":"2024-05-01T10:00:00Z"}]`

	var mu sync.Mutex
	var sinceParams []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/comments") {
			_, _ = io.WriteString(w, "[]")
			return
		}
		mu.Lock()
		sinceParams = append(sinceParams, r.URL.Query().Get("since"))
		mu.Unlock()
		_, _ = io.WriteString(w, issueJSON)
	}))
	defer srv.Close()

	repo := GitHubRepo{Owner: "o", Repo: "r", BaseURL: srv.URL}
	if err := syncGitHub(ctx, st, []GitHubRepo{repo}); err != nil {
		t.Fatalf("首次同步失败：%v", err)
	}
	if err := syncGitHub(ctx, st, []GitHubRepo{repo}); err != nil {
		t.Fatalf("二次同步失败：%v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(sinceParams) != 2 {
		t.Fatalf("应发两次 issue 列表请求，实际 %d（%v）", len(sinceParams), sinceParams)
	}
	if sinceParams[0] != "" {
		t.Fatalf("首次无游标应全量（不带 since），实际 %q", sinceParams[0])
	}
	if sinceParams[1] != "2024-05-01T09:59:00Z" {
		t.Fatalf("二次应从 DB 游标增量，since 应为 2024-05-01T09:59:00Z，实际 %q", sinceParams[1])
	}
}

// TestLoopSyncsGitHubAndDispatches：httptest 假 GitHub 返回一张 issue，跑两跳后票应入库、被认领派工并推进到待确认。
func TestLoopSyncsGitHubAndDispatches(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://github.com/o/r"
	tasksDir := t.TempDir() // 空目录：本跳没有文件型票，只有 GitHub 源
	wsRoot := filepath.Join(t.TempDir(), "ws")

	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if strings.HasSuffix(r.URL.Path, "/comments") {
			_, _ = io.WriteString(w, "[]")
			return
		}
		if strings.HasSuffix(r.URL.Path, "/issues") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"number":7,"title":"云端新票","body":"按票面把活干了","state":"open",
				"html_url":"https://github.com/o/r/issues/7","labels":[{"name":"ready-for-agent"}],"comments":0}]`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	loop, err := NewLoop(LoopConfig{
		RunOne:      loopTestConfig(t, st, remote, tasksDir, wsRoot, nil),
		GitHubRepos: []GitHubRepo{{Owner: "o", Repo: "r", BaseURL: srv.URL, Token: "test-token"}},
	})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}

	loop.Tick(ctx) // 同步 GitHub + 认领派工（假 driver 跑完、交接落盘）
	loop.wg.Wait()
	loop.Tick(ctx) // 回收阶段读交接，推进到待确认

	gi, err := st.GetIssue(ctx, "github:o/r#7")
	if err != nil {
		t.Fatalf("GitHub 票未入库：%v", err)
	}
	if gi.Source != "github" {
		t.Errorf("来源应为 github，得到 %q", gi.Source)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("GitHub 新票应被自动派工并推进到 waiting_human，得到 %q", gi.Status)
	}
	if gi.Runs < 1 {
		t.Errorf("应至少有 1 次运行记录，得到 %d", gi.Runs)
	}
	if gotAuth != "Bearer test-token" {
		t.Errorf("同步应带上配置的 token，Authorization=%q", gotAuth)
	}
	t.Logf("GitHub 自动开工：id=%s 来源=%s 状态=%s 运行次数=%d", gi.ID, gi.Source, gi.Status, gi.Runs)
}

// TestLoopNoGitHubSources：未配置 GitHub 源时不发起任何 GitHub 请求（默认不同步，不误打外部）。
func TestLoopNoGitHubSources(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	const remote = "https://github.com/o/r"
	loop, err := NewLoop(LoopConfig{RunOne: loopTestConfig(t, st, remote, t.TempDir(), filepath.Join(t.TempDir(), "ws"), nil)})
	if err != nil {
		t.Fatalf("NewLoop 失败：%v", err)
	}
	// 打两跳不应 panic、不应产生任何 GitHub 票。
	loop.Tick(ctx)
	loop.wg.Wait()
	loop.Tick(ctx)
	issues, err := st.ListIssues(ctx, store.IssueFilter{Source: "github"})
	if err != nil {
		t.Fatalf("列工单失败：%v", err)
	}
	if len(issues) != 0 {
		t.Errorf("未配置 GitHub 源时不应有 GitHub 票，得到 %d", len(issues))
	}
}

// TestSyncGitHubLive 是真实 GitHub 读的 opt-in 用例（只读，不派工）：设 MUSELOOP_LIVE_GITHUB=1 才跑。
// 直接调 syncGitHub 把本仓 issue 拉进临时库，断言确实落库；默认 skip，避免测试真打外部。
func TestSyncGitHubLive(t *testing.T) {
	if os.Getenv("MUSELOOP_LIVE_GITHUB") == "" {
		t.Skip("设 MUSELOOP_LIVE_GITHUB=1 才跑真实 GitHub 同步（只读）")
	}
	ctx := context.Background()
	st := openStore(t)
	if err := syncGitHub(ctx, st, []GitHubRepo{{Owner: "musey168", Repo: "museloop"}}); err != nil {
		t.Fatalf("真实同步 GitHub 失败：%v", err)
	}
	issues, err := st.ListIssues(ctx, store.IssueFilter{Source: "github"})
	if err != nil {
		t.Fatalf("列工单失败：%v", err)
	}
	if len(issues) == 0 {
		t.Fatal("真实同步后应至少有一张 GitHub issue 落库")
	}
	t.Logf("真实同步落库 %d 张 GitHub issue，示例：%s %s", len(issues), issues[0].ID, issues[0].Title)
}
