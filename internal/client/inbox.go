package client

import (
	"context"
	"net/url"
)

// InboxItem 是一条待确认收件箱记录，字段与引擎 JSON 对应。
type InboxItem struct {
	ID        string         `json:"id"`
	IssueID   string         `json:"issue_id"`
	Kind      string         `json:"kind"`
	State     string         `json:"state"`
	Prompt    string         `json:"prompt"`
	Options   []string       `json:"options"`
	Evidence  map[string]any `json:"evidence"`
	Decision  string         `json:"decision"`
	Note      string         `json:"note"`
	CreatedAt string         `json:"created_at"`
	DecidedAt string         `json:"decided_at"`
}

// ListInbox 调用 GET /api/v1/inbox，state 为空列全部（含已处理）。
func (c *Client) ListInbox(ctx context.Context, state string) ([]InboxItem, error) {
	path := "/api/v1/inbox"
	if state != "" {
		path += "?state=" + url.QueryEscape(state)
	}
	var resp struct {
		Inbox []InboxItem `json:"inbox"`
	}
	if err := c.get(ctx, path, &resp); err != nil {
		return nil, err
	}
	return resp.Inbox, nil
}

// DecideInbox 调用 POST /api/v1/inbox/{id}/decide：批准 / 驳回 / 补充上下文重跑。
func (c *Client) DecideInbox(ctx context.Context, id, decision, note string) (InboxItem, error) {
	var item InboxItem
	err := c.post(ctx, "/api/v1/inbox/"+url.PathEscape(id)+"/decide",
		map[string]string{"decision": decision, "note": note}, &item)
	return item, err
}
