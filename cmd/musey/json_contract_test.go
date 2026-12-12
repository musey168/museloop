package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/scheduler"
	"github.com/musey168/museloop/internal/server"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

// --json 的输出必须与对应接口返回一致：真起引擎 + 真跑 musey 子进程，
// 把接口原文与命令输出归一后逐键比对（#126 验收：输出与接口一致、可被脚本解析）。
func runJSON(t *testing.T, bin, addr string, args ...string) []byte {
	t.Helper()
	env := append(os.Environ(), "HOME="+t.TempDir())
	out, code := runMuseyProc(t, bin, t.TempDir(), env, append(args, "--addr", addr, "--json")...)
	if code != 0 {
		t.Fatalf("musey %v --json 应退出 0，得到 %d：%s", args, code, out)
	}
	if !json.Valid([]byte(out)) {
		t.Fatalf("musey %v --json 输出不是合法 JSON：%s", args, out)
	}
	return []byte(out)
}

// samePayload 比对命令输出与接口原文（对象或数组都按值比，键序无关）。
func samePayload(t *testing.T, cli, api []byte) {
	t.Helper()
	var want, have any
	if err := json.Unmarshal(api, &want); err != nil {
		t.Fatalf("接口返回不是合法 JSON：%v（%s）", err, api)
	}
	if err := json.Unmarshal(cli, &have); err != nil {
		t.Fatalf("命令输出不是合法 JSON：%v（%s）", err, cli)
	}
	if !reflect.DeepEqual(want, have) {
		t.Errorf("命令 --json 与接口返回不一致\n接口：%s\n命令：%s", api, cli)
	}
}

// listPayload 把接口列表响应的某个数组取出来，与命令输出的数组比对。
func listPayload(t *testing.T, api []byte, key string) []byte {
	t.Helper()
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(api, &envelope); err != nil {
		t.Fatalf("解析接口列表失败：%v", err)
	}
	raw, ok := envelope[key]
	if !ok {
		t.Fatalf("接口列表缺少 %s：%s", key, api)
	}
	return raw
}

func apiGet(t *testing.T, base, path string) []byte {
	t.Helper()
	resp, err := http.Get(base + path)
	if err != nil {
		t.Fatalf("GET %s 失败：%v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读取响应失败：%v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s 状态码 = %d：%s", path, resp.StatusCode, body)
	}
	return body
}

func seedContractTicket(t *testing.T, st *store.Store, id, title, status string) {
	t.Helper()
	if _, err := st.UpsertIssue(context.Background(), store.IssueInput{
		Ticket: model.Ticket{ID: id, Title: title, State: "todo", Labels: []string{}, Extra: map[string]any{}},
		Source: "file", Status: status,
	}); err != nil {
		t.Fatalf("落库工单失败：%v", err)
	}
}

// status / issue list / issue show / project list / project show / run list / run show /
// workspace list / inbox list：逐个与接口原文比对。
func TestCLIJSONMatchesAPI(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, st := startInboxEngine(t)
	base := "http://" + addr
	ctx := context.Background()

	seedContractTicket(t, st, "1", "契约票", "todo")
	if err := st.CreateProject(ctx, store.Project{
		ID: "museloop", Name: "主项目", MaxConcurrent: 2,
		Budget: store.ProjectBudget{DailyUSD: 5, WeeklyUSD: 20, MonthlyUSD: 60, WarnPercent: 80},
	}); err != nil {
		t.Fatalf("建项目失败：%v", err)
	}
	runID, err := st.StartRun(ctx, store.Run{IssueID: "file:1", ProjectID: "museloop", Model: "m"})
	if err != nil {
		t.Fatalf("造运行失败：%v", err)
	}
	if err := st.AppendRunEventForRun(ctx, runID, "file:1", store.RunEventText, "第一段输出", nil); err != nil {
		t.Fatal(err)
	}
	if err := st.FinishRun(ctx, runID, store.RunFinish{Status: store.RunOK, Workspace: "/w/1", CostUSD: 0.25}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveWorkspace(ctx, store.Workspace{
		IssueID: "1", Path: "/ws/1", RepoPath: "/repo", Branch: "feat-1", State: "active",
		CreatedAt: "2026-12-12T00:00:00Z", LastUsedAt: "2026-12-12T00:00:00Z",
	}); err != nil {
		t.Fatalf("登记工作区失败：%v", err)
	}
	inboxID := seedCLIInbox(t, st, "file:119", store.InboxKindVerifyFinal, "请最终验收")

	cases := []struct {
		name string
		args []string
		path string
		key  string // 非空表示接口返回是带包裹的列表
	}{
		{"status", []string{"status"}, "/api/v1/health", ""},
		{"issue list", []string{"issue", "list"}, "/api/v1/issues", "issues"},
		{"issue show", []string{"issue", "show", "file:1"}, "/api/v1/issues/file:1", ""},
		{"project list", []string{"project", "list"}, "/api/v1/projects", "projects"},
		{"project show", []string{"project", "show", "museloop"}, "/api/v1/projects/museloop", ""},
		{"run list", []string{"run", "list"}, "/api/v1/runs", "runs"},
		{"run show", []string{"run", "show", runID}, "/api/v1/runs/" + runID, ""},
		{"workspace list", []string{"workspace", "list"}, "/api/v1/workspaces", "workspaces"},
		{"inbox list", []string{"inbox", "list"}, "/api/v1/inbox", "inbox"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli := runJSON(t, bin, addr, tc.args...)
			api := apiGet(t, base, tc.path)
			if tc.key != "" {
				api = listPayload(t, api, tc.key)
			}
			samePayload(t, cli, api)
		})
	}
	_ = inboxID
}

// workspace clean --json：真删一个终态工单的工作区，报告结构齐全、可被脚本解析，且幂等。
func TestCLIWorkspaceCleanJSONMatchesAPI(t *testing.T) {
	bin := buildMuseyBinary(t)
	ctx := context.Background()

	// 造一个真 git 仓库 + 真 worktree，工单已终态，清理应真删掉它。
	repoDir := t.TempDir()
	gitRun(t, repoDir, "init", "-q")
	gitRun(t, repoDir, "config", "user.email", "t@example.com")
	gitRun(t, repoDir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRun(t, repoDir, "add", ".")
	gitRun(t, repoDir, "commit", "-q", "-m", "init")
	wsRoot := t.TempDir()
	wsPath := filepath.Join(wsRoot, "1")
	gitRun(t, repoDir, "worktree", "add", "-b", "feat-1", wsPath, "HEAD")

	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	seedContractTicket(t, st, "1", "已完成的票", "done")
	if err := st.SaveWorkspace(ctx, store.Workspace{
		IssueID: "1", Path: wsPath, RepoPath: repoDir, Branch: "feat-1", State: "active",
		CreatedAt: "2026-12-12T00:00:00Z", LastUsedAt: "2026-12-12T00:00:00Z",
	}); err != nil {
		t.Fatalf("登记工作区失败：%v", err)
	}
	// 引擎按同一套工作区根接线清理能力（与 serve 一致）。
	eng := server.NewEngine("test")
	eng.SetStore(st)
	eng.SetWorkspaceCleaner(func(ctx context.Context) (workspace.CleanReport, error) {
		return workspace.Clean(ctx, st, wsRoot, workspace.Hooks{})
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: eng.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := ln.Addr().String()

	out := runJSON(t, bin, addr, "workspace", "clean")
	// 同一份报告也能从接口拿到：结构与命令输出一致。
	apiReport := apiPost(t, "http://"+addr, "/api/v1/workspaces/clean")
	var apiShape map[string]any
	if err := json.Unmarshal(apiReport, &apiShape); err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Root    string `json:"root"`
		Removed []struct {
			IssueID string `json:"issue_id"`
			Path    string `json:"path"`
		} `json:"removed"`
	}
	if err := json.Unmarshal(out, &rep); err != nil {
		t.Fatalf("workspace clean --json 应是清理报告：%v\n%s", err, out)
	}
	if len(rep.Removed) != 1 || rep.Removed[0].Path != wsPath {
		t.Fatalf("应真删掉 %s：%s", wsPath, out)
	}
	if _, err := os.Stat(wsPath); !os.IsNotExist(err) {
		t.Errorf("清理后目录应不存在：%v", err)
	}
	// 再清一次：接口与命令都报「已清理」，结构一致（幂等）。
	again := runJSON(t, bin, addr, "workspace", "clean")
	var rep2 map[string]any
	if err := json.Unmarshal(again, &rep2); err != nil {
		t.Fatal(err)
	}
	if removed, _ := rep2["removed"].([]any); len(removed) != 0 {
		t.Fatalf("第二次清理不应再删：%s", again)
	}
	for _, key := range []string{"root", "removed", "skipped", "unanchored"} {
		if _, ok := apiShape[key]; !ok {
			t.Errorf("接口清理报告缺少 %s：%s", key, apiReport)
		}
	}
	samePayload(t, again, apiReport)
}

// apiPost 发一个空体 POST，返回 200 的原始响应。
func apiPost(t *testing.T, base, path string) []byte {
	t.Helper()
	resp, err := http.Post(base+path, "application/json", nil)
	if err != nil {
		t.Fatalf("POST %s 失败：%v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s 状态码 = %d：%s", path, resp.StatusCode, body)
	}
	return body
}

// dispatch --dry-run --json：计划与接口返回一致，且零副作用（不建目录、不改票状态）。
func TestCLIDispatchDryRunJSONMatchesAPI(t *testing.T) {
	bin := buildMuseyBinary(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	const remote = "https://example.com/museloop/cli-contract.git"
	repoDir := t.TempDir()
	gitRun(t, repoDir, "init", "-q")
	gitRun(t, repoDir, "remote", "add", "origin", remote)
	loc, err := repo.Load(ctx, []repo.Spec{{Path: repoDir}}, nil)
	if err != nil {
		t.Fatalf("加载仓库定位失败：%v", err)
	}
	if _, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "1", Title: "演练票", State: "todo", RepoURL: remote, Labels: []string{}, Extra: map[string]any{}},
		Source: "file", Status: "todo",
	}); err != nil {
		t.Fatal(err)
	}
	wsRoot := filepath.Join(t.TempDir(), "ws")
	rc := scheduler.RunOneConfig{
		Store: st, Locator: loc, TasksDir: t.TempDir(), WorkspaceRoot: wsRoot,
		Provider: workspace.CodexProvider{Name: "minimax", Model: "MiniMax-M2.7-highspeed"},
		Holder:   "cli-contract:test",
		NewDriver: func(string, int) harness.Driver {
			return harnesstest.New()
		},
	}
	eng := server.NewEngine("test")
	eng.SetStore(st)
	eng.SetDispatcher(func(ctx context.Context, id string, dryRun bool) (scheduler.DispatchReport, error) {
		return scheduler.Dispatch(ctx, rc, scheduler.DispatchOptions{Mode: scheduler.DispatchManual, IssueID: id, DryRun: dryRun})
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: eng.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	addr := ln.Addr().String()

	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()
	out, code := runMuseyProc(t, bin, cwd, env, "dispatch", "file:1", "--dry-run", "--addr", addr, "--json")
	if code != 0 {
		t.Fatalf("dispatch --dry-run --json 应退出 0，得到 %d：%s", code, out)
	}
	var rep struct {
		Mode   string `json:"mode"`
		DryRun bool   `json:"dry_run"`
		Plan   struct {
			IssueID       string `json:"issue_id"`
			RepoPath      string `json:"repo_path"`
			WorkspacePath string `json:"workspace_path"`
			Model         string `json:"model"`
		} `json:"plan"`
		Result any `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("dispatch --json 应是派工报告：%v\n%s", err, out)
	}
	if !rep.DryRun || rep.Mode != "manual" || rep.Plan.IssueID != "file:1" || rep.Plan.RepoPath != repoDir {
		t.Fatalf("演练计划不对：%s", out)
	}
	if rep.Result != nil {
		t.Errorf("演练不应有产出：%s", out)
	}
	if _, err := os.Stat(rep.Plan.WorkspacePath); !os.IsNotExist(err) {
		t.Errorf("演练不应建工作区目录：%v", err)
	}
	// 接口同一份演练报告：结构一致（工作区路径按同一套规则算）。
	apiBody := apiPostBody(t, "http://"+addr, "/api/v1/issues/file:1/dispatch", `{"dry_run":true}`)
	var apiRep map[string]any
	if err := json.Unmarshal(apiBody, &apiRep); err != nil {
		t.Fatal(err)
	}
	var cliRep map[string]any
	if err := json.Unmarshal([]byte(out), &cliRep); err != nil {
		t.Fatal(err)
	}
	samePayload(t, []byte(out), apiBody)

	iss, err := st.GetIssue(ctx, "file:1")
	if err != nil || iss.Status != "todo" {
		t.Fatalf("演练不应改票状态：%+v err=%v", iss, err)
	}
}

// apiPostBody 发带体 POST，返回 200 的原始响应。
func apiPostBody(t *testing.T, base, path, body string) []byte {
	t.Helper()
	resp, err := http.Post(base+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s 失败：%v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s 状态码 = %d：%s", path, resp.StatusCode, raw)
	}
	return raw
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v 失败：%v\n%s", args, err, out)
	}
}

// 写操作 --json：认领 / 释放 / 建票 / 归档 / 收件箱答复，输出与接口写入后的返回一致。
func TestCLIJSONWriteOpsMatchAPI(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, st := startInboxEngine(t)
	base := "http://" + addr
	ctx := context.Background()
	seedContractTicket(t, st, "1", "契约票", "todo")
	if err := st.CreateProject(ctx, store.Project{ID: "museloop", Name: "主项目"}); err != nil {
		t.Fatalf("建项目失败：%v", err)
	}

	// 认领：命令输出与随后 GET 详情一致（持有人是 cli:<pid>，只比对结构与状态字段）。
	claim := runJSON(t, bin, addr, "issue", "claim", "file:1")
	var claimed map[string]any
	if err := json.Unmarshal(claim, &claimed); err != nil {
		t.Fatal(err)
	}
	if claimed["status"] != "claimed" {
		t.Fatalf("认领后状态应为 claimed：%s", claim)
	}
	samePayload(t, claim, apiGet(t, base, "/api/v1/issues/file:1"))

	release := runJSON(t, bin, addr, "issue", "release", "file:1")
	samePayload(t, release, apiGet(t, base, "/api/v1/issues/file:1"))

	add := runJSON(t, bin, addr, "issue", "add", "命令行建的票")
	var created map[string]any
	if err := json.Unmarshal(add, &created); err != nil {
		t.Fatal(err)
	}
	id, _ := created["id"].(string)
	if !strings.HasPrefix(id, "board:") {
		t.Fatalf("建票应返回 board 工单号：%s", add)
	}
	samePayload(t, add, apiGet(t, base, "/api/v1/issues/"+id))

	archive := runJSON(t, bin, addr, "project", "archive", "museloop")
	samePayload(t, archive, apiGet(t, base, "/api/v1/projects/museloop"))

	inboxID := seedCLIInbox(t, st, "file:119", store.InboxKindHumanGate, "方案行不行？")
	decide := runJSON(t, bin, addr, "inbox", "approve", inboxID, "--note", "同意")
	var envelope struct {
		Inbox []json.RawMessage `json:"inbox"`
	}
	if err := json.Unmarshal(apiGet(t, base, "/api/v1/inbox?state=approved"), &envelope); err != nil {
		t.Fatal(err)
	}
	if len(envelope.Inbox) != 1 {
		t.Fatalf("批准后应有 1 条已处理条目：%d", len(envelope.Inbox))
	}
	samePayload(t, decide, envelope.Inbox[0])
}

// --json 出错时也要能被脚本解析：stdout 给统一错误体（错误码 / 中文说明 / 下一步），退出码非 0。
func TestCLIJSONErrorIsParseable(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, _ := startInboxEngine(t)
	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()

	cmd := exec.Command(bin, "issue", "show", "file:nope", "--addr", addr, "--json")
	cmd.Dir = cwd
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("运行 musey 失败：%v", err)
		}
		code = ee.ExitCode()
	}
	if code == 0 {
		t.Fatalf("不存在的工单应非 0 退出，得到 0：%s", stdout.String())
	}
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
			Next    string `json:"next"`
		} `json:"error"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &body); err != nil {
		t.Fatalf("--json 出错时 stdout 应是统一错误体：%v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if body.Error.Code != "issue_not_found" || body.Error.Message == "" || body.Error.Next == "" {
		t.Fatalf("错误体三段不齐：%+v", body.Error)
	}
	if !strings.Contains(stderr.String(), body.Error.Message) {
		t.Errorf("stderr 仍应给人看的中文说明：%s", stderr.String())
	}
}

// 校验错（rerun 缺说明）不在本地另造一套说法：交给接口判定，CLI 错误体与接口逐字一致（#126）。
func TestCLIInboxRerunMissingNoteMatchesAPI(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, st := startInboxEngine(t)
	base := "http://" + addr
	id := seedCLIInbox(t, st, "file:126", store.InboxKindHumanGate, "补充上下文再跑？")
	path := "/api/v1/inbox/" + id + "/decide"

	env := append(os.Environ(), "HOME="+t.TempDir())
	cmd := exec.Command(bin, "inbox", "rerun", id, "--addr", addr, "--json")
	cmd.Dir, cmd.Env = t.TempDir(), env
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("运行 musey 失败：%v", err)
		}
		code = ee.ExitCode()
	}
	if code != 1 {
		t.Fatalf("缺说明应退出 1，得到 %d：%s", code, stdout.String())
	}

	resp, err := http.Post(base+path, "application/json", strings.NewReader(`{"decision":"rerun"}`))
	if err != nil {
		t.Fatalf("POST %s 失败：%v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	apiBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("接口应回 422，得到 %d：%s", resp.StatusCode, apiBody)
	}
	samePayload(t, stdout.Bytes(), apiBody)
	if !strings.Contains(string(apiBody), "rerun_note_required") {
		t.Errorf("错误码应是 rerun_note_required：%s", apiBody)
	}
}

// 空白标题是校验错（422 title_required），由接口判定；CLI 不在本地另造 bad_request 说法（#126）。
func TestCLIIssueAddBlankTitleMatchesAPI(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, _ := startInboxEngine(t)
	base := "http://" + addr

	env := append(os.Environ(), "HOME="+t.TempDir())
	cmd := exec.Command(bin, "issue", "add", "   ", "--addr", addr, "--json")
	cmd.Dir, cmd.Env = t.TempDir(), env
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	code := 0
	if err := cmd.Run(); err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("运行 musey 失败：%v", err)
		}
		code = ee.ExitCode()
	}
	if code != 1 {
		t.Fatalf("空白标题应退出 1，得到 %d：%s", code, stdout.String())
	}

	resp, err := http.Post(base+"/api/v1/issues", "application/json", strings.NewReader(`{"title":"  "}`))
	if err != nil {
		t.Fatalf("POST /api/v1/issues 失败：%v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	apiBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("接口应回 422，得到 %d：%s", resp.StatusCode, apiBody)
	}
	samePayload(t, stdout.Bytes(), apiBody)
	if !strings.Contains(string(apiBody), "title_required") {
		t.Errorf("错误码应是 title_required：%s", apiBody)
	}
}

// run watch --json：每行一条运行详情 JSON（与 GET /api/v1/runs/{id} 同形），终态后退出。
func TestCLIRunWatchJSONLines(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, st := startInboxEngine(t)
	base := "http://" + addr
	runID, err := st.StartRun(context.Background(), store.Run{IssueID: "file:1", Status: store.RunOK})
	if err != nil {
		t.Fatalf("造运行失败：%v", err)
	}

	out := runJSON(t, bin, addr, "run", "watch", runID)
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		t.Fatal("watch --json 应至少输出一行")
	}
	for _, line := range lines {
		if !json.Valid([]byte(line)) {
			t.Fatalf("watch --json 每行都应是合法 JSON：%s", line)
		}
		samePayload(t, []byte(line), apiGet(t, base, "/api/v1/runs/"+runID))
	}
}

// 本地命令 init / doctor 也支持 --json，输出可被脚本解析。
func TestCLILocalCommandsJSON(t *testing.T) {
	bin := buildMuseyBinary(t)
	home := t.TempDir()
	cwd := t.TempDir()
	env := append(os.Environ(), "HOME="+home)

	out, code := runMuseyProc(t, bin, cwd, env, "init", "--json")
	if code != 0 {
		t.Fatalf("init --json 应退出 0，得到 %d：%s", code, out)
	}
	var files []struct {
		Path    string `json:"path"`
		Created bool   `json:"created"`
	}
	if err := json.Unmarshal([]byte(out), &files); err != nil {
		t.Fatalf("init --json 应是文件结果数组：%v\n%s", err, out)
	}
	if len(files) != 2 {
		t.Fatalf("init 应生成两份配置：%+v", files)
	}
	for _, f := range files {
		if !f.Created {
			t.Errorf("首次 init 应新建 %s：%+v", f.Path, f)
		}
		if _, err := os.Stat(f.Path); err != nil {
			t.Errorf("init 声称生成但文件不在：%s（%v）", f.Path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(cwd, "museloop.yaml")); err != nil {
		t.Errorf("仓库层配置应落在当前目录：%v", err)
	}

	out, code = runMuseyProc(t, bin, cwd, env, "doctor", "--json")
	var checks []struct {
		Name   string `json:"name"`
		Level  string `json:"level"`
		Detail string `json:"detail"`
		Next   string `json:"next"`
	}
	if err := json.Unmarshal([]byte(out), &checks); err != nil {
		t.Fatalf("doctor --json 应是体检项数组：%v\n%s", err, out)
	}
	if len(checks) == 0 {
		t.Fatal("doctor --json 不应为空")
	}
	names := map[string]bool{}
	for _, c := range checks {
		names[c.Name] = true
		if c.Level != "ok" && c.Level != "warn" && c.Level != "fail" {
			t.Errorf("体检等级应是 ok/warn/fail：%+v", c)
		}
		if c.Detail == "" {
			t.Errorf("体检项缺说明：%+v", c)
		}
	}
	for _, want := range []string{"codex 版本", "git", "配置合法性", "磁盘余量", "内存余量"} {
		if !names[want] {
			t.Errorf("doctor --json 缺体检项 %s：%v", want, names)
		}
	}
	t.Logf("doctor --json 退出码 %d，%d 项", code, len(checks))

	out, code = runMuseyProc(t, bin, cwd, env, "version", "--json")
	if code != 0 {
		t.Fatalf("version --json 应退出 0，得到 %d：%s", code, out)
	}
	var ver struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(out), &ver); err != nil || ver.Version == "" {
		t.Fatalf("version --json 应是 {\"version\":\"...\"}：%v\n%s", err, out)
	}
}
