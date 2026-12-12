// Package doctor 做环境体检：codex 版本与登录态、git、配置合法性、磁盘与内存余量，
// 缺哪项就指哪项（铁律 F01/F02/F32）。
package doctor

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/musey168/museloop/internal/config"
)

// Level 是体检项的结论等级。
type Level int

const (
	OK   Level = iota // 通过
	Warn              // 警告：不影响启动，但留意
	Fail              // 失败：需要修复
)

func (l Level) String() string {
	switch l {
	case OK:
		return "通过"
	case Warn:
		return "警告"
	default:
		return "失败"
	}
}

// Check 是一条体检结论。
type Check struct {
	Name   string
	Level  Level
	Detail string
	Next   string // 下一步动作，空表示无需
}

// Run 依次检查各体检项并返回结论。
func Run(userPath, repoPath string) []Check {
	checks := []Check{
		checkCodexVersion(),
		checkCodexLogin(),
		checkGit(),
	}

	cfg, cfgErr := config.Load(userPath, repoPath)
	root := ""
	if cfgErr != nil {
		checks = append(checks, Check{
			Name:   "配置合法性",
			Level:  Fail,
			Detail: cfgErr.Error(),
			Next:   "按提示修正配置键后重试 musey doctor",
		})
	} else {
		root = cfg.Workspace.Root
		checks = append(checks, Check{
			Name:   "配置合法性",
			Level:  OK,
			Detail: fmt.Sprintf("配置合法；工作区根 %s，并发上限 %d", cfg.Workspace.Root, cfg.MaxConcurrentAgents),
		})
	}

	checks = append(checks, checkDisk(root), checkMemory())
	return checks
}

func checkCodexVersion() Check {
	out, err := exec.Command("codex", "--version").CombinedOutput()
	if err != nil {
		return Check{
			Name:   "codex 版本",
			Level:  Fail,
			Detail: "未找到 codex 可执行文件（codex --version 失败）",
			Next:   "安装 Codex CLI 并确保它在 PATH 中",
		}
	}
	return Check{Name: "codex 版本", Level: OK, Detail: strings.TrimSpace(string(out))}
}

func checkCodexLogin() Check {
	if _, err := exec.LookPath("codex"); err != nil {
		return Check{Name: "codex 登录态", Level: Warn, Detail: "未安装 codex，跳过", Next: "先安装 Codex CLI"}
	}
	if err := exec.Command("codex", "login", "status").Run(); err != nil {
		return Check{
			Name:   "codex 登录态",
			Level:  Warn,
			Detail: "codex 未登录",
			Next:   "如需用 OpenAI 账号跑 codex：执行 codex login；直连 MiniMax 可忽略此警告",
		}
	}
	return Check{Name: "codex 登录态", Level: OK, Detail: "已登录"}
}

func checkGit() Check {
	out, err := exec.Command("git", "--version").CombinedOutput()
	if err != nil {
		return Check{Name: "git", Level: Fail, Detail: "未找到 git", Next: "安装 git 并确保在 PATH 中"}
	}
	return Check{Name: "git", Level: OK, Detail: strings.TrimSpace(string(out))}
}

func checkDisk(root string) Check {
	if root == "" {
		root, _ = os.UserHomeDir()
	}
	if _, err := os.Stat(root); err != nil {
		root, _ = os.UserHomeDir()
	}
	out, err := exec.Command("df", "-k", root).Output()
	if err != nil {
		return Check{Name: "磁盘余量", Level: Warn, Detail: "无法读取磁盘信息", Next: "检查 " + root + " 是否可访问"}
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	fields := strings.Fields(lines[len(lines)-1])
	if len(fields) < 4 {
		return Check{Name: "磁盘余量", Level: Warn, Detail: "无法解析 df 输出"}
	}
	availKB, err := strconv.ParseInt(fields[3], 10, 64)
	const minKB = 5 * 1024 * 1024 // 5GB
	if err != nil {
		return Check{Name: "磁盘余量", Level: Warn, Detail: "无法解析 df 输出"}
	}
	detail := fmt.Sprintf("可用 %s（阈值 5GB，挂载点 %s）", humanGB(availKB*1024), root)
	if availKB < minKB {
		return Check{Name: "磁盘余量", Level: Fail, Detail: detail, Next: "清理磁盘空间后重试"}
	}
	return Check{Name: "磁盘余量", Level: OK, Detail: detail}
}

func checkMemory() Check {
	totalOut, err := exec.Command("sysctl", "-n", "hw.memsize").Output()
	if err != nil {
		return Check{Name: "内存余量", Level: Warn, Detail: "无法读取内存信息"}
	}
	total, err := strconv.ParseInt(strings.TrimSpace(string(totalOut)), 10, 64)
	if err != nil || total <= 0 {
		return Check{Name: "内存余量", Level: Warn, Detail: "无法解析内存总量"}
	}
	swapUsed := swapUsedBytes()
	avail := availableBytes()
	if swapUsed < 0 || avail < 0 {
		return Check{Name: "内存余量", Level: Warn, Detail: "无法读取 swap 或可用内存"}
	}
	pct := float64(avail) / float64(total) * 100
	detail := fmt.Sprintf("总内存 %s，可用 %s（%.0f%%），swap 已用 %s", humanGB(total), humanGB(avail), pct, humanGB(swapUsed))
	const swapLimit = int64(3.5 * 1024 * 1024 * 1024) // 3.5GB
	if swapUsed > swapLimit || pct < 30 {
		return Check{Name: "内存余量", Level: Warn, Detail: detail, Next: "内存偏紧，派工前换台机器或关闭其他程序，暂不要多开 agent"}
	}
	return Check{Name: "内存余量", Level: OK, Detail: detail}
}

func swapUsedBytes() int64 {
	out, err := exec.Command("sysctl", "-n", "vm.swapusage").Output()
	if err != nil {
		return -1
	}
	s := string(out)
	i := strings.Index(s, "used = ")
	if i < 0 {
		return -1
	}
	fields := strings.Fields(s[i+len("used = "):])
	if len(fields) == 0 {
		return -1
	}
	return parseHumanSize(fields[0])
}

func availableBytes() int64 {
	out, err := exec.Command("vm_stat").Output()
	if err != nil {
		return -1
	}
	lines := strings.Split(string(out), "\n")
	pageSize := int64(4096)
	var pages int64
	for _, ln := range lines {
		if strings.Contains(ln, "page size of") {
			if n := firstInt(ln); n > 0 {
				pageSize = int64(n)
			}
		}
		if strings.HasPrefix(ln, "Pages free:") || strings.HasPrefix(ln, "Pages inactive:") || strings.HasPrefix(ln, "Pages speculative:") {
			pages += int64(firstInt(ln))
		}
	}
	if pages == 0 {
		return -1
	}
	return pages * pageSize
}

// parseHumanSize 解析 "1703.06M" / "1.5G" / "512K" 这样的量。
func parseHumanSize(s string) int64 {
	if len(s) < 2 {
		return -1
	}
	unit := s[len(s)-1]
	num, err := strconv.ParseFloat(s[:len(s)-1], 64)
	if err != nil {
		return -1
	}
	switch unit {
	case 'K':
		return int64(num * 1024)
	case 'M':
		return int64(num * 1024 * 1024)
	case 'G':
		return int64(num * 1024 * 1024 * 1024)
	}
	return int64(num)
}

// firstInt 取字符串里第一段连续数字。
func firstInt(s string) int {
	start := -1
	for i, r := range s {
		if r >= '0' && r <= '9' {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			n, _ := strconv.Atoi(s[start:i])
			return n
		}
	}
	if start >= 0 {
		n, _ := strconv.Atoi(s[start:])
		return n
	}
	return 0
}

func humanGB(b int64) string {
	return fmt.Sprintf("%.1fGB", float64(b)/(1024*1024*1024))
}
