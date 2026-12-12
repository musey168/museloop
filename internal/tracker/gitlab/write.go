package gitlab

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

// managedState 是引擎状态到 GitLab 表示（受管标签 + open/closed）的映射。
// 只操作 museloop: 前缀的标签，其他标签一律不碰。
//
// 写回思路（受管标签解析、标签大小写不敏感去重、state_event 与标签分开执行以避免 GitLab
// 先执行 state_event）参考 Sortie internal/scm/gitlab（label.go、gitlab.go），按 Apache-2.0 §4
// 注明来源；具体实现按 museloop 最小字段集裁剪，非逐行照搬。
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

const (
	managedPrefix     = "museloop:"
	defaultLabelColor = "#1f75cb" // GitLab 建标签时 color 必填，给一个稳定的默认蓝
)

// issueUpdate 是一次 issue 更新请求的 JSON 体，零值字段自动省略。
// GitLab 的 add_labels / remove_labels 是逗号分隔字符串（add 会顺带创建缺失标签）。
type issueUpdate struct {
	StateEvent   string `json:"state_event,omitempty"`
	AddLabels    string `json:"add_labels,omitempty"`
	RemoveLabels string `json:"remove_labels,omitempty"`
}

// WriteState 把引擎工单状态写回 GitLab：先保证 open/closed 与受管标签一致。
// 活动状态先重开再同步标签；终态先同步标签再关闭，失败时返回错误且不碰本地状态。
func (a *Adapter) WriteState(ctx context.Context, id, state string) error {
	iid, err := parseIID(issueIID(id))
	if err != nil {
		return err
	}
	spec, ok := managedStates[strings.ToLower(strings.TrimSpace(state))]
	if !ok {
		return &APIError{Kind: KindPayload, Message: fmt.Sprintf(
			"未知工单状态 %q；可选 todo / claimed / running / waiting_human / done / failed / closed", state)}
	}

	cur, err := a.getCurrentIssue(ctx, iid)
	if err != nil {
		return err
	}
	closedNow := strings.EqualFold(cur.State, "closed")

	if !spec.closed && closedNow {
		if err := a.setStateEvent(ctx, iid, "reopen"); err != nil {
			return fmt.Errorf("重开 issue 失败：%w", err)
		}
	}
	if err := a.applyManagedLabels(ctx, iid, cur.Labels, spec.label); err != nil {
		return err
	}
	if spec.closed && !closedNow {
		if err := a.setStateEvent(ctx, iid, "close"); err != nil {
			return fmt.Errorf("关闭 issue 失败：%w", err)
		}
	}
	return nil
}

// WriteComment 在 issue 下发一条 Markdown 评论（POST notes），返回平台 note ID（十进制）。
func (a *Adapter) WriteComment(ctx context.Context, id, body string) (string, error) {
	iid, err := parseIID(issueIID(id))
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(body) == "" {
		return "", &APIError{Kind: KindPayload, Message: "评论内容不能为空"}
	}

	payload, err := json.Marshal(map[string]string{"body": body})
	if err != nil {
		return "", &APIError{Kind: KindPayload, Message: "编码评论失败：" + err.Error()}
	}
	path := "/projects/" + a.projectPath() + "/issues/" + url.PathEscape(iid) + "/notes"
	resp, err := a.client.send(ctx, http.MethodPost, path, payload)
	if err != nil {
		return "", err
	}

	var created struct {
		ID *int64 `json:"id"` // 指针：body 全被快捷指令吃掉时 GitLab 不返回 id
	}
	if err := json.Unmarshal(resp, &created); err != nil {
		return "", &APIError{Kind: KindPayload, Message: "解析评论创建响应失败：" + err.Error()}
	}
	if created.ID == nil || *created.ID == 0 {
		return "", &APIError{Kind: KindPayload, Message: "GitLab 返回的评论缺少 ID（评论正文可能被当成快捷指令消费）"}
	}
	return strconv.FormatInt(*created.ID, 10), nil
}

// getCurrentIssue 读取当前 issue（拿状态与标签，并确认它确实是 issue 而非 task/incident）。
func (a *Adapter) getCurrentIssue(ctx context.Context, iid string) (rawIssue, error) {
	raw, err := a.client.getIssue(ctx, a.projectPath(), iid)
	if err != nil {
		return rawIssue{}, err
	}
	_, issue, err := decodeIssue(raw)
	if err != nil {
		return rawIssue{}, err
	}
	if issue.IssueType != "" && issue.IssueType != "issue" {
		return rawIssue{}, &APIError{Kind: KindNotFound, Message: "编号 " + iid + " 是 " + issue.IssueType + "，不是 issue"}
	}
	return issue, nil
}

// setStateEvent 只发 state_event（close / reopen），与标签写回分开：
// GitLab 会把同一请求里的 state_event 先于标签执行，混在一起会让关闭/重开早于标签落定。
func (a *Adapter) setStateEvent(ctx context.Context, iid, event string) error {
	payload, err := json.Marshal(issueUpdate{StateEvent: event})
	if err != nil {
		return &APIError{Kind: KindPayload, Message: "编码状态变更失败：" + err.Error()}
	}
	path := "/projects/" + a.projectPath() + "/issues/" + url.PathEscape(iid)
	_, err = a.client.send(ctx, http.MethodPut, path, payload)
	return err
}

// applyManagedLabels 确保目标受管标签存在并挂到 issue 上，再删掉其他受管标签。
// target 为空时只清空受管标签。只增删 museloop: 前缀，绝不碰他人标签。
func (a *Adapter) applyManagedLabels(ctx context.Context, iid string, current []string, target string) error {
	if target != "" {
		if err := a.ensureLabel(ctx, target); err != nil {
			return fmt.Errorf("确保受管标签 %q 存在失败：%w", target, err)
		}
	}

	removes := make([]string, 0, len(current))
	for _, label := range current {
		if !isManagedLabel(label) {
			continue
		}
		if target != "" && strings.EqualFold(label, target) {
			continue
		}
		removes = append(removes, label)
	}

	update := issueUpdate{}
	if target != "" {
		update.AddLabels = target
	}
	if len(removes) > 0 {
		update.RemoveLabels = strings.Join(removes, ",")
	}
	if update.AddLabels == "" && update.RemoveLabels == "" {
		return nil // 已收敛：目标标签已在、无陈旧受管标签，不发无谓请求
	}

	payload, err := json.Marshal(update)
	if err != nil {
		return &APIError{Kind: KindPayload, Message: "编码标签请求失败：" + err.Error()}
	}
	path := "/projects/" + a.projectPath() + "/issues/" + url.PathEscape(iid)
	resp, err := a.client.send(ctx, http.MethodPut, path, payload)
	if err != nil {
		return err
	}

	// GitLab 对无权限的标签编辑可能仍返回 200：用返回的标签列表确认写入真的生效。
	var after rawIssue
	if err := json.Unmarshal(resp, &after); err != nil {
		return &APIError{Kind: KindPayload, Message: "解析标签写回响应失败：" + err.Error()}
	}
	if target != "" && !containsFold(after.Labels, target) {
		return &APIError{Kind: KindPayload, Message: fmt.Sprintf("GitLab 接受了标签 %q，但 issue 未带上它（可能 token 无写权限）", target)}
	}
	for _, label := range removes {
		if containsFold(after.Labels, label) {
			return &APIError{Kind: KindPayload, Message: fmt.Sprintf("GitLab 接受了移除标签 %q，但 issue 仍带着它", label)}
		}
	}
	return nil
}

// ensureLabel 幂等创建项目标签：已存在（409，或 400/422 带 already exists）视为成功。
func (a *Adapter) ensureLabel(ctx context.Context, label string) error {
	payload, err := json.Marshal(map[string]string{"name": label, "color": defaultLabelColor})
	if err != nil {
		return &APIError{Kind: KindPayload, Message: "编码标签失败：" + err.Error()}
	}
	path := "/projects/" + a.projectPath() + "/labels"
	_, err = a.client.send(ctx, http.MethodPost, path, payload)
	if err == nil || labelExists(err) {
		return nil
	}
	return err
}

// issueIID 从 "123" 或 "group/proj#123"（或 gitlab:<host>/<project>#123）取编号。
func issueIID(id string) string {
	iid := strings.TrimSpace(id)
	if i := strings.LastIndex(iid, "#"); i >= 0 {
		iid = iid[i+1:]
	}
	return strings.TrimSpace(iid)
}

// parseIID 校验并返回十进制正整数编号；非数字、0、前导零一律拒绝，不发请求。
func parseIID(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", &APIError{Kind: KindPayload, Message: "工单编号不能为空"}
	}
	if s[0] == '0' && len(s) > 1 {
		return "", &APIError{Kind: KindPayload, Message: "工单编号必须为正整数：" + raw}
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return "", &APIError{Kind: KindPayload, Message: "工单编号必须为正整数：" + raw}
		}
	}
	if s == "0" {
		return "", &APIError{Kind: KindPayload, Message: "工单编号必须为正整数：" + raw}
	}
	return s, nil
}

func isManagedLabel(label string) bool {
	return strings.HasPrefix(strings.ToLower(label), managedPrefix)
}

func containsFold(list []string, want string) bool {
	for _, s := range list {
		if strings.EqualFold(s, want) {
			return true
		}
	}
	return false
}

func labelExists(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.Status == http.StatusConflict {
		return true
	}
	lower := strings.ToLower(apiErr.Message)
	return (apiErr.Status == http.StatusBadRequest || apiErr.Status == http.StatusUnprocessableEntity) &&
		strings.Contains(lower, "already exist")
}

var _ tracker.Writer = (*Adapter)(nil)
