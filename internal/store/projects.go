package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/musey168/museloop/internal/repo"
)

// 项目只归档不删除；标识创建后不可改、不可复用（ADR 0019）。
var (
	ErrProjectNotFound = errors.New("项目不存在")
	ErrProjectExists   = errors.New("项目标识已存在（标识创建后不可复用）")
)

// 项目状态。
const (
	ProjectActive   = "active"
	ProjectArchived = "archived"
)

// ProjectBudget 是项目级预算（docs/规格-数据表.md · projects.budget）。
// 成本/运行表（#89/#91）尚未落地，这里只存配置，聚合侧防御式读取。
type ProjectBudget struct {
	DailyUSD      float64 `json:"daily_usd"`
	WeeklyUSD     float64 `json:"weekly_usd"`
	MonthlyUSD    float64 `json:"monthly_usd"`
	DailyTokens   int     `json:"daily_tokens"`
	WeeklyTokens  int     `json:"weekly_tokens"`
	MonthlyTokens int     `json:"monthly_tokens"`
	WarnPercent   int     `json:"warn_percent"`
}

// Project 是 projects 表的一行。
type Project struct {
	ID             string        `json:"id"`
	Name           string        `json:"name"`
	Description    string        `json:"description"`
	DefaultRepoURL string        `json:"default_repo_url"`
	Workflow       string        `json:"workflow"`
	Budget         ProjectBudget `json:"budget"`
	MaxConcurrent  int           `json:"max_concurrent"`
	WorkspaceRoot  string        `json:"workspace_root"`
	State          string        `json:"state"`
	ArchivedAt     string        `json:"archived_at,omitempty"`
	CreatedAt      string        `json:"created_at"`
	UpdatedAt      string        `json:"updated_at"`
}

// ProjectRepo 是项目绑定的一条节点 checkout（project_repos 表一行）。
type ProjectRepo struct {
	ProjectID string `json:"project_id"`
	RepoURL   string `json:"repo_url"`
	Path      string `json:"path"`
	Role      string `json:"role"`
	CreatedAt string `json:"created_at"`
}

// ProjectSummary 是项目列表项：项目本身 + 绑定仓库 + 防御式聚合。
// 成本/运行数在 costs/runs 表不存在时按现有数据计 0，不留空指针。
type ProjectSummary struct {
	Project
	Repos              []ProjectRepo `json:"repos"`
	IssueCount         int           `json:"issue_count"`
	RunningCount       int           `json:"running_count"`
	CostTodayUSD       float64       `json:"cost_today_usd"`
	CostTodayCNY       float64       `json:"cost_today_cny"`
	CostTodayTokens    int           `json:"cost_today_tokens"`
	BudgetRemainingUSD float64       `json:"budget_remaining_usd"`
	// 成本刹车状态：由接口层用真实账本算出后回填（store 只存原始聚合，不判定刹车策略）。
	Braked      bool   `json:"braked"`
	BrakeReason string `json:"brake_reason,omitempty"`
}

// CreateProject 新建一个项目。id 必填且唯一；重复创建返回 ErrProjectExists，
// 保证标识创建后不可复用（归档也不释放标识）。
func (s *Store) CreateProject(ctx context.Context, p Project) error {
	id := strings.TrimSpace(p.ID)
	if id == "" {
		return fmt.Errorf("项目标识（id）不能为空")
	}
	name := strings.TrimSpace(p.Name)
	if name == "" {
		name = id
	}
	state := strings.TrimSpace(p.State)
	if state == "" {
		state = ProjectActive
	}
	if state != ProjectActive && state != ProjectArchived {
		return fmt.Errorf("项目状态只能是 active 或 archived，得到 %q", state)
	}
	budgetJSON, err := json.Marshal(p.Budget)
	if err != nil {
		return fmt.Errorf("编码项目预算失败：%w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	return s.Write(ctx, func(tx *sql.Tx) error {
		var exists int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM projects WHERE id = ?", id).Scan(&exists); err != nil {
			return fmt.Errorf("查询项目是否已存在失败：%w", err)
		}
		if exists > 0 {
			return ErrProjectExists
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO projects
			(id, name, description, default_repo_url, workflow, budget, max_concurrent, workspace_root, state, archived_at, created_at, updated_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			id, name, p.Description, p.DefaultRepoURL, p.Workflow, string(budgetJSON),
			p.MaxConcurrent, p.WorkspaceRoot, state, nullableString(p.ArchivedAt), now, now,
		); err != nil {
			return fmt.Errorf("写入项目失败：%w", err)
		}
		return nil
	})
}

// BindRepo 把一个节点 checkout 绑到项目。repoURL 会归一化；同一 (项目, 仓库) 重复绑定即更新路径。
// 归档项目拒绝再绑定新仓库（归档后不再同步/派工）。
func (s *Store) BindRepo(ctx context.Context, projectID, repoURL, path, role string) error {
	projectID = strings.TrimSpace(projectID)
	key := repo.NormalizeRemote(repoURL)
	if projectID == "" || key == "" || strings.TrimSpace(path) == "" {
		return fmt.Errorf("绑定仓库需要 project_id、repo_url、path 三项")
	}
	if strings.TrimSpace(role) == "" {
		role = "default"
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	return s.Write(ctx, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, "SELECT state FROM projects WHERE id = ?", projectID).Scan(&state); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrProjectNotFound
			}
			return fmt.Errorf("查询项目失败：%w", err)
		}
		if state == ProjectArchived {
			return fmt.Errorf("项目 %s 已归档，不能再绑定仓库", projectID)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO project_repos (project_id, repo_url, path, role, created_at)
			VALUES (?,?,?,?,?)
			ON CONFLICT(project_id, repo_url) DO UPDATE SET path = excluded.path, role = excluded.role`,
			projectID, key, path, role, now,
		); err != nil {
			return fmt.Errorf("绑定仓库失败：%w", err)
		}
		return nil
	})
}

// listRepos 列出一个项目绑定的所有仓库。
func (s *Store) listRepos(ctx context.Context, projectID string) ([]ProjectRepo, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT project_id, repo_url, path, role, created_at FROM project_repos WHERE project_id = ? ORDER BY created_at, repo_url",
		projectID)
	if err != nil {
		return nil, fmt.Errorf("查询项目仓库失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询
	out := []ProjectRepo{}
	for rows.Next() {
		var pr ProjectRepo
		if err := rows.Scan(&pr.ProjectID, &pr.RepoURL, &pr.Path, &pr.Role, &pr.CreatedAt); err != nil {
			return nil, fmt.Errorf("读取项目仓库失败：%w", err)
		}
		out = append(out, pr)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历项目仓库失败：%w", err)
	}
	return out, nil
}

// scanProject 把一行扫描成 Project。
func scanProject(sc interface{ Scan(dest ...any) error }) (Project, error) {
	var (
		p          Project
		budgetJSON string
		archived   sql.NullString
	)
	if err := sc.Scan(&p.ID, &p.Name, &p.Description, &p.DefaultRepoURL, &p.Workflow, &budgetJSON,
		&p.MaxConcurrent, &p.WorkspaceRoot, &p.State, &archived, &p.CreatedAt, &p.UpdatedAt); err != nil {
		return Project{}, err
	}
	if archived.Valid {
		p.ArchivedAt = archived.String
	}
	if strings.TrimSpace(budgetJSON) != "" {
		if err := json.Unmarshal([]byte(budgetJSON), &p.Budget); err != nil {
			return Project{}, fmt.Errorf("解析项目预算失败：%w", err)
		}
	}
	return p, nil
}

const projectColumns = "id, name, description, default_repo_url, workflow, budget, max_concurrent, workspace_root, state, archived_at, created_at, updated_at"

// GetProject 取项目详情；项目不存在返回 ErrProjectNotFound。
func (s *Store) GetProject(ctx context.Context, id string) (Project, []ProjectRepo, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+projectColumns+" FROM projects WHERE id = ?", id)
	p, err := scanProject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Project{}, nil, ErrProjectNotFound
	}
	if err != nil {
		return Project{}, nil, fmt.Errorf("查询项目失败：%w", err)
	}
	repos, err := s.listRepos(ctx, id)
	if err != nil {
		return Project{}, nil, err
	}
	return p, repos, nil
}

// ListProjects 列出项目及聚合。默认只列 active；includeArchived=true 时连归档一起列。
func (s *Store) ListProjects(ctx context.Context, includeArchived bool) ([]ProjectSummary, error) {
	query := "SELECT " + projectColumns + " FROM projects"
	if !includeArchived {
		query += " WHERE state = 'active'"
	}
	query += " ORDER BY id"
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("查询项目列表失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询

	projects := []Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, fmt.Errorf("读取项目失败：%w", err)
		}
		projects = append(projects, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历项目失败：%w", err)
	}

	summaries := make([]ProjectSummary, 0, len(projects))
	for _, p := range projects {
		summary, err := s.summarize(ctx, p)
		if err != nil {
			return nil, err
		}
		summaries = append(summaries, summary)
	}
	return summaries, nil
}

// ListActiveProjects 只列 active 项目：同步与派工的门禁点（归档项目不在此列）。
func (s *Store) ListActiveProjects(ctx context.Context) ([]Project, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+projectColumns+" FROM projects WHERE state = 'active' ORDER BY id")
	if err != nil {
		return nil, fmt.Errorf("查询在册项目失败：%w", err)
	}
	defer rows.Close() //nolint:errcheck // 只读查询
	out := []Project{}
	for rows.Next() {
		p, err := scanProject(rows)
		if err != nil {
			return nil, fmt.Errorf("读取项目失败：%w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历项目失败：%w", err)
	}
	return out, nil
}

// summarize 汇总单个项目的仓库与防御式聚合。
func (s *Store) summarize(ctx context.Context, p Project) (ProjectSummary, error) {
	sum := ProjectSummary{Project: p, Repos: []ProjectRepo{}}
	repos, err := s.listRepos(ctx, p.ID)
	if err != nil {
		return ProjectSummary{}, err
	}
	sum.Repos = repos

	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM issues WHERE project_id = ?", p.ID).Scan(&sum.IssueCount); err != nil {
		return ProjectSummary{}, fmt.Errorf("统计项目工单数失败：%w", err)
	}

	sum.RunningCount, err = s.countRunning(ctx, p.ID)
	if err != nil {
		return ProjectSummary{}, err
	}

	sum.CostTodayUSD, sum.CostTodayCNY, sum.CostTodayTokens, err = s.costToday(ctx, p.ID)
	if err != nil {
		return ProjectSummary{}, err
	}
	sum.BudgetRemainingUSD = budgetRemaining(p.Budget.DailyUSD, sum.CostTodayUSD)
	return sum, nil
}

// countRunning 统计在跑数：runs 表存在时数在跑运行，否则用 issues.status='running' 兜底。
func (s *Store) countRunning(ctx context.Context, projectID string) (int, error) {
	var n int
	var err error
	if s.tableExists(ctx, "runs") {
		err = s.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM runs WHERE project_id = ? AND status = 'running'", projectID).Scan(&n)
	} else {
		err = s.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM issues WHERE project_id = ? AND status = 'running'", projectID).Scan(&n)
	}
	if err != nil {
		return 0, fmt.Errorf("统计项目在跑数失败：%w", err)
	}
	return n, nil
}

// costToday 统计今日（UTC 窗口）成本与 token：costs 表不存在时返回 0，建表后自动生效。
// 复用 AggregateCost，保证日窗口口径与成本账本一致。
func (s *Store) costToday(ctx context.Context, projectID string) (usd, cny float64, tokens int, err error) {
	if !s.tableExists(ctx, "costs") {
		return 0, 0, 0, nil
	}
	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	u, err := s.AggregateCost(ctx, projectID, start, start.AddDate(0, 0, 1))
	if err != nil {
		return 0, 0, 0, err
	}
	return u.USD, u.CNY, u.Tokens, nil
}

// budgetRemaining 算日预算余量：未设日预算（<=0）返回 0。
func budgetRemaining(dailyUSD, spentUSD float64) float64 {
	if dailyUSD <= 0 {
		return 0
	}
	return dailyUSD - spentUSD
}

// ArchiveProject 归档项目：置 state=archived + archived_at，历史工单与成本保留（只归档不删）。
// 已归档重复归档幂等；不存在返回 ErrProjectNotFound。
func (s *Store) ArchiveProject(ctx context.Context, id string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Write(ctx, func(tx *sql.Tx) error {
		var state string
		if err := tx.QueryRowContext(ctx, "SELECT state FROM projects WHERE id = ?", id).Scan(&state); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrProjectNotFound
			}
			return fmt.Errorf("查询项目失败：%w", err)
		}
		if state == ProjectArchived {
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"UPDATE projects SET state = 'archived', archived_at = ?, updated_at = ? WHERE id = ?",
			now, now, id); err != nil {
			return fmt.Errorf("归档项目失败：%w", err)
		}
		return nil
	})
}

// RenameProject 只改显示名；标识（id）与已引用关系（工单/成本里的 project_id）不受影响。
func (s *Store) RenameProject(ctx context.Context, id, name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return fmt.Errorf("显示名不能为空")
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return s.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			"UPDATE projects SET name = ?, updated_at = ? WHERE id = ?", name, now, id)
		if err != nil {
			return fmt.Errorf("改名失败：%w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrProjectNotFound
		}
		return nil
	})
}

// rowQueryer 抽象 *sql.DB 与 *sql.Tx 的 QueryRowContext，供归项目复用。
type rowQueryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// projectByRepoQuery 按归一化仓库地址反查归属项目，只认 active 项目，按注册顺序取第一个。
func projectByRepoQuery(ctx context.Context, q rowQueryer, repoURL string) (string, error) {
	key := repo.NormalizeRemote(repoURL)
	if key == "" {
		return "", nil
	}
	var pid string
	err := q.QueryRowContext(ctx, `SELECT pr.project_id FROM project_repos pr
		JOIN projects p ON p.id = pr.project_id
		WHERE pr.repo_url = ? AND p.state = 'active'
		ORDER BY p.created_at, pr.created_at LIMIT 1`, key).Scan(&pid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("按仓库地址归项目失败：%w", err)
	}
	return pid, nil
}

// ProjectByRepo 按仓库地址反查归属项目；归不上返回 ok=false（该工单进待分配）。
func (s *Store) ProjectByRepo(ctx context.Context, repoURL string) (projectID string, ok bool, err error) {
	pid, err := projectByRepoQuery(ctx, s.db, repoURL)
	if err != nil {
		return "", false, err
	}
	return pid, pid != "", nil
}

// resolveIncomingProject 决定一张同步工单的归属项目：显式给的就用显式的，
// 否则按仓库地址自动归项目；都归不上返回空串（保持待分配）。
func resolveIncomingProject(ctx context.Context, tx *sql.Tx, explicit, repoURL string) (string, error) {
	if p := strings.TrimSpace(explicit); p != "" {
		return p, nil
	}
	return projectByRepoQuery(ctx, tx, repoURL)
}
