package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// RunEventFailed 是「运行失败」事件类型：交接校验不过等失败态写入 run_events 供运行历史回查。
const RunEventFailed = "failed"

// RunEventWriteback 是「写回平台」事件类型（#81）：状态/评论成功或失败写回 GitHub 时留痕，
// 写回失败只记此事件，不影响本地状态。
const RunEventWriteback = "writeback"

// 门禁命令的运行事件类型：每条命令跑完都落一条，成功失败都进产物快照（#77）。
const (
	RunEventGatePass = "gate_pass"
	RunEventGateFail = "gate_fail"
)

// 回合事件类型（#91）：text 是 agent 文本输出（攒批后成 worker 日志），tool 是一次工具调用。
const (
	RunEventText = "text"
	RunEventTool = "tool"
)

// 成本记账事件类型（生产审计 P1）：缺价时记 price_missing 说明「价格表缺 <model>，无法核算成本」；
// 回合没拿到 token 用量时记 usage_missing，保证「按 0 落账」也有可见来由，不漏账。
const (
	RunEventPriceMissing = "price_missing"
	RunEventUsageMissing = "usage_missing"
)

// RunEvent 是一条运行事件。#91（运行历史）会把这里扩展成完整的工具轨迹与日志关联，
// 本票只写"租约回收"一种，字段保持最小、只增不改。
type RunEvent struct {
	ID        int64  `json:"id"`
	IssueID   string `json:"issue_id"`
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	Data      string `json:"data"` // 原始 JSON 文本
	CreatedAt string `json:"created_at"`
}

// AppendRunEvent 追加一条运行事件，作为「产物快照」接缝：门禁命令的退出码与输出按 kind 落库可查。
// data 为 nil 时落空对象。写入失败明确报错，绝不静默丢弃审计。
func (s *Store) AppendRunEvent(ctx context.Context, issueID, kind, message string, data map[string]any) error {
	return s.appendRunEvent(ctx, "", issueID, kind, message, data)
}

// AppendRunEventForRun 追加一条归属于某次运行的事件，供运行详情与 watch 按运行 ID 回看（#91）。
// 事件同时带 issue_id，老的按工单查询不受影响。
func (s *Store) AppendRunEventForRun(ctx context.Context, runID, issueID, kind, message string, data map[string]any) error {
	return s.appendRunEvent(ctx, runID, issueID, kind, message, data)
}

// appendRunEvent 是两条写入入口共用的落库实现：run_id 为空表示工单级（非某次运行）的事件。
func (s *Store) appendRunEvent(ctx context.Context, runID, issueID, kind, message string, data map[string]any) error {
	// 复制调用方传入的 data，避免把回合号回写进调用方可能复用的 map。
	payload := make(map[string]any, len(data)+1)
	for k, v := range data {
		payload[k] = v
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Write(ctx, func(tx *sql.Tx) error {
		// 归属于某回合的事件把回合序号写进 data.turn（不新增事件列，#110）：按 run 回查出 turn_seq，
		// 文本/工具/门禁等所有挂在 run 上的事件都能看出是哪一轮。run_id 为空（工单级事件）不写。
		if runID != "" {
			var turnSeq int
			err := tx.QueryRowContext(ctx, "SELECT turn_seq FROM runs WHERE id = ?", runID).Scan(&turnSeq)
			if err == nil {
				payload["turn"] = turnSeq
			} else if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("查询回合序号失败：%w", err)
			}
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("序列化运行事件失败：%w", err)
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO run_events (issue_id, run_id, kind, message, data, created_at) VALUES (?, ?, ?, ?, ?, ?)",
			issueID, runID, kind, message, string(raw), now,
		)
		if err != nil {
			return fmt.Errorf("写入运行事件失败：%w", err)
		}
		return nil
	})
}

// ListRunEvents 按工单列出运行事件，按写入顺序稳定排序。
func (s *Store) ListRunEvents(ctx context.Context, issueID string) ([]RunEvent, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, issue_id, kind, message, data, created_at FROM run_events WHERE issue_id = ? ORDER BY id",
		issueID,
	)
	if err != nil {
		return nil, fmt.Errorf("查询运行事件失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询，关闭错误无关紧要

	events := []RunEvent{}
	for rows.Next() {
		var e RunEvent
		if err := rows.Scan(&e.ID, &e.IssueID, &e.Kind, &e.Message, &e.Data, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("读取运行事件失败：%w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历运行事件失败：%w", err)
	}
	return events, nil
}

// ListRunEventsByRun 按运行 ID 列出事件（id > since，便于 watch 增量拉取），按写入顺序稳定排序。
func (s *Store) ListRunEventsByRun(ctx context.Context, runID string, since int64) ([]RunEvent, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, issue_id, kind, message, data, created_at FROM run_events WHERE run_id = ? AND id > ? ORDER BY id",
		runID, since,
	)
	if err != nil {
		return nil, fmt.Errorf("查询运行事件失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询，关闭错误无关紧要

	events := []RunEvent{}
	for rows.Next() {
		var e RunEvent
		if err := rows.Scan(&e.ID, &e.IssueID, &e.Kind, &e.Message, &e.Data, &e.CreatedAt); err != nil {
			return nil, fmt.Errorf("读取运行事件失败：%w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历运行事件失败：%w", err)
	}
	return events, nil
}
