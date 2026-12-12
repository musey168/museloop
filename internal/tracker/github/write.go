package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/musey168/museloop/internal/tracker"
)

// managedState 是引擎状态到 GitHub 表示（受管标签 + open/closed）的映射。
// 只操作 museloop: 前缀的标签，其他标签一律不碰。
type managedState struct {
	label  string // 空表示不设受管标签
	closed bool
}

var managedStates = map[string]managedState{
	"todo":          {label: "museloop:todo"},
	"claimed":       {label: "museloop:running"},
	"running":       {label: "museloop:running"},
	"waiting_human": {label: "museloop:waiting-human"},
	"done":          {label: "museloop:done", closed: true},
	"failed":        {label: "museloop:failed"},
	"closed":        {label: "museloop:closed", closed: true},
	"open":          {}, // 平台原生别名：重开并清掉受管标签
}

const managedPrefix = "museloop:"

// WriteState 把引擎工单状态写回 GitHub：先保证 open/closed 与受管标签一致。
// 活动状态先重开再同步标签；终态先同步标签再关闭，失败时返回错误且不碰本地状态。
func (a *Adapter) WriteState(ctx context.Context, id, state string) error {
	number := issueNumber(id)
	if number == "" {
		return &APIError{Kind: "payload", Message: "工单编号不能为空"}
	}
	spec, ok := managedStates[strings.ToLower(strings.TrimSpace(state))]
	if !ok {
		return &APIError{Kind: "payload", Message: fmt.Sprintf(
			"未知工单状态 %q；可选 todo / claimed / running / waiting_human / done / failed / closed", state)}
	}

	if !spec.closed {
		if err := a.setClosed(ctx, number, false); err != nil {
			return fmt.Errorf("重开 issue 失败：%w", err)
		}
	}
	if err := a.syncManagedLabels(ctx, number, spec.label); err != nil {
		return err
	}
	if spec.closed {
		if err := a.setClosed(ctx, number, true); err != nil {
			return fmt.Errorf("关闭 issue 失败：%w", err)
		}
	}
	return nil
}

// WriteComment 在 issue 下发一条 Markdown 评论，返回平台评论 ID（十进制）。
func (a *Adapter) WriteComment(ctx context.Context, id, body string) (string, error) {
	number := issueNumber(id)
	if number == "" {
		return "", &APIError{Kind: "payload", Message: "工单编号不能为空"}
	}
	if strings.TrimSpace(body) == "" {
		return "", &APIError{Kind: "payload", Message: "评论内容不能为空"}
	}

	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return "", &APIError{Kind: "payload", Message: "编码评论失败：" + err.Error()}
	}
	path := "/repos/" + a.owner + "/" + a.repo + "/issues/" + url.PathEscape(number) + "/comments"
	resp, err := a.client.send(ctx, http.MethodPost, path, payload)
	if err != nil {
		return "", err
	}

	var created struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(resp, &created); err != nil {
		return "", &APIError{Kind: "payload", Message: "解析评论创建响应失败：" + err.Error()}
	}
	if created.ID == 0 {
		return "", &APIError{Kind: "payload", Message: "GitHub 返回的评论缺少 ID"}
	}
	return strconv.FormatInt(created.ID, 10), nil
}

func (a *Adapter) setClosed(ctx context.Context, number string, closed bool) error {
	payload := `{"state":"open"}`
	if closed {
		payload = `{"state":"closed","state_reason":"completed"}`
	}
	path := "/repos/" + a.owner + "/" + a.repo + "/issues/" + url.PathEscape(number)
	_, err := a.client.send(ctx, http.MethodPatch, path, []byte(payload))
	return err
}

// syncManagedLabels 确保目标受管标签存在并挂到 issue 上，再删掉其他受管标签。
// target 为空时只清空受管标签。
func (a *Adapter) syncManagedLabels(ctx context.Context, number, target string) error {
	var current []string
	if target == "" {
		labels, err := a.listIssueLabels(ctx, number)
		if err != nil {
			return fmt.Errorf("读取 issue 标签失败：%w", err)
		}
		current = labels
	} else {
		if err := a.ensureLabel(ctx, target); err != nil {
			return fmt.Errorf("确保受管标签 %q 存在失败：%w", target, err)
		}
		labels, err := a.addIssueLabel(ctx, number, target)
		if err != nil {
			return fmt.Errorf("添加受管标签 %q 失败：%w", target, err)
		}
		current = labels
	}

	for _, label := range current {
		if strings.EqualFold(label, target) || !isManagedLabel(label) {
			continue
		}
		if err := a.removeIssueLabel(ctx, number, label); err != nil && !isNotFound(err) {
			return fmt.Errorf("移除受管标签 %q 失败：%w", label, err)
		}
	}
	return nil
}

// ensureLabel 幂等创建仓库标签：已存在（409 或 422 already_exists）视为成功。
func (a *Adapter) ensureLabel(ctx context.Context, label string) error {
	payload, err := json.Marshal(map[string]string{"name": label})
	if err != nil {
		return &APIError{Kind: "payload", Message: "编码标签失败：" + err.Error()}
	}
	path := "/repos/" + a.owner + "/" + a.repo + "/labels"
	_, err = a.client.send(ctx, http.MethodPost, path, payload)
	if err == nil || labelExists(err) {
		return nil
	}
	return err
}

func (a *Adapter) listIssueLabels(ctx context.Context, number string) ([]string, error) {
	path := "/repos/" + a.owner + "/" + a.repo + "/issues/" + url.PathEscape(number) + "/labels"
	resp, err := a.client.get(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	return decodeLabelNames(resp)
}

func (a *Adapter) addIssueLabel(ctx context.Context, number, label string) ([]string, error) {
	payload, err := json.Marshal(map[string][]string{"labels": {label}})
	if err != nil {
		return nil, &APIError{Kind: "payload", Message: "编码标签请求失败：" + err.Error()}
	}
	path := "/repos/" + a.owner + "/" + a.repo + "/issues/" + url.PathEscape(number) + "/labels"
	resp, err := a.client.send(ctx, http.MethodPost, path, payload)
	if err != nil {
		return nil, err
	}
	return decodeLabelNames(resp)
}

func (a *Adapter) removeIssueLabel(ctx context.Context, number, label string) error {
	path := "/repos/" + a.owner + "/" + a.repo + "/issues/" + url.PathEscape(number) +
		"/labels/" + url.PathEscape(label)
	_, err := a.client.send(ctx, http.MethodDelete, path, nil)
	return err
}

func decodeLabelNames(raw []byte) ([]string, error) {
	var labels []rawLabel
	if err := json.Unmarshal(raw, &labels); err != nil {
		return nil, &APIError{Kind: "payload", Message: "解析标签响应失败：" + err.Error()}
	}
	names := make([]string, 0, len(labels))
	for _, l := range labels {
		names = append(names, l.Name)
	}
	return names, nil
}

func isManagedLabel(label string) bool {
	return strings.HasPrefix(strings.ToLower(label), managedPrefix)
}

func labelExists(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Status == http.StatusConflict ||
		(apiErr.Status == http.StatusUnprocessableEntity &&
			strings.Contains(strings.ToLower(apiErr.Message), "already_exists"))
}

func isNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusNotFound
}

// issueNumber 从 "80" 或 "owner/repo#80" 取编号。
func issueNumber(id string) string {
	number := strings.TrimSpace(id)
	if i := strings.LastIndex(number, "#"); i >= 0 {
		number = number[i+1:]
	}
	return strings.TrimSpace(number)
}

var _ tracker.Writer = (*Adapter)(nil)
