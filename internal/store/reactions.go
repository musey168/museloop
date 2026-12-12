package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 反应状态（docs/规格-数据表.md · reactions.state）：
// pending 待处理（继续盯）、fired 已触发续跑、exhausted 已用尽（次数到上限）、escalated 已升级（交给人）。
const (
	ReactionPending   = "pending"
	ReactionFired     = "fired"
	ReactionExhausted = "exhausted"
	ReactionEscalated = "escalated"
)

// ReactionStates 是四态的固定顺序，供状态分布查询与展示稳定输出。
var ReactionStates = []string{ReactionPending, ReactionFired, ReactionExhausted, ReactionEscalated}

// reactionStates 是状态白名单：写入非法状态直接报错，不让状态分布出现第五态。
var reactionStates = map[string]bool{
	ReactionPending: true, ReactionFired: true, ReactionExhausted: true, ReactionEscalated: true,
}

// reactionPollableStates 是还会被自动轮询的状态；已用尽与已升级不再自动重试，等人处理。
var reactionPollableStates = []string{ReactionPending, ReactionFired}

// Reaction 是 reactions 表的一行：一张票的一类反应的完整状态与轮询节奏。
// 时间列以 Unix 纳秒存（见 014_reactions.sql），零值表示「从未」。
type Reaction struct {
	ID               int64     `json:"id"`
	IssueID          string    `json:"issue_id"`
	Kind             string    `json:"kind"`
	State            string    `json:"state"`
	Attempts         int       `json:"attempts"`
	PollFailures     int       `json:"poll_failures"`
	Enabled          bool      `json:"enabled"`
	LastCheckedAt    time.Time `json:"last_checked_at"`
	NextCheckAt      time.Time `json:"next_check_at"`
	CooldownUntil    time.Time `json:"cooldown_until"`
	Fingerprint      string    `json:"fingerprint"`
	FiredFingerprint string    `json:"fired_fingerprint"`
	Payload          string    `json:"payload"`
	Detail           string    `json:"detail"`
	CreatedAt        string    `json:"created_at"`
	UpdatedAt        string    `json:"updated_at"`
}

// ReactionFire 是一次真正触发续跑要落的事实：第几次、喂回 agent 的内容、事实指纹、冷却与下次检查时间。
type ReactionFire struct {
	At            time.Time
	Attempts      int
	Fingerprint   string
	Payload       string
	CooldownUntil time.Time
	NextCheckAt   time.Time
}

// ReactionFilter 是反应列表的过滤条件，空字段表示不过滤。
type ReactionFilter struct {
	IssueID string
	Kind    string
	State   string
}

// reactionColumns 是列清单，查询与扫描共用，避免两处漂移。
const reactionColumns = "id, issue_id, kind, state, attempts, poll_failures, enabled, " +
	"last_checked_at, next_check_at, cooldown_until, fingerprint, fired_fingerprint, payload, detail, created_at, updated_at"

// EnsureReaction 登记「这张票要盯这一类反应」：无行则插入 pending，已有行原样保留（幂等）。
// 派工收尾与重启重建都调它，不会把已记的触发次数、冷却与关停开关冲掉。
// enabled 只在首次建行时生效；返回是否真的新建了行。
func (s *Store) EnsureReaction(ctx context.Context, issueID, kind string, enabled bool, now time.Time) (bool, error) {
	if strings.TrimSpace(issueID) == "" || strings.TrimSpace(kind) == "" {
		return false, fmt.Errorf("登记反应缺少工单号或反应类别（issue_id / kind）")
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	created := false
	flag := 0
	if enabled {
		flag = 1
	}
	err := s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO reactions
			(issue_id, kind, state, attempts, poll_failures, enabled, last_checked_at, next_check_at,
			 cooldown_until, fingerprint, fired_fingerprint, payload, detail, created_at, updated_at)
			VALUES (?, ?, ?, 0, 0, ?, 0, ?, 0, '', '', '{}', '', ?, ?)
			ON CONFLICT(issue_id, kind) DO NOTHING`,
			issueID, kind, ReactionPending, flag, now.UnixNano(), stamp, stamp)
		if err != nil {
			return fmt.Errorf("登记反应失败：%w", err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			created = true
		}
		return nil
	})
	return created, err
}

// GetReaction 读一票一类的反应；不存在时 ok=false。
func (s *Store) GetReaction(ctx context.Context, issueID, kind string) (Reaction, bool, error) {
	row := s.db.QueryRowContext(ctx,
		"SELECT "+reactionColumns+" FROM reactions WHERE issue_id = ? AND kind = ?", issueID, kind)
	r, err := scanReaction(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Reaction{}, false, nil
	}
	if err != nil {
		return Reaction{}, false, fmt.Errorf("查询反应失败：%w", err)
	}
	return r, true, nil
}

// ListReactions 按过滤条件列出反应，按工单号与类别稳定排序。
func (s *Store) ListReactions(ctx context.Context, f ReactionFilter) ([]Reaction, error) {
	var where []string
	var args []any
	if f.IssueID != "" {
		where = append(where, "issue_id = ?")
		args = append(args, f.IssueID)
	}
	if f.Kind != "" {
		where = append(where, "kind = ?")
		args = append(args, f.Kind)
	}
	if f.State != "" {
		where = append(where, "state = ?")
		args = append(args, f.State)
	}
	query := "SELECT " + reactionColumns + " FROM reactions"
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY issue_id, kind"
	return s.queryReactions(ctx, query, args...)
}

// ListDueReactions 列出某一类到期待检查的反应：只取还开着、状态仍可轮询、next_check_at<=now 的行。
// 各类各查一次，因此一类的周期长短不影响另一类（#123 独立轮询）。
func (s *Store) ListDueReactions(ctx context.Context, kind string, now time.Time, limit int) ([]Reaction, error) {
	if limit <= 0 {
		limit = 100
	}
	placeholders := make([]string, len(reactionPollableStates))
	args := []any{kind}
	for i, st := range reactionPollableStates {
		placeholders[i] = "?"
		args = append(args, st)
	}
	args = append(args, now.UnixNano(), limit)
	query := "SELECT " + reactionColumns + " FROM reactions WHERE kind = ? AND enabled = 1 AND state IN (" +
		strings.Join(placeholders, ",") + ") AND next_check_at <= ? ORDER BY next_check_at, id LIMIT ?"
	return s.queryReactions(ctx, query, args...)
}

// ListActiveReactions 列出最近活动窗口内、仍需继续盯的反应（重启重建用，#124）：
// 只取还开着、状态仍可轮询、updated_at 不早于 since 的行。已用尽/已升级不重建，等人处理。
// updated_at 以 RFC3339Nano(UTC) 存，按秒级前缀比较，避开变长纳秒小数导致的字典序误判。
func (s *Store) ListActiveReactions(ctx context.Context, since time.Time) ([]Reaction, error) {
	placeholders := make([]string, len(reactionPollableStates))
	args := []any{}
	for i, st := range reactionPollableStates {
		placeholders[i] = "?"
		args = append(args, st)
	}
	args = append(args, since.UTC().Format("2006-01-02T15:04:05"))
	query := "SELECT " + reactionColumns + " FROM reactions WHERE enabled = 1 AND state IN (" +
		strings.Join(placeholders, ",") + ") AND substr(updated_at, 1, 19) >= ? ORDER BY issue_id, kind"
	return s.queryReactions(ctx, query, args...)
}

// ReactionStateCounts 返回某一类的四态分布（kind 为空则统计全部类）；没有行的状态计 0，四态恒可分。
func (s *Store) ReactionStateCounts(ctx context.Context, kind string) (map[string]int, error) {
	counts := make(map[string]int, len(ReactionStates))
	for _, st := range ReactionStates {
		counts[st] = 0
	}
	query := "SELECT state, COUNT(*) FROM reactions"
	var args []any
	if kind != "" {
		query += " WHERE kind = ?"
		args = append(args, kind)
	}
	query += " GROUP BY state"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("统计反应状态分布失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询，关闭错误无关紧要
	for rows.Next() {
		var state string
		var n int
		if err := rows.Scan(&state, &n); err != nil {
			return nil, fmt.Errorf("读取反应状态分布失败：%w", err)
		}
		counts[state] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历反应状态分布失败：%w", err)
	}
	return counts, nil
}

// NoteReactionCheck 记一次「查了但没触发」：更新检查时间、下次检查时间与连续探测失败次数。
// 不动 attempts，探测失败次数与触发次数分开记，避免把「查了很多次」误判成用尽。
func (s *Store) NoteReactionCheck(ctx context.Context, issueID, kind string, checkedAt, nextCheckAt time.Time, pollFailures int) error {
	if pollFailures < 0 {
		return fmt.Errorf("反应连续探测失败次数不能为负：%d", pollFailures)
	}
	return s.updateReaction(ctx, issueID, kind,
		"last_checked_at = ?, next_check_at = ?, poll_failures = ?, updated_at = ?",
		checkedAt.UnixNano(), nextCheckAt.UnixNano(), pollFailures,
		time.Now().UTC().Format(time.RFC3339Nano))
}

// MarkReactionFired 记一次真正触发续跑：状态转 fired、触发次数、事实指纹、喂回内容与冷却窗口。
func (s *Store) MarkReactionFired(ctx context.Context, issueID, kind string, f ReactionFire) error {
	if f.Attempts < 0 {
		return fmt.Errorf("反应触发次数不能为负：%d", f.Attempts)
	}
	payload := f.Payload
	if payload == "" {
		payload = "{}"
	}
	return s.updateReaction(ctx, issueID, kind,
		"state = ?, attempts = ?, poll_failures = 0, last_checked_at = ?, next_check_at = ?, cooldown_until = ?, "+
			"fingerprint = ?, fired_fingerprint = ?, payload = ?, updated_at = ?",
		ReactionFired, f.Attempts, f.At.UnixNano(), f.NextCheckAt.UnixNano(), f.CooldownUntil.UnixNano(),
		f.Fingerprint, f.Fingerprint, payload, time.Now().UTC().Format(time.RFC3339Nano))
}

// SetReactionState 改反应状态并留一句原因（用尽 / 升级 / 人工放回待处理都走它）。
func (s *Store) SetReactionState(ctx context.Context, issueID, kind, state, detail string) error {
	if !reactionStates[state] {
		return fmt.Errorf("未知反应状态 %q（可选 pending / fired / exhausted / escalated）", state)
	}
	return s.updateReaction(ctx, issueID, kind, "state = ?, detail = ?, updated_at = ?",
		state, detail, time.Now().UTC().Format(time.RFC3339Nano))
}

// SetReactionEnabled 按票开关某一类反应：关掉后该类不再对这张票探测，其他票与其他类不受影响。
func (s *Store) SetReactionEnabled(ctx context.Context, issueID, kind string, enabled bool) error {
	v := 0
	if enabled {
		v = 1
	}
	return s.updateReaction(ctx, issueID, kind, "enabled = ?, updated_at = ?",
		v, time.Now().UTC().Format(time.RFC3339Nano))
}

// updateReaction 是所有反应写入的共同尾巴：走唯一写入口，行不存在时明确报错。
func (s *Store) updateReaction(ctx context.Context, issueID, kind, set string, args ...any) error {
	query := "UPDATE reactions SET " + set + " WHERE issue_id = ? AND kind = ?"
	args = append(args, issueID, kind)
	return s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("更新反应 %s / %s 失败：%w", issueID, kind, err)
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return fmt.Errorf("反应不存在：%s / %s（先 EnsureReaction 登记再更新）", issueID, kind)
		}
		return nil
	})
}

func (s *Store) queryReactions(ctx context.Context, query string, args ...any) ([]Reaction, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询反应失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询，关闭错误无关紧要
	out := []Reaction{}
	for rows.Next() {
		r, err := scanReaction(rows)
		if err != nil {
			return nil, fmt.Errorf("读取反应失败：%w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历反应失败：%w", err)
	}
	return out, nil
}

// scanReaction 从一行（*sql.Row 或 *sql.Rows）扫描一条反应。
func scanReaction(sc interface{ Scan(...any) error }) (Reaction, error) {
	var r Reaction
	var enabled int
	var lastChecked, nextCheck, cooldown int64
	if err := sc.Scan(&r.ID, &r.IssueID, &r.Kind, &r.State, &r.Attempts, &r.PollFailures, &enabled,
		&lastChecked, &nextCheck, &cooldown, &r.Fingerprint, &r.FiredFingerprint, &r.Payload, &r.Detail,
		&r.CreatedAt, &r.UpdatedAt); err != nil {
		return Reaction{}, err
	}
	r.Enabled = enabled != 0
	r.LastCheckedAt = reactionNanosTime(lastChecked)
	r.NextCheckAt = reactionNanosTime(nextCheck)
	r.CooldownUntil = reactionNanosTime(cooldown)
	return r, nil
}

// reactionNanosTime 把 Unix 纳秒列还原成 UTC 时间；0 还原成零值（表示「从未」）。
func reactionNanosTime(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}
