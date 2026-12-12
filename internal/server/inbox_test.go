package server

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/store"
)

// seedInboxWaiting 造一张停在人工门的票并入收件箱，返回条目 id。
func seedInboxWaiting(t *testing.T, st *store.Store, id, prompt string) string {
	t.Helper()
	ctx := context.Background()
	seedIssue(t, st, strings.TrimPrefix(id, "file:"), "收件箱票", "", "waiting_human", nil)
	inboxID, err := st.EnqueueInbox(ctx, store.InboxEntry{
		IssueID: id, Kind: store.InboxKindVerifyFinal, Prompt: prompt,
		Evidence: map[string]any{"run_id": "run-77", "pr": 12},
	})
	if err != nil {
		t.Fatalf("入收件箱失败：%v", err)
	}
	return inboxID
}

// 真 HTTP + 真 SQLite：列表条目齐全（工单、门、问题、动作、证据），空列表为 []。
func TestInboxListOverHTTP(t *testing.T) {
	ts, st := newIssueServer(t)
	status, body := getJSON(t, ts.URL+"/api/v1/inbox")
	if status != http.StatusOK {
		t.Fatalf("收件箱列表状态码 = %d", status)
	}
	if items, ok := body["inbox"].([]any); !ok || len(items) != 0 {
		t.Fatalf("空收件箱应返回 []：%#v", body)
	}

	id := seedInboxWaiting(t, st, "file:119", "PR #12 已就绪，请做最终人工验收")
	status, body = getJSON(t, ts.URL+"/api/v1/inbox")
	if status != http.StatusOK {
		t.Fatalf("收件箱列表状态码 = %d", status)
	}
	items := body["inbox"].([]any)
	if len(items) != 1 {
		t.Fatalf("应有 1 条，得到 %d", len(items))
	}
	it := items[0].(map[string]any)
	if it["id"] != id || it["issue_id"] != "file:119" || it["kind"] != "verify_final" || it["state"] != "pending" {
		t.Fatalf("条目字段不对：%#v", it)
	}
	if it["prompt"] != "PR #12 已就绪，请做最终人工验收" {
		t.Fatalf("给人看的问题丢失：%#v", it)
	}
	if opts, _ := it["options"].([]any); len(opts) != 3 {
		t.Fatalf("可选动作应有 3 个：%#v", it["options"])
	}
	ev, _ := it["evidence"].(map[string]any)
	if ev["run_id"] != "run-77" {
		t.Fatalf("证据丢失：%#v", it["evidence"])
	}
	t.Logf("HTTP 列表条目：%v", it)
}

// ?state= 过滤；非法 state 报 400 统一错误体。
func TestInboxListStateFilter(t *testing.T) {
	ts, st := newIssueServer(t)
	id := seedInboxWaiting(t, st, "file:119", "请确认")

	_, body := getJSON(t, ts.URL+"/api/v1/inbox?state=pending")
	if len(body["inbox"].([]any)) != 1 {
		t.Fatalf("state=pending 应命中 1 条：%#v", body)
	}
	_, body = getJSON(t, ts.URL+"/api/v1/inbox?state=approved")
	if len(body["inbox"].([]any)) != 0 {
		t.Fatalf("state=approved 应命中 0 条：%#v", body)
	}

	status, body := postJSON(t, ts.URL+"/api/v1/inbox/"+id+"/decide", `{"decision":"approve","note":"同意"}`)
	if status != http.StatusOK {
		t.Fatalf("批准状态码 = %d：%#v", status, body)
	}
	_, body = getJSON(t, ts.URL+"/api/v1/inbox?state=approved")
	if len(body["inbox"].([]any)) != 1 {
		t.Fatalf("批准后 state=approved 应命中 1 条：%#v", body)
	}
	_, body = getJSON(t, ts.URL+"/api/v1/inbox?state=pending")
	if len(body["inbox"].([]any)) != 0 {
		t.Fatalf("批准后待处理应为 0：%#v", body)
	}

	status, body = getJSON(t, ts.URL+"/api/v1/inbox?state=whatever")
	if status != http.StatusBadRequest {
		t.Fatalf("非法 state 应 400，得到 %d", status)
	}
	errorField(t, body)
}

// 批准：条目已处理留痕，票 done；重复答复 409；不存在 404。
func TestInboxDecideApproveOverHTTP(t *testing.T) {
	ts, st := newIssueServer(t)
	id := seedInboxWaiting(t, st, "file:119", "请最终验收")

	status, body := postJSON(t, ts.URL+"/api/v1/inbox/"+id+"/decide", `{"decision":"approve","note":"验收通过"}`)
	if status != http.StatusOK {
		t.Fatalf("批准状态码 = %d：%#v", status, body)
	}
	if body["state"] != "approved" || body["decision"] != "approve" || body["note"] != "验收通过" || body["decided_at"] == "" {
		t.Fatalf("批准响应留痕不对：%#v", body)
	}
	iss, err := st.GetIssue(context.Background(), "file:119")
	if err != nil || iss.Status != "done" {
		t.Fatalf("批准后票应 done：%+v err=%v", iss, err)
	}

	status, body = postJSON(t, ts.URL+"/api/v1/inbox/"+id+"/decide", `{"decision":"reject"}`)
	if status != http.StatusConflict {
		t.Fatalf("重复答复应 409，得到 %d：%#v", status, body)
	}
	if e := errorField(t, body); e["code"] != "inbox_already_decided" {
		t.Fatalf("重复答复错误码不对：%#v", e)
	}

	status, body = postJSON(t, ts.URL+"/api/v1/inbox/9999/decide", `{"decision":"approve"}`)
	if status != http.StatusNotFound {
		t.Fatalf("不存在的条目应 404，得到 %d", status)
	}
	errorField(t, body)
	t.Log("批准 200、重复答复 409、不存在 404，统一错误体齐全")
}

// 驳回与补充上下文重跑经 HTTP：票的去向与留痕。
func TestInboxDecideRejectAndRerunOverHTTP(t *testing.T) {
	ts, st := newIssueServer(t)
	rejectID := seedInboxWaiting(t, st, "file:119", "方案行不行？")
	status, body := postJSON(t, ts.URL+"/api/v1/inbox/"+rejectID+"/decide", `{"decision":"reject","note":"打回重做"}`)
	if status != http.StatusOK || body["state"] != "rejected" {
		t.Fatalf("驳回应 200 且 state=rejected：%d %#v", status, body)
	}
	iss, err := st.GetIssue(context.Background(), "file:119")
	if err != nil || iss.Status != "failed" {
		t.Fatalf("驳回后票应 failed：%+v err=%v", iss, err)
	}

	rerunID := seedInboxWaiting(t, st, "file:120", "重试到顶，需要人")
	status, body = postJSON(t, ts.URL+"/api/v1/inbox/"+rerunID+"/decide",
		`{"decision":"rerun","note":"先跑 go test 再改迁移"}`)
	if status != http.StatusOK || body["state"] != "rerun" || body["note"] != "先跑 go test 再改迁移" {
		t.Fatalf("重跑应 200 且说明保留：%d %#v", status, body)
	}
	iss, err = st.GetIssue(context.Background(), "file:120")
	if err != nil || iss.Status != "todo" {
		t.Fatalf("重跑后票应回 todo：%+v err=%v", iss, err)
	}
	events, err := st.ListRunEvents(context.Background(), "file:120")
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
		t.Fatalf("补充上下文应落运行事件：%+v", events)
	}
	t.Log("驳回→failed、重跑→todo，说明原样留痕")
}

// 参数校验：坏 JSON 400、未知决策 400、rerun 缺说明 422、方法不对 405。
func TestInboxDecideValidation(t *testing.T) {
	ts, st := newIssueServer(t)
	id := seedInboxWaiting(t, st, "file:119", "请确认")

	status, body := postJSON(t, ts.URL+"/api/v1/inbox/"+id+"/decide", `{bad json`)
	if status != http.StatusBadRequest {
		t.Fatalf("坏 JSON 应 400，得到 %d", status)
	}
	errorField(t, body)

	status, body = postJSON(t, ts.URL+"/api/v1/inbox/"+id+"/decide", `{"decision":"whatever"}`)
	if status != http.StatusBadRequest {
		t.Fatalf("未知决策应 400，得到 %d", status)
	}
	errorField(t, body)

	status, body = postJSON(t, ts.URL+"/api/v1/inbox/"+id+"/decide", `{"decision":"rerun"}`)
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("rerun 缺说明应 422，得到 %d", status)
	}
	errorField(t, body)

	status, body = getJSON(t, ts.URL+"/api/v1/inbox/"+id+"/decide")
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("GET decide 应 405，得到 %d", status)
	}
	errorField(t, body)

	status, body = postJSON(t, ts.URL+"/api/v1/inbox", "")
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("POST 列表应 405，得到 %d", status)
	}
	errorField(t, body)

	status, body = getJSON(t, ts.URL+"/api/v1/inbox/"+id+"/whatever")
	if status != http.StatusNotFound {
		t.Fatalf("未知动作应 404，得到 %d", status)
	}
	errorField(t, body)
}

// 未接状态库时 503；门禁没过的票从不出现在收件箱（入队条件在 store 强制）。
func TestInboxUnavailableAndGateGuard(t *testing.T) {
	ts := newTestServer(t)
	status, body := getJSON(t, ts.URL+"/api/v1/inbox")
	if status != http.StatusServiceUnavailable {
		t.Fatalf("无状态库应 503，得到 %d", status)
	}
	errorField(t, body)

	ts2, st := newIssueServer(t)
	seedIssue(t, st, "114", "门禁没过的票", "", "failed", nil)
	if _, err := st.EnqueueInbox(context.Background(), store.InboxEntry{
		IssueID: "file:114", Kind: store.InboxKindHumanGate, Prompt: "不该出现",
	}); err == nil {
		t.Fatal("门禁没过（failed）的票不应能入收件箱")
	}
	_, body = getJSON(t, ts2.URL+"/api/v1/inbox")
	if len(body["inbox"].([]any)) != 0 {
		t.Fatalf("门禁没过的票不应出现在收件箱：%#v", body)
	}
	t.Log("503 统一错误体；门禁没过的票被入队条件挡住")
}
