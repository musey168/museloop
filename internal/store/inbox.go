package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// 收件箱条目类型（docs/规格-数据表.md · inbox.kind）：三类需要人介入的票。
const (
	InboxKindHumanGate   = "human_gate"   // 人工门：流程走到这里停下等人批准
	InboxKindVerifyFinal = "verify_final" // 最终人工验收：四层验证的第四层
	InboxKindEscalation  = "escalation"   // 升级：重试到顶，转为需要人
)

// 收件箱条目状态：pending 待处理；其余三个都是已处理，值即人的决策。
const (
	InboxPending  = "pending"
	InboxApproved = "approved"
	InboxRejected = "rejected"
	InboxRerun    = "rerun"
)

// 人的答复（docs/规格-接口.md · POST /api/v1/inbox/{id}/decide）。
const (
	InboxApprove = "approve" // 批准：票按批准继续往下走（当前阶段=验收通过，done）
	InboxReject  = "reject"  // 驳回：打回上游重做（当前阶段=failed，理由留痕）
	// InboxRerun 补充上下文重跑：说明落进运行事件，票回 todo 重新可派。
)

// 收件箱答复的运行事件类型：决策留痕与补充上下文分开，
// 下一回合（#120）只取 inbox_rerun_note 的原样内容喂给 agent。
const (
	RunEventInboxDecision  = "inbox_decision"
	RunEventInboxRerunNote = "inbox_rerun_note"
)

// ErrInboxNotFound 表示按主键查不到收件箱条目。
var ErrInboxNotFound = errors.New("收件箱条目不存在")

// ErrInboxDecided 表示条目已被答复过，不能重复答复。
var ErrInboxDecided = errors.New("收件箱条目已处理，不能重复答复")

var inboxKinds = map[string]bool{InboxKindHumanGate: true, InboxKindVerifyFinal: true, InboxKindEscalation: true}
var inboxStates = map[string]bool{InboxPending: true, InboxApproved: true, InboxRejected: true, InboxRerun: true}
var inboxDecisions = map[string]bool{InboxApprove: true, InboxReject: true, InboxRerun: true}

// inboxDecisionState 把答复动词映射为条目状态（approve→approved、reject→rejected、rerun→rerun）。
var inboxDecisionState = map[string]string{InboxApprove: InboxApproved, InboxReject: InboxRejected, InboxRerun: InboxRerun}

// defaultInboxOptions 是给人的可选动作（docs/规格-数据表.md · inbox.options）。
var defaultInboxOptions = []string{InboxApprove, InboxReject, InboxRerun}

// InboxEntry 是入队输入：哪张票、卡在哪个门、给人看的问题、可选动作与附带证据。
type InboxEntry struct {
	IssueID  string
	Kind     string
	Prompt   string
	Options  []string       // 空则给全部三个动作
	Evidence map[string]any // run_id、PR、门禁输出摘要等给人看的证据
}

// InboxItem 是一条收件箱记录（读模型），字段与 HTTP JSON 对应。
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

// EnqueueInbox 把一张停在人工门的票收进待确认收件箱，返回条目 id。
// 入队条件在这里强制：工单必须处于 waiting_human（达到人工门/最终验收/升级才入队），
// 门禁没过或未过门禁的票（todo/running/done/failed）一律拒绝，从不出现在收件箱。
// 同一张票同一道门同时只有一条待处理：重复入队幂等返回已有条目（#115/#120 复用此入口）。
func (s *Store) EnqueueInbox(ctx context.Context, in InboxEntry) (string, error) {
	issueID := strings.TrimSpace(in.IssueID)
	if issueID == "" {
		return "", fmt.Errorf("收件箱入队缺少工单号")
	}
	kind := strings.TrimSpace(in.Kind)
	if !inboxKinds[kind] {
		return "", fmt.Errorf("收件箱入队类型不合法：%q（可用 human_gate / verify_final / escalation）", in.Kind)
	}
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return "", fmt.Errorf("收件箱入队缺少给人看的问题（prompt）")
	}
	options := defaultInboxOptions
	if len(in.Options) > 0 {
		for _, opt := range in.Options {
			if !inboxDecisions[opt] {
				return "", fmt.Errorf("收件箱可选动作不合法：%q（可用 approve / reject / rerun）", opt)
			}
		}
		options = in.Options
	}
	optionsJSON, err := json.Marshal(options)
	if err != nil {
		return "", fmt.Errorf("编码可选动作失败：%w", err)
	}
	evidence := in.Evidence
	if evidence == nil {
		evidence = map[string]any{}
	}
	evidenceJSON, err := json.Marshal(evidence)
	if err != nil {
		return "", fmt.Errorf("编码证据失败：%w", err)
	}

	var id string
	err = s.Write(ctx, func(tx *sql.Tx) error {
		var status string
		err := tx.QueryRowContext(ctx, "SELECT status FROM issues WHERE id = ?", issueID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("收件箱入队失败：工单 %s 不存在", issueID)
		}
		if err != nil {
			return fmt.Errorf("查询工单状态失败：%w", err)
		}
		if status != "waiting_human" {
			return fmt.Errorf("工单 %s 当前是 %s，未到人工门（waiting_human），不能入收件箱", issueID, status)
		}
		var existing int64
		err = tx.QueryRowContext(ctx,
			"SELECT id FROM inbox WHERE issue_id = ? AND kind = ? AND state = 'pending'", issueID, kind).Scan(&existing)
		if err == nil {
			id = strconv.FormatInt(existing, 10)
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("查询待处理条目失败：%w", err)
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO inbox
			(issue_id, kind, state, prompt, options, evidence, created_at)
			VALUES (?, ?, 'pending', ?, ?, ?, ?)`,
			issueID, kind, prompt, string(optionsJSON), string(evidenceJSON),
			time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			return fmt.Errorf("写入收件箱失败：%w", err)
		}
		n, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("读取收件箱条目 id 失败：%w", err)
		}
		id = strconv.FormatInt(n, 10)
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// ListInbox 列出收件箱，按入队先后排序。state 为空列全部（含已处理，永久保留）；
// 非空则只列该状态（pending / approved / rejected / rerun）。
func (s *Store) ListInbox(ctx context.Context, state string) ([]InboxItem, error) {
	state = strings.TrimSpace(state)
	if state != "" && !inboxStates[state] {
		return nil, fmt.Errorf("收件箱状态不合法：%q（可用 pending / approved / rejected / rerun，留空列全部）", state)
	}
	query := "SELECT id, issue_id, kind, state, prompt, options, evidence, decision, note, created_at, decided_at FROM inbox"
	var args []any
	if state != "" {
		query += " WHERE state = ?"
		args = append(args, state)
	}
	query += " ORDER BY id"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询收件箱失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询，关闭错误无关紧要

	items := []InboxItem{}
	for rows.Next() {
		var it InboxItem
		var id int64
		var optionsJSON, evidenceJSON string
		if err := rows.Scan(&id, &it.IssueID, &it.Kind, &it.State, &it.Prompt,
			&optionsJSON, &evidenceJSON, &it.Decision, &it.Note, &it.CreatedAt, &it.DecidedAt); err != nil {
			return nil, fmt.Errorf("读取收件箱条目失败：%w", err)
		}
		it.ID = strconv.FormatInt(id, 10)
		if err := json.Unmarshal([]byte(optionsJSON), &it.Options); err != nil {
			return nil, fmt.Errorf("解析收件箱可选动作失败（条目 %s）：%w", it.ID, err)
		}
		if err := json.Unmarshal([]byte(evidenceJSON), &it.Evidence); err != nil {
			return nil, fmt.Errorf("解析收件箱证据失败（条目 %s）：%w", it.ID, err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历收件箱失败：%w", err)
	}
	return items, nil
}

// inboxDestination 是答复后票的去向：批准→done（验收通过往下走）、
// 驳回→failed（打回上游重做，理由留痕）、补充上下文重跑→todo（重新可派）。
// #120 接入流程节点后，批准/打回的具体节点路由在流程层做，这里的落库去向不变。
func inboxDestination(decision string) string {
	switch decision {
	case InboxApprove:
		return "done"
	case InboxReject:
		return "failed"
	default:
		return "todo"
	}
}

// DecideInbox 答复一条待处理条目：批准 / 驳回 / 补充上下文重跑。
// 条目状态、人的答复与票的去向在同一写事务里落库，并写一条运行事件留痕；
// rerun 还把人的说明原样落一条 inbox_rerun_note 事件，供下一回合引用。
// 条目不存在报 ErrInboxNotFound；已处理报 ErrInboxDecided（HTTP 层映射 409）。
func (s *Store) DecideInbox(ctx context.Context, id, decision, note string) (InboxItem, error) {
	rowID, err := strconv.ParseInt(strings.TrimSpace(id), 10, 64)
	if err != nil {
		return InboxItem{}, ErrInboxNotFound
	}
	if !inboxDecisions[decision] {
		return InboxItem{}, fmt.Errorf("收件箱决策不合法：%q（可用 approve / reject / rerun）", decision)
	}
	newState := inboxDecisionState[decision]
	note = strings.TrimSpace(note)
	if decision == InboxRerun && note == "" {
		return InboxItem{}, fmt.Errorf("补充上下文重跑必须带说明（note），说明会进入下一回合")
	}
	dest := inboxDestination(decision)
	now := time.Now().UTC().Format(time.RFC3339Nano)

	err = s.Write(ctx, func(tx *sql.Tx) error {
		var issueID, state string
		err := tx.QueryRowContext(ctx, "SELECT issue_id, state FROM inbox WHERE id = ?", rowID).Scan(&issueID, &state)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInboxNotFound
		}
		if err != nil {
			return fmt.Errorf("查询收件箱条目失败：%w", err)
		}
		if state != InboxPending {
			return ErrInboxDecided
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE inbox SET state = ?, decision = ?, note = ?, decided_at = ? WHERE id = ? AND state = 'pending'",
			newState, decision, note, now, rowID); err != nil {
			return fmt.Errorf("更新收件箱条目失败：%w", err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE issues SET status = ?, updated_at = ? WHERE id = ?", dest, now, issueID); err != nil {
			return fmt.Errorf("推进工单去向失败：%w", err)
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE leases SET holder = '', expires_at = ? WHERE issue_id = ?", now, issueID); err != nil {
			return fmt.Errorf("释放租约失败：%w", err)
		}
		if err := appendInboxEvent(ctx, tx, issueID, RunEventInboxDecision,
			inboxDecisionMessage(decision, note),
			map[string]any{"inbox_id": id, "decision": decision, "note": note, "issue_status": dest}, now); err != nil {
			return err
		}
		if decision == InboxRerun {
			if err := appendInboxEvent(ctx, tx, issueID, RunEventInboxRerunNote, note,
				map[string]any{"inbox_id": id}, now); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return InboxItem{}, err
	}
	// 补齐读模型字段（kind/prompt/options/evidence/created_at），答复方拿到完整条目。
	full, err := s.getInboxItem(ctx, rowID)
	if err != nil {
		return InboxItem{}, err
	}
	return full, nil
}

func inboxDecisionMessage(decision, note string) string {
	var b strings.Builder
	switch decision {
	case InboxApprove:
		b.WriteString("人工答复：批准，票按批准继续往下走（done）")
	case InboxReject:
		b.WriteString("人工答复：驳回，票打回上游重做（failed）")
	default:
		b.WriteString("人工答复：补充上下文重跑，票回待派（todo）")
	}
	if note != "" {
		b.WriteString("；说明：" + note)
	}
	return b.String()
}

// appendInboxEvent 在答复的同一事务里写运行事件，保证留痕与状态变更同生共死。
func appendInboxEvent(ctx context.Context, tx *sql.Tx, issueID, kind, message string, data map[string]any, now string) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("编码收件箱事件失败：%w", err)
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO run_events (issue_id, kind, message, data, created_at) VALUES (?, ?, ?, ?, ?)",
		issueID, kind, message, string(payload), now); err != nil {
		return fmt.Errorf("写入收件箱事件失败：%w", err)
	}
	return nil
}

func (s *Store) getInboxItem(ctx context.Context, rowID int64) (InboxItem, error) {
	var it InboxItem
	var id int64
	var optionsJSON, evidenceJSON string
	err := s.db.QueryRowContext(ctx,
		"SELECT id, issue_id, kind, state, prompt, options, evidence, decision, note, created_at, decided_at FROM inbox WHERE id = ?",
		rowID).Scan(&id, &it.IssueID, &it.Kind, &it.State, &it.Prompt,
		&optionsJSON, &evidenceJSON, &it.Decision, &it.Note, &it.CreatedAt, &it.DecidedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return InboxItem{}, ErrInboxNotFound
	}
	if err != nil {
		return InboxItem{}, fmt.Errorf("读取收件箱条目失败：%w", err)
	}
	it.ID = strconv.FormatInt(id, 10)
	if err := json.Unmarshal([]byte(optionsJSON), &it.Options); err != nil {
		return InboxItem{}, fmt.Errorf("解析收件箱可选动作失败（条目 %s）：%w", it.ID, err)
	}
	if err := json.Unmarshal([]byte(evidenceJSON), &it.Evidence); err != nil {
		return InboxItem{}, fmt.Errorf("解析收件箱证据失败（条目 %s）：%w", it.ID, err)
	}
	return it, nil
}
