// Package repo 把票上的仓库地址落到节点已有的 checkout：配置声明 checkout，
// 引擎读每个 checkout 的 git remote，按归一化地址匹配票（ADR 0014）；
// 再按项目绑定反查归属项目，同一 checkout 冲突时按项目注册顺序取第一个并告警（ADR 0019）。
package repo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Spec 是 repos: 配置里的一条：节点已有的 checkout 声明。
type Spec struct {
	Path          string // 节点 checkout 目录（~ 已展开）
	Name          string // 可选，人类可读名；空则用目录名
	DefaultBranch string // 可选，默认分支
}

// Checkout 是一个已加载的节点 checkout。Remotes 原样保留，匹配时才归一化。
type Checkout struct {
	Path          string
	Name          string
	DefaultBranch string
	Remotes       []string
}

// ProjectBinding 声明一个项目绑定的 checkout 路径，切片顺序即项目注册顺序。
// 项目实体（#175）落地前，调用方可传空集，定位照常工作。
type ProjectBinding struct {
	ProjectID string
	Paths     []string
}

// Located 是一次定位结果：命中的 checkout 与其归属项目（未注册则 ProjectID 为空）。
type Located struct {
	Checkout  Checkout
	ProjectID string
}

// NotLocatedError 表示票上的仓库地址在节点上没有对应 checkout，用于把票打回。
type NotLocatedError struct {
	Remote     string // 票上原样的仓库地址
	Normalized string // 归一化后的地址
}

func (e *NotLocatedError) Error() string {
	return fmt.Sprintf("节点上没有仓库 %q 的检出（归一化地址 %s）；请在 repos: 里加一条指向该仓库的 checkout", e.Remote, e.Normalized)
}

// Locator 按配置顺序持有已加载的 checkout，并建好 remote→checkout 与 checkout→项目的反查表。
type Locator struct {
	checkouts []Checkout
	byRemote  map[string]int    // 归一化 remote -> checkouts 下标（配置顺序第一个）
	byPath    map[string]string // 清理后的 checkout 路径 -> projectID（注册顺序第一个）
	warnings  []string
}

// Load 读入配置声明的 checkout、读取每个的 git remote，并按项目绑定建反查表。
// checkout 路径不是节点 git 仓库时报错（配置错误要暴露，不静默）。
func Load(ctx context.Context, specs []Spec, bindings []ProjectBinding) (*Locator, error) {
	l := &Locator{byRemote: map[string]int{}, byPath: map[string]string{}}
	for _, s := range specs {
		if strings.TrimSpace(s.Path) == "" {
			return nil, fmt.Errorf("repos: 里有一条 checkout 没有填 path")
		}
		abs := cleanPath(s.Path)
		remotes, err := readRemotes(ctx, abs)
		if err != nil {
			return nil, fmt.Errorf("读取 checkout %s 的 git remote 失败：%w（确认该路径是节点 git 仓库）", abs, err)
		}
		name := s.Name
		if name == "" {
			name = filepath.Base(abs)
		}
		idx := len(l.checkouts)
		l.checkouts = append(l.checkouts, Checkout{
			Path:          abs,
			Name:          name,
			DefaultBranch: s.DefaultBranch,
			Remotes:       remotes,
		})
		for _, r := range remotes {
			key := NormalizeRemote(r)
			if key == "" {
				continue
			}
			if _, exists := l.byRemote[key]; !exists {
				l.byRemote[key] = idx
			}
		}
	}
	l.buildProjects(bindings)
	return l, nil
}

// buildProjects 按项目注册顺序建立 checkout→项目反查；冲突取第一个并告警。
func (l *Locator) buildProjects(bindings []ProjectBinding) {
	for _, b := range bindings {
		if b.ProjectID == "" {
			continue
		}
		for _, p := range b.Paths {
			key := cleanPath(p)
			if owner, ok := l.byPath[key]; ok {
				if owner != b.ProjectID {
					l.warnings = append(l.warnings, fmt.Sprintf(
						"checkout %s 已归项目 %s，忽略后注册的项目 %s（同一 checkout 只归一个项目，按注册顺序取第一个）",
						key, owner, b.ProjectID))
				}
				continue
			}
			l.byPath[key] = b.ProjectID
		}
	}
}

// Locate 用票上的仓库地址定位节点 checkout；命中返回源仓库与归属项目，未命中返回 *NotLocatedError。
func (l *Locator) Locate(remoteURL string) (Located, error) {
	key := NormalizeRemote(remoteURL)
	if key == "" {
		return Located{}, fmt.Errorf("票上没有可用的仓库地址：%q", remoteURL)
	}
	idx, ok := l.byRemote[key]
	if !ok {
		return Located{}, &NotLocatedError{Remote: remoteURL, Normalized: key}
	}
	co := l.checkouts[idx]
	return Located{Checkout: co, ProjectID: l.byPath[cleanPath(co.Path)]}, nil
}

// ProjectFor 反查 checkout 归属项目；未注册时 ok=false。
func (l *Locator) ProjectFor(path string) (projectID string, ok bool) {
	pid, ok := l.byPath[cleanPath(path)]
	return pid, ok && pid != ""
}

// Checkouts 返回按配置顺序加载的 checkout。
func (l *Locator) Checkouts() []Checkout { return l.checkouts }

// Warnings 返回项目归属冲突等告警。
func (l *Locator) Warnings() []string { return l.warnings }

// NormalizeRemote 把仓库地址归一化成可比较的键：去掉协议头、user、端口、末尾 /、.git，
// 把 scp 形式 host:path 变 host/path，统一小写；绝对路径只做 Clean。
// 这样 https / ssh / scp / .git 等写法都能互相比对（ADR 0014）。
func NormalizeRemote(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if filepath.IsAbs(s) {
		return filepath.Clean(s)
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			p := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
			return strings.ToLower(u.Hostname() + p)
		}
	}
	// scp 形式：[user@]host:path
	if at := strings.Index(s, "@"); at >= 0 {
		s = s[at+1:]
	}
	if colon := strings.Index(s, ":"); colon >= 0 {
		s = s[:colon] + "/" + s[colon+1:]
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	return strings.ToLower(strings.TrimRight(s, "/"))
}

// NormalizeRemoteKeepPort 与 NormalizeRemote 同口径，但保留 URL 形式里的 host:port（不丢端口）。
// 仅供 GitLab 源自去重与 RepoWriters 键使用：同 host 不同端口的两个自建实例必须归一到不同键，
// 否则多实例会撞键——少同步一个项目、或把写回发到错实例。GitHub 等仍用 NormalizeRemote（ADR 0014）。
func NormalizeRemoteKeepPort(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if filepath.IsAbs(s) {
		return filepath.Clean(s)
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil && u.Host != "" {
			p := strings.TrimSuffix(strings.TrimRight(u.Path, "/"), ".git")
			return strings.ToLower(u.Host + p) // u.Host 含端口，与 NormalizeRemote 的 u.Hostname() 不同
		}
	}
	// scp 形式：[user@]host:path —— 这里的冒号是路径分隔符，不是端口，按 host/path 归一。
	if at := strings.Index(s, "@"); at >= 0 {
		s = s[at+1:]
	}
	if colon := strings.Index(s, ":"); colon >= 0 {
		s = s[:colon] + "/" + s[colon+1:]
	}
	s = strings.TrimRight(s, "/")
	s = strings.TrimSuffix(s, ".git")
	return strings.ToLower(strings.TrimRight(s, "/"))
}

// cleanPath 把 checkout 路径归一化为绝对路径，供反查表做键。
func cleanPath(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return filepath.Clean(p)
}

// readRemotes 读一个 checkout 本地配置里的全部 remote URL。
// --local 强制必须处在 git 仓库内；无 remote 时 git 退出码 1、无输出，视为空。
func readRemotes(ctx context.Context, dir string) ([]string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "config", "--local", "--no-includes", "--get-regexp", `^remote\..*\.url$`)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
	)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0 {
			return nil, nil
		}
		return nil, err
	}
	var remotes []string
	for _, line := range strings.Split(string(out), "\n") {
		if _, u, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			if u = strings.TrimSpace(u); u != "" {
				remotes = append(remotes, u)
			}
		}
	}
	return remotes, nil
}
