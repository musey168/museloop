package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrRunNotFound 表示按运行 ID 查不到运行记录。
var ErrRunNotFound = errors.New("运行不存在")

// 运行状态（docs/规格-数据表.md · runs.status）。
const (
	RunRunning  = "running"
	RunOK       = "ok"
	RunFailed   = "failed"
	RunCanceled = "canceled"
	RunStalled  = "stalled"
)

// 运行中断事件类型与原因：优雅停机收尾、启动对账把上次进程遗留的 running 收敛时共用。
const (
	RunEventStalled = "stalled"
	// RunInterruptEngineShutdown 是优雅停机收尾时写入的中断原因。
	RunInterruptEngineShutdown = "引擎停机"
	// RunInterruptEngineRestart 是启动对账收敛上次进程遗留 running 时写入的中断原因。
	RunInterruptEngineRestart = "引擎重启，未完成的运行已中断"
)

// runColumns 是 runs 表的列清单，查询与扫描共用，避免两处漂移。
const runColumns = "id, issue_id, project_id, attempt, role, thread_id, status, started_at, " +
	"finished_at, model, workspace, exit_reason, cost_usd, cost_cny, turn_seq"

// Run 是 runs 表的一行：一次 agent 回合的完整记录，用于运行历史回看。
type Run struct {
	ID         string  `json:"id"`
	IssueID    string  `json:"issue_id"`
	ProjectID  string  `json:"project_id"`
	Attempt    int     `json:"attempt"`
	TurnSeq    int     `json:"turn_seq"`
	Role       string  `json:"role"`
	ThreadID   string  `json:"thread_id"`
	Status     string  `json:"status"`
	StartedAt  string  `json:"started_at"`
	FinishedAt string  `json:"finished_at"`
	Model      string  `json:"model"`
	Workspace  string  `json:"workspace"`
	ExitReason string  `json:"exit_reason"`
	CostUSD    float64 `json:"cost_usd"`
	CostCNY    float64 `json:"cost_cny"`
}

// RunFinish 是一次运行收敛到终态时要写入的字段。
type RunFinish struct {
	Status     string
	ExitReason string
	Model      string
	Workspace  string
	CostUSD    float64
	CostCNY    float64
}

// RunFilter 是运行列表的过滤条件，空字段表示不过滤。
type RunFilter struct {
	IssueID   string
	ProjectID string
	Status    string
	Limit     int
}

// StartRun 建一条运行记录（默认状态 running），返回生成的运行 ID。运行历史永久保留，不清理。
// turn_seq 在写事务里按工单自增（SELECT COALESCE(MAX(turn_seq),0)+1），每个回合一行、逐次递增；
// attempt 仍表示认领次数，与本列相互独立（#110）。
func (s *Store) StartRun(ctx context.Context, r Run) (string, error) {
	id := strings.TrimSpace(r.ID)
	if id == "" {
		id = newRunID()
	}
	if strings.TrimSpace(r.IssueID) == "" {
		return "", fmt.Errorf("运行必须关联工单")
	}
	status := strings.TrimSpace(r.Status)
	if status == "" {
		status = RunRunning
	}
	attempt := r.Attempt
	if attempt <= 0 {
		attempt = 1
	}
	started := strings.TrimSpace(r.StartedAt)
	if started == "" {
		started = time.Now().UTC().Format(time.RFC3339Nano)
	}
	err := s.Write(ctx, func(tx *sql.Tx) error {
		var turnSeq int
		if err := tx.QueryRowContext(ctx,
			"SELECT COALESCE(MAX(turn_seq), 0) + 1 FROM runs WHERE issue_id = ?", r.IssueID,
		).Scan(&turnSeq); err != nil {
			return fmt.Errorf("取回合序号失败：%w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO runs
			(id, issue_id, project_id, attempt, role, thread_id, status, started_at, finished_at,
			 model, workspace, exit_reason, cost_usd, cost_cny, turn_seq)
			VALUES (?,?,?,?,?,?,?,?,'',?,?,?,?,?,?)`,
			id, r.IssueID, r.ProjectID, attempt, r.Role, r.ThreadID, status, started,
			r.Model, r.Workspace, r.ExitReason, r.CostUSD, r.CostCNY, turnSeq,
		); err != nil {
			return fmt.Errorf("写入运行记录失败：%w", err)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// SetRunThread 记录回合开线程后拿到的线程 ID 与模型，让 runs.thread_id 与 sessions.thread_id 对得上。
func (s *Store) SetRunThread(ctx context.Context, id, threadID, model string) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE runs SET thread_id = ?, model = ? WHERE id = ?`,
			threadID, model, id)
		if err != nil {
			return fmt.Errorf("更新运行线程失败：%w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrRunNotFound
		}
		return nil
	})
}

// FinishRun 把运行收敛到终态：状态、结束时间、失败原因、工作区与成本一次写清，绝不留 running 悬挂。
func (s *Store) FinishRun(ctx context.Context, id string, f RunFinish) error {
	status := strings.TrimSpace(f.Status)
	if status == "" {
		status = RunFailed
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE runs SET
			status = ?, finished_at = ?, exit_reason = ?, model = ?, workspace = ?, cost_usd = ?, cost_cny = ?
			WHERE id = ?`,
			status, now, f.ExitReason, f.Model, f.Workspace, f.CostUSD, f.CostCNY, id,
		)
		if err != nil {
			return fmt.Errorf("收敛运行状态失败：%w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrRunNotFound
		}
		return nil
	})
}

// OrphanRunOptions 是启动对账的判定参数。
type OrphanRunOptions struct {
	// Now 是判定租约是否过期用的当前时间；零值取真实时间。
	Now time.Time
	// LiveLease 判断一张工单的租约是否仍由活着的进程持有；返回 true 表示运行仍在进行、保留不动。
	// 为 nil 时退化为「持有人非空且租约未过期」。判断「是否还有活进程」需要进程探活，
	// store 不掺平台细节，由调用方（serve 组合根）注入。
	LiveLease func(holder string, expiresAt time.Time) bool
}

// ReconcileInterruptedRuns 处理引擎重启后遗留的 running 运行：把不再有活进程/活租约的遗留运行
// 标记为 stalled，写明「引擎重启，未完成的运行已中断」并写一条可见事件。返回被收敛的运行 ID。
// 仍处于有效活租约下的运行（例如当前进程刚建的新运行）保持不动，绝不误杀。
func (s *Store) ReconcileInterruptedRuns(ctx context.Context, opts OrphanRunOptions) ([]string, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	live := opts.LiveLease
	if live == nil {
		live = func(holder string, expiresAt time.Time) bool {
			return strings.TrimSpace(holder) != "" && expiresAt.After(now)
		}
	}
	keep := func(tx *sql.Tx, issueID string) (bool, error) {
		var holder, expires string
		err := tx.QueryRowContext(ctx,
			"SELECT holder, expires_at FROM leases WHERE issue_id = ?", issueID).Scan(&holder, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil // 无租约：无人持有，按遗留处理
		}
		if err != nil {
			return false, fmt.Errorf("查询工单 %s 的租约失败：%w", issueID, err)
		}
		exp, perr := time.Parse(time.RFC3339Nano, expires)
		if perr != nil {
			return false, fmt.Errorf("解析工单 %s 的租约到期时间失败：%w", issueID, perr)
		}
		return live(holder, exp), nil
	}
	return s.stallRunningRuns(ctx, now, RunInterruptEngineRestart, keep)
}

// StallRunningRuns 把所有仍为 running 的运行标记为 stalled 并留可见事件（优雅停机收尾兜底）。
// 不管租约状态一律收敛：停机时本进程即将退出，仍挂着的 running 已不可能再收尾。返回被收敛的运行 ID。
func (s *Store) StallRunningRuns(ctx context.Context, reason string) ([]string, error) {
	if strings.TrimSpace(reason) == "" {
		reason = RunInterruptEngineShutdown
	}
	return s.stallRunningRuns(ctx, time.Now().UTC(), reason, nil)
}

// stallRunningRuns 是两条收敛入口的共用实现：遍历 running 运行，按 keep 决定是否跳过
// （keep 为 nil 表示全收敛），把其余标 stalled 并补一条 run_events。整段在一个写事务内完成。
func (s *Store) stallRunningRuns(ctx context.Context, now time.Time, reason string, keep func(*sql.Tx, string) (bool, error)) ([]string, error) {
	nowStr := now.UTC().Format(time.RFC3339Nano)
	var stalled []string
	err := s.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT id, issue_id FROM runs WHERE status = ?", RunRunning)
		if err != nil {
			return fmt.Errorf("查询在跑运行失败：%w", err)
		}
		type runRow struct{ id, issueID string }
		var list []runRow
		for rows.Next() {
			var r runRow
			if err := rows.Scan(&r.id, &r.issueID); err != nil {
				rows.Close() //nolint:errcheck // 扫描出错优先返回该错
				return fmt.Errorf("读取在跑运行失败：%w", err)
			}
			list = append(list, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close() //nolint:errcheck // 遍历出错优先返回该错
			return fmt.Errorf("遍历在跑运行失败：%w", err)
		}
		rows.Close() //nolint:errcheck // 关闭后再在同一事务上执行更新

		for _, r := range list {
			if keep != nil {
				skip, kerr := keep(tx, r.issueID)
				if kerr != nil {
					return kerr
				}
				if skip {
					continue
				}
			}
			res, err := tx.ExecContext(ctx,
				"UPDATE runs SET status = ?, finished_at = ?, exit_reason = ? WHERE id = ? AND status = ?",
				RunStalled, nowStr, reason, r.id, RunRunning,
			)
			if err != nil {
				return fmt.Errorf("标记运行 %s 为 stalled 失败：%w", r.id, err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue // 已被其它路径收尾，跳过，避免重复写事件
			}
			data, _ := json.Marshal(map[string]any{"reason": reason})
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO run_events (issue_id, run_id, kind, message, data, created_at) VALUES (?, ?, ?, ?, ?, ?)",
				r.issueID, r.id, RunEventStalled, reason, string(data), nowStr,
			); err != nil {
				return fmt.Errorf("写入运行 %s 的中断事件失败：%w", r.id, err)
			}
			stalled = append(stalled, r.id)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return stalled, nil
}

// ListRuns 按过滤条件列出运行，最近开始的在前；Limit>0 时截断。
func (s *Store) ListRuns(ctx context.Context, f RunFilter) ([]Run, error) {
	var where []string
	var args []any
	if f.IssueID != "" {
		where = append(where, "issue_id = ?")
		args = append(args, f.IssueID)
	}
	if f.ProjectID != "" {
		where = append(where, "project_id = ?")
		args = append(args, f.ProjectID)
	}
	if f.Status != "" {
		where = append(where, "status = ?")
		args = append(args, f.Status)
	}
	query := "SELECT " + runColumns + " FROM runs"
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY started_at DESC, id DESC"
	if f.Limit > 0 {
		query += " LIMIT ?"
		args = append(args, f.Limit)
	}

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询运行列表失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询，关闭错误无关紧要

	runs := []Run{}
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历运行列表失败：%w", err)
	}
	return runs, nil
}

// GetRun 按运行 ID 取一行；不存在返回 ErrRunNotFound。
func (s *Store) GetRun(ctx context.Context, id string) (Run, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+runColumns+" FROM runs WHERE id = ?", id)
	r, err := scanRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, ErrRunNotFound
	}
	if err != nil {
		return Run{}, err
	}
	return r, nil
}

// rowScanner 抽象 *sql.Row 与 *sql.Rows 的共同 Scan，让 scanRun 两处复用。
type rowScanner interface {
	Scan(dest ...any) error
}

func scanRun(row rowScanner) (Run, error) {
	var r Run
	if err := row.Scan(&r.ID, &r.IssueID, &r.ProjectID, &r.Attempt, &r.Role, &r.ThreadID,
		&r.Status, &r.StartedAt, &r.FinishedAt, &r.Model, &r.Workspace, &r.ExitReason,
		&r.CostUSD, &r.CostCNY, &r.TurnSeq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Run{}, err
		}
		return Run{}, fmt.Errorf("读取运行记录失败：%w", err)
	}
	return r, nil
}

// newRunID 生成运行 ID：可读时间前缀 + 随机后缀，唯一且能一眼看出大概时间。
func newRunID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "run-" + time.Now().UTC().Format("20060102T150405") + "-" + hex.EncodeToString(b[:])
}
