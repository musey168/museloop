package workspace

// 私有 CODEX_HOME：每个工作区一份独立的 Codex 配置目录，建在工作区内部的
// .museloop 控制目录下，删工作区即随之删除（.museloop 已在 .gitignore 兜底）。
// 目的是让 codex app-server 不碰用户级 ~/.codex，也不往里面写「可信项目」记录；
// 同时预置 trust_level=untrusted，挡住工作区内项目级 .codex 的 MCP 被拉起（ADR 0004）。
// 密钥只写 env_key 名，值由进程环境注入，不落盘（ADR 0012）。

import (
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// CodexHomeRel 是私有 CODEX_HOME 相对工作区的固定子路径。
const CodexHomeRel = ".museloop/codex-home"

// CodexProvider 是写进私有 config.toml 的模型提供方设置。
type CodexProvider struct {
	Name    string // 提供方名，如 "minimax"（写进 model_provider 与 [model_providers.<Name>]）
	BaseURL string // 网关地址，如 "https://api.minimaxi.com/v1"
	Model   string // 模型名，如 "MiniMax-M2.7-highspeed"
	WireAPI string // 线路协议，如 "responses"
	EnvKey  string // 存放密钥的环境变量名，如 "MINIMAX_API_KEY"（只写名字，不写值）
}

// CodexHomePath 返回某工作区私有 CODEX_HOME 的绝对路径。
func CodexHomePath(wsPath string) string {
	return filepath.Join(wsPath, filepath.FromSlash(CodexHomeRel))
}

// CreateCodexHome 在工作区内建私有 CODEX_HOME：首次写 config.toml（provider + 预置
// trust_level=untrusted + sandbox_mode=workspace-write），并按需从用户 ~/.codex/auth.json
// 拷一份登录态；若用户没有 auth.json（节点上的 MiniMax 直连、走环境变量注入密钥）则跳过。
// 返回私有 home 绝对路径，供 codex.Options.CodexHome 使用（#73 接缝）。重复调用幂等：
// 已存在 config.toml 时不覆盖，保留 codex 运行期写入的内容。
func CreateCodexHome(wsPath string, p CodexProvider) (string, error) {
	if strings.TrimSpace(wsPath) == "" {
		return "", fmt.Errorf("工作区路径不能为空；私有 CODEX_HOME 必须建在工作区内")
	}
	if err := p.validate(); err != nil {
		return "", err
	}
	home := CodexHomePath(wsPath)
	if err := os.MkdirAll(home, 0o700); err != nil {
		return "", fmt.Errorf("创建私有 CODEX_HOME %q 失败：%w", home, err)
	}

	cfgPath := filepath.Join(home, "config.toml")
	switch _, err := os.Stat(cfgPath); {
	case os.IsNotExist(err):
		real, err := filepath.EvalSymlinks(wsPath)
		if err != nil {
			return "", fmt.Errorf("解析工作区真实路径 %q 失败：%w", wsPath, err)
		}
		if err := os.WriteFile(cfgPath, []byte(p.configTOML(real, externalWritableRoots(real))), 0o600); err != nil {
			return "", fmt.Errorf("写私有 config.toml %q 失败：%w", cfgPath, err)
		}
	case err != nil:
		return "", fmt.Errorf("检查私有 config.toml %q 失败：%w", cfgPath, err)
	}

	if err := copyUserAuth(home); err != nil {
		return "", err
	}
	return home, nil
}

// configTOML 拼出私有 home 的 config.toml 内容；projectPath 是工作区真实路径，
// 作为 [projects."<path>"] 的键，确保 codex 按真实 cwd 命中这条 untrusted 记录。
// 始终输出 [sandbox_workspace_write] 段并开 network_access：阶段一「提 PR」要求 agent
// 能在沙箱内 git push、gh pr create 出网，而 workspace-write 默认断网。
// writableRoots 是沙箱 workspace-write 之外仍要放行写入的目录（如链接 worktree 的 git
// 公共目录），非空时才写进该段的 writable_roots。
func (p CodexProvider) configTOML(projectPath string, writableRoots []string) string {
	var b strings.Builder
	b.WriteString("# 由 museloop 生成：本工单工作区的私有 CODEX_HOME，删工作区即一并删除。\n")
	b.WriteString("# 密钥只写 env_key 名，值由进程环境注入，不落盘。\n")
	fmt.Fprintf(&b, "model_provider = %q\n", p.Name)
	fmt.Fprintf(&b, "model = %q\n", p.Model)
	// workspace-write 让 agent 能改代码，也促使 codex 触发项目信任记账——正好验证它只记到私有 home。
	b.WriteString("sandbox_mode = \"workspace-write\"\n\n")
	// 阶段一「提 PR」的必要条件：agent 要在沙箱内 push 分支、开 PR，必须放行网络。
	// 该段无论有无 writable_roots 都写出，writable_roots 仅按需出现。
	b.WriteString("[sandbox_workspace_write]\n")
	if len(writableRoots) > 0 {
		b.WriteString("writable_roots = [")
		for i, root := range writableRoots {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(tomlString(root))
		}
		b.WriteString("]\n")
	}
	b.WriteString("network_access = true\n\n")
	fmt.Fprintf(&b, "[model_providers.%s]\n", p.Name)
	fmt.Fprintf(&b, "name = %q\n", p.Name)
	fmt.Fprintf(&b, "base_url = %q\n", p.BaseURL)
	fmt.Fprintf(&b, "wire_api = %q\n", p.WireAPI)
	fmt.Fprintf(&b, "env_key = %q\n\n", p.EnvKey)
	fmt.Fprintf(&b, "[projects.%q]\n", projectPath)
	b.WriteString("trust_level = \"untrusted\"\n")
	return b.String()
}

// externalWritableRoots 返回 workspace-write 沙箱之外仍需放行写入的目录。
// 链接 worktree 的 git 元数据不在工作区内：.git 只是一个指向主仓 <main>/.git/worktrees/<id>
// 的文件，对象/引用在公共目录 <main>/.git，worktree 专属的 index/HEAD 在 git 目录
// <main>/.git/worktrees/<id>。codex 的 workspace-write 默认把 .git 当只读，必须在 writable_roots
// 里同时显式列出这两个目录，agent 的 git add/commit 才不被拒（#76 实测：只列公共目录仍失败，
// 合并两者才成功）。两者都在工作区内的普通仓库无需额外放行。
// 系统临时目录（$TMPDIR）本来就是 workspace-write 默认可写：若 git 目录落在其中则无需再列，
// 反而会因为显式设置 writable_roots 覆盖掉默认可写集、并在 /var 软链路径上引入解析问题。
// git 命令失败按「不阻断」处理：告警并跳过，建 home 照常进行。
func externalWritableRoots(wsReal string) []string {
	tempRoot := os.TempDir()
	if resolved, err := filepath.EvalSymlinks(tempRoot); err == nil {
		tempRoot = resolved
	}
	var dirs []string
	seen := map[string]bool{}
	okAny := false
	for _, flag := range []string{"--git-common-dir", "--git-dir"} {
		dir, ok := gitRevParseDir(wsReal, flag)
		if !ok {
			continue
		}
		okAny = true
		dir = filepath.Clean(dir)
		if isWithin(wsReal, dir) || isWithin(tempRoot, dir) || seen[dir] {
			continue
		}
		seen[dir] = true
		dirs = append(dirs, dir)
	}
	if !okAny {
		log.Printf("警告：无法解析工作区 %q 的 git 目录，codex 沙箱内 git 提交可能被拒", wsReal)
		return nil
	}
	return dirs
}

// gitRevParseDir 用 git 计算工作区的某个目录绝对路径（flag 为 --git-common-dir 或 --git-dir）；
// 失败或输出为空时 ok=false。
func gitRevParseDir(wsPath, flag string) (string, bool) {
	out, err := exec.Command("git", "-C", wsPath, "rev-parse", "--path-format=absolute", flag).Output()
	if err != nil {
		return "", false
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		return "", false
	}
	return dir, true
}

// isWithin 判断 p 是否落在 root 之内（含相等）。
func isWithin(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

// tomlString 把字符串编码成 TOML 基本字符串（双引号），对反斜杠、引号与控制字符转义，
// 避免路径里的特殊字符破坏 config.toml（Go 的 %q 会产出 TOML 不认的 \xNN 转义）。
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func (p CodexProvider) validate() error {
	switch {
	case strings.TrimSpace(p.Name) == "":
		return fmt.Errorf("私有 CODEX_HOME 的 provider 名不能为空")
	case strings.TrimSpace(p.BaseURL) == "":
		return fmt.Errorf("provider %s 的 base_url 不能为空", p.Name)
	case strings.TrimSpace(p.Model) == "":
		return fmt.Errorf("provider %s 的 model 不能为空", p.Name)
	case strings.TrimSpace(p.WireAPI) == "":
		return fmt.Errorf("provider %s 的 wire_api 不能为空", p.Name)
	case strings.TrimSpace(p.EnvKey) == "":
		return fmt.Errorf("provider %s 的 env_key 不能为空（密钥只写变量名）", p.Name)
	}
	return nil
}

// copyUserAuth 把用户 ~/.codex/auth.json 拷进私有 home（0600）。用户目录没有 auth.json 时跳过：
// 节点上的 MiniMax 官方直连不经 ChatGPT 登录，密钥由 MINIMAX_API_KEY 环境变量注入，故无需 auth.json。
func copyUserAuth(home string) error {
	uh, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	src := filepath.Join(uh, ".codex", "auth.json")
	data, err := os.ReadFile(src)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取用户 auth.json %q 失败：%w", src, err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), data, 0o600); err != nil {
		return fmt.Errorf("拷贝 auth.json 到私有 home 失败：%w", err)
	}
	return nil
}
