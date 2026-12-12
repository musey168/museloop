package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/server"
	"github.com/musey168/museloop/internal/store"
)

// newInboxEngine 起真引擎（真 HTTP + 真 SQLite），造一条待确认条目，返回客户端与条目 id。
func newInboxEngine(t *testing.T) (*Client, *store.Store, string) {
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
	if _, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "119", Title: "收件箱客户端票", State: "todo", Labels: []string{}, Extra: map[string]any{}},
		Source: "file", Status: "waiting_human",
	}); err != nil {
		t.Fatal(err)
	}
	id, err := st.EnqueueInbox(ctx, store.InboxEntry{
		IssueID: "file:119", Kind: store.InboxKindVerifyFinal,
		Prompt: "请最终验收", Evidence: map[string]any{"run_id": "run-5"},
	})
	if err != nil {
		t.Fatal(err)
	}
	eng := server.NewEngine("test")
	eng.SetStore(st)
	ts := httptest.NewServer(eng.Handler())
	t.Cleanup(ts.Close)
	return New(addrOf(ts)), st, id
}

func TestClientListInbox(t *testing.T) {
	c, _, id := newInboxEngine(t)
	ctx := context.Background()

	items, err := c.ListInbox(ctx, "")
	if err != nil {
		t.Fatalf("ListInbox 出错：%v", err)
	}
	if len(items) != 1 || items[0].ID != id || items[0].IssueID != "file:119" ||
		items[0].Kind != "verify_final" || items[0].State != "pending" ||
		items[0].Prompt != "请最终验收" || len(items[0].Options) != 3 || items[0].Evidence["run_id"] != "run-5" {
		t.Fatalf("条目字段不齐：%+v", items)
	}

	pending, err := c.ListInbox(ctx, "pending")
	if err != nil || len(pending) != 1 {
		t.Fatalf("state=pending 应命中 1 条：%+v err=%v", pending, err)
	}
	approved, err := c.ListInbox(ctx, "approved")
	if err != nil || len(approved) != 0 {
		t.Fatalf("state=approved 应命中 0 条：%+v err=%v", approved, err)
	}
	t.Logf("客户端列表：%+v", items[0])
}

func TestClientDecideInbox(t *testing.T) {
	c, st, id := newInboxEngine(t)
	ctx := context.Background()

	item, err := c.DecideInbox(ctx, id, "approve", "验收通过")
	if err != nil {
		t.Fatalf("DecideInbox 出错：%v", err)
	}
	if item.State != "approved" || item.Decision != "approve" || item.Note != "验收通过" || item.DecidedAt == "" {
		t.Fatalf("答复留痕不对：%+v", item)
	}
	iss, err := st.GetIssue(ctx, "file:119")
	if err != nil || iss.Status != "done" {
		t.Fatalf("批准后票应 done：%+v err=%v", iss, err)
	}

	// 重复答复：解析为 *APIError（409）。
	_, err = c.DecideInbox(ctx, id, "reject", "")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusConflict || ae.Code != "inbox_already_decided" || ae.Next == "" {
		t.Fatalf("重复答复应解析为 409 APIError：%v", err)
	}

	// 不存在：404。
	_, err = c.DecideInbox(ctx, "9999", "approve", "")
	if !errors.As(err, &ae) || ae.Status != http.StatusNotFound {
		t.Fatalf("不存在应解析为 404 APIError：%v", err)
	}
	t.Logf("客户端答复：%s → %s，票=%s；重复答复 %d %s", id, item.State, iss.Status, ae.Status, ae.Code)
}

// rerun 经客户端：说明原样保留并落事件；缺说明报 422 APIError。
func TestClientDecideInboxRerun(t *testing.T) {
	c, st, id := newInboxEngine(t)
	ctx := context.Background()

	_, err := c.DecideInbox(ctx, id, "rerun", "")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusUnprocessableEntity {
		t.Fatalf("rerun 缺说明应 422：%v", err)
	}

	item, err := c.DecideInbox(ctx, id, "rerun", "补充：先看 015 迁移再动手")
	if err != nil || item.State != "rerun" || item.Note != "补充：先看 015 迁移再动手" {
		t.Fatalf("重跑留痕不对：%+v err=%v", item, err)
	}
	iss, err := st.GetIssue(ctx, "file:119")
	if err != nil || iss.Status != "todo" {
		t.Fatalf("重跑后票应 todo：%+v err=%v", iss, err)
	}
	events, err := st.ListRunEvents(ctx, "file:119")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range events {
		if e.Kind == store.RunEventInboxRerunNote && strings.Contains(e.Message, "补充：先看 015 迁移再动手") {
			found = true
		}
	}
	if !found {
		t.Fatalf("补充上下文应落事件：%+v", events)
	}
}
