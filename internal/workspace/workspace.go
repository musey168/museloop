// Package workspace 给每张票一个独立目录与分支：workspace.root/<工单号> 是一个
// git worktree，分支形如 feat-<工单号>-<slug>。引擎只借用节点已有的 checkout 建 worktree，
// 不 clone、不装依赖、不切用户已有分支（ADR 0003 / ADR 0014；
// 目录生命周期参考 Sortie internal/workspace/lifecycle.go，Apache-2.0）。
package workspace

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
	"unicode"

	"github.com/musey168/museloop/internal/store"
)

// Params 是建一个工作区所需的全部输入。
type Params struct {
	// Root 是工作区根目录（来自 config.Workspace.Root），每张票在其下建 <工单号> 子目录。
	Root string
	// IssueID 是工单号，用作目录名。
	IssueID string
	// Identifier 是平台上的编号（如 #72），仅供钩子环境变量使用。
	Identifier string
	// Title 是工单标题，用来生成分支名的 slug。
	Title string
	// RepoPath 是节点已有的 git checkout 路径；只从这里建 worktree，不 clone。
	RepoPath string
	// RepoURL 是票上的仓库地址，仅供钩子环境变量使用。
	RepoURL string
	// BaseRef 是 worktree 的基点，空则用源 checkout 当前的 HEAD。
	BaseRef string
	// Attempt 是本次是第几次尝试（0 表示首次），传给钩子。
	Attempt int
	// Hooks 是四个生命周期钩子脚本与时序配置。
	Hooks Hooks
}

// Create 在 Root 下为 IssueID 建一个 git worktree（分支 feat-<工单号>-<slug>），
// 并把工作区状态/路径/源仓库/分支登记进库，返回登记行。
// 目录首次新建时跑 after_create 钩子；钩子失败则回滚并中止。已存在则复用、不跑 after_create。
func Create(ctx context.Context, st *store.Store, p Params) (store.Workspace, error) {
	if err := validate(p); err != nil {
		return store.Workspace{}, err
	}
	branch := BranchName(p.IssueID, p.Title)
	wsPath := workspacePath(p)

	if err := os.MkdirAll(p.Root, 0o755); err != nil {
		return store.Workspace{}, fmt.Errorf("创建工作区根目录 %q 失败：%w", p.Root, err)
	}

	createdNow, err := createWorktree(ctx, p, wsPath, branch)
	if err != nil {
		return store.Workspace{}, err
	}
	if createdNow && strings.TrimSpace(p.Hooks.AfterCreate) != "" {
		if err := runHook(ctx, "after_create", p.Hooks.AfterCreate, wsPath, hookEnv(p, wsPath), p.Hooks.Timeout); err != nil {
			// 新建失败即回滚，保证下次重试从干净状态开始，不跳过 after_create。
			_ = removeWorktree(ctx, p.RepoPath, wsPath)
			_ = deleteBranch(ctx, p.RepoPath, branch)
			return store.Workspace{}, fmt.Errorf("工单 %s：%w", p.IssueID, err)
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	w := store.Workspace{
		IssueID:    p.IssueID,
		Path:       wsPath,
		RepoPath:   p.RepoPath,
		Branch:     branch,
		State:      "active",
		CreatedAt:  now,
		LastUsedAt: now,
	}
	if err := st.SaveWorkspace(ctx, w); err != nil {
		return store.Workspace{}, fmt.Errorf("登记工单 %s 的工作区失败：%w", p.IssueID, err)
	}
	// 记住用过的 root（历史），供改过 workspace.root 后跨根清理旧目录（#92 / ADR 0004 缺点 3）。
	rememberWorkspaceRoot(ctx, st, p.Root)
	return w, nil
}

// createWorktree 在目录不存在时新建 git worktree 并返回 true；目录已存在则复用并返回 false。
func createWorktree(ctx context.Context, p Params, wsPath, branch string) (bool, error) {
	fi, err := os.Stat(wsPath)
	switch {
	case os.IsNotExist(err):
		base := p.BaseRef
		if base == "" {
			base = "HEAD"
		}
		if err := addWorktree(ctx, p.RepoPath, wsPath, branch, base); err != nil {
			return false, fmt.Errorf("为工单 %s 建 git worktree 失败（源仓库 %s）：%w", p.IssueID, p.RepoPath, err)
		}
		return true, nil
	case err != nil:
		return false, fmt.Errorf("检查工作区目录 %q 失败：%w", wsPath, err)
	case !fi.IsDir():
		return false, fmt.Errorf("工作区路径 %q 已存在但不是目录", wsPath)
	default:
		return false, nil
	}
}

// BranchName 生成隔离分支名：feat-<工单号>-<slug>；标题没有可用 ASCII 时退化为 feat-<工单号>。
func BranchName(issueID, title string) string {
	if s := Slug(title); s != "" {
		return "feat-" + issueID + "-" + s
	}
	return "feat-" + issueID
}

// WorkspaceKey 把工单号清洗成可用作目录名与 git 分支名的一段：只留字母数字与 ._-，
// 其余折成单个 '-'，并去掉首尾的 . 与 -；清洗后为空时退回 task。
// 因为 issue 主键形如 file:76 / github:o/r#3，含 ':' '/' 直接拿来做目录名与分支名会被文件系统与 git 拒绝。
func WorkspaceKey(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), ".-")
	if out == "" || strings.Trim(out, ".") == "" {
		return "task"
	}
	for _, r := range out {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '.' && r != '-' {
			return "task"
		}
	}
	return out
}

// Slug 把标题压成小写连字符 slug：只留 a-z0-9，其余折成单个 '-'，最长 40。
func Slug(title string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(title) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 40 {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

func validate(p Params) error {
	if strings.TrimSpace(p.Root) == "" {
		return fmt.Errorf("工作区根目录不能为空；请配置 workspace.root 或传 Params.Root")
	}
	if strings.TrimSpace(p.RepoPath) == "" {
		return fmt.Errorf("源仓库路径不能为空；请先把票的仓库地址定位到节点 checkout")
	}
	if p.IssueID == "" || p.IssueID == "." || p.IssueID == ".." {
		return fmt.Errorf("工单号 %q 不能用作目录名；工单号不能为空、不能是 . 或 ..", p.IssueID)
	}
	if strings.ContainsAny(p.IssueID, `/\`) {
		return fmt.Errorf("工单号 %q 不能包含路径分隔符，否则会跳出工作区根目录", p.IssueID)
	}
	return nil
}

func addWorktree(ctx context.Context, repoPath, wsPath, branch, base string) error {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "worktree", "add", "-b", branch, wsPath, base)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w：%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// removeWorktree 删掉一个 worktree 目录并清理其元数据；若不是 worktree 则退回直接删目录。
func removeWorktree(ctx context.Context, repoPath, wsPath string) error {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "worktree", "remove", "--force", wsPath)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		if rmErr := os.RemoveAll(wsPath); rmErr != nil {
			return fmt.Errorf("删除工作区 %q 失败：%w（git：%s）", wsPath, rmErr, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// deleteBranch 删掉一个本地分支（仅用于回滚刚建、尚无提交的 worktree 分支）。
func deleteBranch(ctx context.Context, repoPath, branch string) error {
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "branch", "-D", branch)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("删除分支 %q 失败：%w（%s）", branch, err, strings.TrimSpace(string(out)))
	}
	return nil
}
