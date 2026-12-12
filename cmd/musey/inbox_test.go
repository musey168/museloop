package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/server"
	"github.com/musey168/museloop/internal/store"
)

// startInboxEngine 在随机回环端口起真引擎（真 HTTP + 真 SQLite），返回地址与状态库。
func startInboxEngine(t *testing.T) (string, *store.Store) {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "musey.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	eng := server.NewEngine("test")
	eng.SetStore(st)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: eng.Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String(), st
}

func seedCLIInbox(t *testing.T, st *store.Store, id, kind, prompt string) string {
	t.Helper()
	ctx := context.Background()
	if _, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: strings.TrimPrefix(id, "file:"), Title: "CLI 收件箱票", State: "todo", Labels: []string{}, Extra: map[string]any{}},
		Source: "file", Status: "waiting_human",
	}); err != nil {
		t.Fatal(err)
	}
	inboxID, err := st.EnqueueInbox(ctx, store.InboxEntry{
		IssueID: id, Kind: kind, Prompt: prompt,
		Evidence: map[string]any{"run_id": "run-119", "pr": 12},
	})
	if err != nil {
		t.Fatal(err)
	}
	return inboxID
}

// 验收：命令行列收件箱，中文且信息齐全（工单、门、问题、动作、证据），--json 供脚本处理。
func TestInboxCLIListChineseAndJSON(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, st := startInboxEngine(t)
	id := seedCLIInbox(t, st, "file:119", store.InboxKindVerifyFinal, "PR #12 已就绪，请做最终人工验收")
	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()

	out, code := runMuseyProc(t, bin, cwd, env, "inbox", "list", "--addr", addr)
	if code != 0 {
		t.Fatalf("inbox list 应退出 0，得到 %d：%s", code, out)
	}
	for _, want := range []string{id, "file:119", "最终人工验收", "待处理", "PR #12 已就绪", "批准", "驳回", "补充上下文重跑", "run-119"} {
		if !strings.Contains(out, want) {
			t.Errorf("inbox list 输出缺 %q：%s", want, out)
		}
	}
	t.Logf("中文列表输出：\n%s", out)

	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "list", "--addr", addr, "--json")
	if code != 0 {
		t.Fatalf("inbox list --json 应退出 0，得到 %d：%s", code, out)
	}
	var items []struct {
		ID       string         `json:"id"`
		IssueID  string         `json:"issue_id"`
		Kind     string         `json:"kind"`
		State    string         `json:"state"`
		Prompt   string         `json:"prompt"`
		Options  []string       `json:"options"`
		Evidence map[string]any `json:"evidence"`
	}
	if err := json.Unmarshal([]byte(out), &items); err != nil {
		t.Fatalf("--json 输出应是合法 JSON 数组：%v\n%s", err, out)
	}
	if len(items) != 1 || items[0].ID != id || items[0].IssueID != "file:119" ||
		items[0].State != "pending" || len(items[0].Options) != 3 || items[0].Evidence["run_id"] != "run-119" {
		t.Fatalf("JSON 条目不齐：%+v", items)
	}
	t.Logf("JSON 输出：%s", out)
}

// 空收件箱：中文提示，--json 为 []。
func TestInboxCLIListEmpty(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, _ := startInboxEngine(t)
	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()

	out, code := runMuseyProc(t, bin, cwd, env, "inbox", "list", "--addr", addr)
	if code != 0 || !strings.Contains(out, "没有待确认") {
		t.Fatalf("空收件箱应中文提示，得到 %d：%s", code, out)
	}
	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "list", "--addr", addr, "--json")
	if code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("空收件箱 --json 应为 []，得到 %d：%s", code, out)
	}
}

// 验收：四类操作——列出（上一用例）、批准、驳回、补充上下文重跑；答复后状态与去向留痕。
func TestInboxCLIDecideApproveRejectRerun(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, st := startInboxEngine(t)
	ctx := context.Background()
	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()

	approveID := seedCLIInbox(t, st, "file:119", store.InboxKindVerifyFinal, "请最终验收")
	out, code := runMuseyProc(t, bin, cwd, env, "inbox", "approve", approveID, "--note", "验收通过", "--addr", addr)
	if code != 0 {
		t.Fatalf("approve 应退出 0，得到 %d：%s", code, out)
	}
	if !strings.Contains(out, "已批准") || !strings.Contains(out, "done") {
		t.Fatalf("approve 输出应说明已批准与去向：%s", out)
	}
	iss, err := st.GetIssue(ctx, "file:119")
	if err != nil || iss.Status != "done" {
		t.Fatalf("批准后票应 done：%+v err=%v", iss, err)
	}
	t.Logf("批准输出：%s", out)

	rejectID := seedCLIInbox(t, st, "file:120", store.InboxKindHumanGate, "方案行不行？")
	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "reject", rejectID, "--note", "打回重做", "--addr", addr)
	if code != 0 || !strings.Contains(out, "已驳回") || !strings.Contains(out, "failed") {
		t.Fatalf("reject 应退出 0 且说明去向，得到 %d：%s", code, out)
	}
	iss, err = st.GetIssue(ctx, "file:120")
	if err != nil || iss.Status != "failed" {
		t.Fatalf("驳回后票应 failed：%+v err=%v", iss, err)
	}
	t.Logf("驳回输出：%s", out)

	rerunID := seedCLIInbox(t, st, "file:121", store.InboxKindEscalation, "重试到顶，需要人")
	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "rerun", rerunID, "--note", "先跑 go test 再改迁移", "--addr", addr)
	if code != 0 || !strings.Contains(out, "已安排重跑") || !strings.Contains(out, "todo") {
		t.Fatalf("rerun 应退出 0 且说明去向，得到 %d：%s", code, out)
	}
	iss, err = st.GetIssue(ctx, "file:121")
	if err != nil || iss.Status != "todo" {
		t.Fatalf("重跑后票应 todo：%+v err=%v", iss, err)
	}
	events, err := st.ListRunEvents(ctx, "file:121")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events {
		if e.Kind == store.RunEventInboxRerunNote && strings.Contains(e.Message, "先跑 go test 再改迁移") {
			found = true
		}
	}
	if !found {
		t.Fatalf("补充上下文应落事件：%+v", events)
	}
	t.Logf("重跑输出：%s", out)

	// 已处理条目在 list --state approved 里可回查，留痕齐全。
	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "list", "--state", "approved", "--addr", addr)
	if code != 0 || !strings.Contains(out, approveID) || !strings.Contains(out, "已批准") || !strings.Contains(out, "验收通过") {
		t.Fatalf("已批准条目应可回查留痕，得到 %d：%s", code, out)
	}

	// --json 答复输出。
	rerun2ID := seedCLIInbox(t, st, "file:122", store.InboxKindHumanGate, "再确认一次")
	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "approve", rerun2ID, "--json", "--addr", addr)
	if code != 0 {
		t.Fatalf("approve --json 应退出 0，得到 %d：%s", code, out)
	}
	var item map[string]any
	if err := json.Unmarshal([]byte(out), &item); err != nil {
		t.Fatalf("approve --json 应是合法 JSON：%v\n%s", err, out)
	}
	if item["state"] != "approved" || item["decision"] != "approve" {
		t.Fatalf("JSON 答复留痕不对：%#v", item)
	}
}

// rerun 不带说明：由接口判校验错（422），CLI 原样透出中文说明并退出 1；重复答复报 409 中文错误。
func TestInboxCLIErrors(t *testing.T) {
	bin := buildMuseyBinary(t)
	addr, st := startInboxEngine(t)
	id := seedCLIInbox(t, st, "file:119", store.InboxKindHumanGate, "确认？")
	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()

	out, code := runMuseyProc(t, bin, cwd, env, "inbox", "rerun", id, "--addr", addr)
	if code != 1 || !strings.Contains(out, "说明") {
		t.Fatalf("rerun 缺说明应报错退出 1，得到 %d：%s", code, out)
	}

	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "approve", id, "--addr", addr)
	if code != 0 {
		t.Fatalf("首次批准应成功：%s", out)
	}
	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "approve", id, "--addr", addr)
	if code != 1 || !strings.Contains(out, "已处理") {
		t.Fatalf("重复答复应报错退出 1，得到 %d：%s", code, out)
	}

	out, code = runMuseyProc(t, bin, cwd, env, "inbox", "approve", "9999", "--addr", addr)
	if code != 1 || !strings.Contains(out, "不存在") {
		t.Fatalf("不存在的条目应报错退出 1，得到 %d：%s", code, out)
	}
	t.Logf("错误输出示例：%s", out)
}

// 历史坑：--help 只打印用法、退出 0、绝不误执行（不连引擎、不改状态）。
func TestInboxCLIHelpDoesNotExecute(t *testing.T) {
	bin := buildMuseyBinary(t)
	env := append(os.Environ(), "HOME="+t.TempDir())
	cwd := t.TempDir()

	for _, args := range [][]string{
		{"inbox", "--help"},
		{"inbox", "-h"},
		{"inbox", "list", "--help"},
		{"inbox", "approve", "--help"},
		{"inbox", "reject", "-h"},
		{"inbox", "rerun", "--help"},
	} {
		out, code := runMuseyProc(t, bin, cwd, env, args...)
		if code != 0 {
			t.Fatalf("%v 应退出 0（未连引擎），得到 %d：%s", args, code, out)
		}
		if !strings.Contains(out, "musey inbox") {
			t.Errorf("%v 应打印 inbox 用法：%s", args, out)
		}
	}
}
