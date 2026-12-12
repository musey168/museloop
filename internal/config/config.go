// Package config 负责读取 museloop 的两层配置（用户层 + 仓库层）、按同名键覆盖合并并校验。
// 校验失败时返回 *ConfigError，指明是哪个键、期望什么，不做静默降级（ADR 0007）。
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/musey168/museloop/internal/repo"
)

// 默认值。端口与监听地址不在这里：服务固定只绑 127.0.0.1:7878，配置文件改不动对外暴露。
const (
	DefaultMaxConcurrentAgents = 10
	DefaultHarness             = "codex"
	defaultWorkspaceRoot       = "~/Desktop/mwt"
	defaultCodexPath           = "codex"
	DefaultHookTimeoutMS       = 60000
	// 资源层默认阈值（docs/功能规格.md F10、规格-架构 四）：swap 超 3.5G 或可用内存低于 30% 不派。
	DefaultSwapLimitGB   = 3.5
	DefaultMinMemFreePct = 30
)

// 支持的用户层/仓库层/项目层顶层键，用于报错时列出期望值。
var topLevelKeys = []string{"workspace", "max_concurrent_agents", "max_concurrent_agents_per_host",
	"max_concurrent_agents_by_state", "harness", "codex", "repos", "projects", "hooks",
	"dispatch", "resources", "name", "description", "default_repo", "workflow", "budget",
	"global_budget", "max_concurrent", "workspace_root", "gitlab", "gate"}

// DispatchConfig 是调度筛选规则（docs/功能规格.md F07）：生效状态 / 终态状态 / 查询表达式 /
// 声明式派工规则。生效与终态的差集即可派工的状态；query_filter 在此之上继续收窄候选；
// dispatch.rules 再在候选上做规则判定（语义见 docs/派工规则.md）。
type DispatchConfig struct {
	ActiveStates   []string
	TerminalStates []string
	QueryFilter    string
	Rules          []DispatchRule
}

// DispatchRule 是一条声明式派工规则：Match 里出现的每个键都要满足（AND），
// 同一个键的多个值任一满足即可（OR/ANY-of）。Match 全空（没有 match 条件）的规则匹配所有工单，作兜底。
// 规则本身只描述「匹配什么」，不写派工动作——引擎对所有规则一视同仁（#86）。
type DispatchRule struct {
	Name  string
	Match RuleMatch
}

// RuleMatch 是规则的可选匹配条件；某字段为空表示该键不参与匹配（不做该维度判断）。
type RuleMatch struct {
	Labels     []string           // 标签 glob（path.Match，大小写不敏感，ANY-of）
	IssueType  []string           // 工单类型 work_type（code/research/ops）精确匹配，大小写不敏感，ANY-of
	Priority   *PriorityPredicate // 优先级数值比较
	Identifier []string           // 编号 glob（path.Match，大小写敏感，ANY-of）
	Assignee   []string           // 负责人精确匹配，大小写不敏感，ANY-of
	Title      []string           // 标题整词匹配，大小写不敏感，ANY-of
}

// PriorityPredicate 是优先级数值比较谓词：Op 取 eq / in / lt / lte / gt / gte 之一，
// Values 为比较值（in 为多项，其余为单项）。
type PriorityPredicate struct {
	Op     string
	Values []int
}

// WorkspaceConfig 是工作区相关设置。
type WorkspaceConfig struct {
	Root string
}

// ResourceConfig 是资源层刹车阈值（docs/功能规格.md F10）：派工前查 swap 与可用内存，
// swap 占用超过 SwapLimitGB 或可用内存低于 MinMemFreePct 时不派新工。
type ResourceConfig struct {
	SwapLimitGB   float64
	MinMemFreePct int
}

// CodexConfig 是 codex 相关设置。
type CodexConfig struct {
	Path string
}

// GitLabConfig 是 GitLab 任务源的站点级配置。
// 仓库来源优先从项目 default_repo / project_repos / 本机 checkout 远端自动推导；
// 显式配置 project 只用于补充推导不出来的项目，或把不带 gitlab 字样的自建站点标成 GitLab。
type GitLabConfig struct {
	URL      string // 站点根地址，默认 https://gitlab.com
	TokenEnv string // 令牌所在环境变量名，默认 GITLAB_TOKEN
	Project  string // 可选显式项目路径，如 group/sub/project
}

// HooksConfig 是四个工作区生命周期钩子的脚本；空串表示该钩子不跑。
type HooksConfig struct {
	AfterCreate  string // 建目录后，仅在目录首次新建时跑
	BeforeRun    string // 运行前，每次尝试都跑
	AfterRun     string // 运行后，每次尝试都跑
	BeforeRemove string // 删目录前，必须先跑，失败则不删
	TimeoutMS    int    // 单个钩子超时（毫秒）
}

// RolesConfig 是角色两层查找的目录（ADR 0010）：仓库层 <仓库>/roles、个人层 ~/.museloop/roles。
// 同名角色个人层覆盖仓库层；文件不是 YAML 配置项，加载与校验在 internal/role 完成。
type RolesConfig struct {
	RepoDir     string // 仓库层角色目录
	PersonalDir string // 个人层角色目录
}

// GateConfig 是第三层命令门禁的判定依据（docs/功能规格.md F17）：项目级命令清单 +
// 取哪个角色的门禁清单 + 失败回灌重试上限。改这里即改判定依据，不用改代码。
// 票级 checks/gate 仍覆盖项目级清单（#77）。
type GateConfig struct {
	Commands   []string // 项目级门禁命令；空表示只按角色与票级配置判定
	Role       string   // 取该角色 roles/<名>.yaml 的 gates 清单；空表示不取角色门禁
	RetryLimit int      // 门禁失败后续跑重试次数上限：-1 表示未配置（调用方取默认），0 表示不回灌
}

// GateRetryUnset 是 gate.retry_limit 未配置时的取值：与「明确配 0＝不回灌」区分开。
const GateRetryUnset = -1

// RetryConfig 是重试上限（docs/功能规格.md F17/F19，#115）：评审类回灌重试上限 +
// 一张票的续跑回合总上限。改这里即改上限，不用改代码；到顶把票升级交给人（needs-human）。
// 0 表示明确不回灌/不续跑；不写这个键（-1）才用默认值。
type RetryConfig struct {
	ReviewLimit int // 评审不通过后的回灌重试上限：-1 未配置（默认 2），0 不回灌
	MaxTurns    int // 一张票的续跑回合总上限：-1 未配置（默认 3），0 不续跑
}

// RetryUnset 是 retry 段某键未配置时的取值：与「明确配 0＝不回灌/不续跑」区分开。
const RetryUnset = -1

// 重试上限默认值：评审类最多重试 2 次；一张票最多 3 个续跑回合（票面 #115）。
const (
	DefaultReviewRetryLimit = 2
	DefaultMaxContinueTurns = 3
)

// BudgetConfig 是预算（日/周/月 token 与成本上限、警告百分比）。
// 项目级预算与全局预算共用这一结构：0 表示该维度不限；WarnPercent<=0 表示不告警。
// 成本/运行表（#89/#91）未就绪前只做配置加载与校验。
type BudgetConfig struct {
	DailyUSD      float64
	WeeklyUSD     float64
	MonthlyUSD    float64
	DailyTokens   int
	WeeklyTokens  int
	MonthlyTokens int
	WarnPercent   int
}

// Config 是两层配置合并后的结果。
type Config struct {
	Workspace                  WorkspaceConfig
	MaxConcurrentAgents        int
	MaxConcurrentAgentsPerHost int
	MaxConcurrentAgentsByState map[string]int
	Resources                  ResourceConfig
	Harness                    string
	Codex                      CodexConfig
	GitLab                     GitLabConfig
	Hooks                      HooksConfig
	Roles                      RolesConfig
	Gate                       GateConfig
	Retry                      RetryConfig
	Dispatch                   DispatchConfig
	Repos                      []repo.Spec
	Projects                   map[string]string

	// 项目层字段：用户层可给默认值，项目配置文件同名键覆盖。
	ProjectName          string
	ProjectDescription   string
	DefaultRepo          string
	Workflow             string
	Budget               BudgetConfig
	GlobalBudget         BudgetConfig
	ProjectMaxConcurrent int
	ProjectWorkspaceRoot string
}

// ProjectConfig 是单个项目解析后的有效配置（用户层叠加该项目配置层）。
type ProjectConfig struct {
	ID                  string
	Name                string
	Description         string
	DefaultRepo         string
	Workflow            string
	Budget              BudgetConfig
	Gate                GateConfig
	Retry               RetryConfig
	Roles               RolesConfig
	MaxConcurrent       int
	MaxConcurrentAgents int
	WorkspaceRoot       string
	Repos               []repo.Spec
}

// ConfigError 描述单个配置键的错误：哪一层的哪个键、期望什么。
type ConfigError struct {
	Key    string // 出错键的完整路径，如 harness 或 workspace.root
	Expect string // 期望什么
}

func (e *ConfigError) Error() string {
	return fmt.Sprintf("配置键 %q 有误：%s", e.Key, e.Expect)
}

// UserConfigPath 返回用户层配置路径 ~/.museloop/config.yaml。
func UserConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".museloop", "config.yaml")
	}
	return filepath.Join(home, ".museloop", "config.yaml")
}

// RepoConfigPath 返回仓库根目录下的 museloop.yaml 路径。
func RepoConfigPath(dir string) string {
	return filepath.Join(dir, "museloop.yaml")
}

// Load 先读用户层、再读仓库层，同名键仓库层覆盖用户层，最后返回合并校验后的配置。
// 文件不存在视为使用默认值。
func Load(userPath, repoPath string) (*Config, error) {
	cfg := &Config{
		Workspace:                  WorkspaceConfig{Root: expandHome(defaultWorkspaceRoot)},
		MaxConcurrentAgents:        DefaultMaxConcurrentAgents,
		MaxConcurrentAgentsByState: map[string]int{},
		Resources:                  ResourceConfig{SwapLimitGB: DefaultSwapLimitGB, MinMemFreePct: DefaultMinMemFreePct},
		Harness:                    DefaultHarness,
		Codex:                      CodexConfig{Path: defaultCodexPath},
		GitLab:                     GitLabConfig{URL: "https://gitlab.com", TokenEnv: "GITLAB_TOKEN"},
		Hooks:                      HooksConfig{TimeoutMS: DefaultHookTimeoutMS},
		Gate:                       GateConfig{RetryLimit: GateRetryUnset},
		Retry:                      RetryConfig{ReviewLimit: RetryUnset, MaxTurns: RetryUnset},
		Dispatch: DispatchConfig{
			ActiveStates:   []string{"todo"},
			TerminalStates: []string{"done", "failed", "closed"},
		},
		Projects: map[string]string{},
	}
	// 角色两层目录（ADR 0010）：个人层与用户层配置同级，仓库层与仓库层配置同级。
	cfg.Roles.PersonalDir = filepath.Join(filepath.Dir(userPath), "roles")
	if repoPath != "" {
		cfg.Roles.RepoDir = filepath.Join(filepath.Dir(repoPath), "roles")
	}
	if err := applyFile(cfg, userPath); err != nil {
		return nil, err
	}
	if err := applyFile(cfg, repoPath); err != nil {
		return nil, err
	}
	return cfg, nil
}

func applyFile(cfg *Config, path string) error {
	body, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取配置文件 %s 失败：%w", path, err)
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil
	}
	var raw map[string]any
	if err := yaml.Unmarshal(body, &raw); err != nil {
		return fmt.Errorf("配置文件 %s 不是合法的 YAML：%w", path, err)
	}
	if err := applyMap(cfg, raw); err != nil {
		return fmt.Errorf("配置文件 %s：%w", path, err)
	}
	return nil
}

// applyMap 把一份已解析的配置映射合并进 cfg，只处理其中出现的键。
func applyMap(cfg *Config, raw map[string]any) error {
	for key, val := range raw {
		switch key {
		case "workspace":
			m, err := asMap(key, val)
			if err != nil {
				return err
			}
			for k, v := range m {
				switch k {
				case "root":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "workspace.root", Expect: "字符串形式的目录路径，例如 ~/Desktop/mwt"}
					}
					cfg.Workspace.Root = expandHome(s)
				default:
					return &ConfigError{Key: "workspace." + k, Expect: "无法识别的键；workspace 下支持：root"}
				}
			}
		case "max_concurrent_agents":
			n, ok := val.(int)
			if !ok {
				return &ConfigError{Key: key, Expect: "整数，例如 10"}
			}
			if n < 1 {
				return &ConfigError{Key: key, Expect: "不小于 1 的整数"}
			}
			cfg.MaxConcurrentAgents = n
		case "max_concurrent_agents_per_host":
			n, ok := val.(int)
			if !ok {
				return &ConfigError{Key: key, Expect: "整数（0 表示不限）"}
			}
			if n < 0 {
				return &ConfigError{Key: key, Expect: "不小于 0 的整数（0 表示不限）"}
			}
			cfg.MaxConcurrentAgentsPerHost = n
		case "max_concurrent_agents_by_state":
			m, err := asMap(key, val)
			if err != nil {
				return err
			}
			for state, v := range m {
				n, ok := v.(int)
				if !ok || n < 0 {
					return &ConfigError{Key: key + "." + state, Expect: "不小于 0 的整数（该状态的并发上限）"}
				}
				cfg.MaxConcurrentAgentsByState[strings.ToLower(strings.TrimSpace(state))] = n
			}
		case "harness":
			s, ok := val.(string)
			if !ok {
				return &ConfigError{Key: key, Expect: "字符串，当前只支持 codex"}
			}
			if s != "codex" {
				return &ConfigError{Key: key, Expect: fmt.Sprintf("codex（当前只支持 codex），得到 %q", s)}
			}
			cfg.Harness = s
		case "codex":
			m, err := asMap(key, val)
			if err != nil {
				return err
			}
			for k, v := range m {
				switch k {
				case "path":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "codex.path", Expect: "字符串形式的可执行文件路径，例如 codex"}
					}
					cfg.Codex.Path = s
				default:
					return &ConfigError{Key: "codex." + k, Expect: "无法识别的键；codex 下支持：path"}
				}
			}
		case "gitlab":
			m, err := asMap(key, val)
			if err != nil {
				return err
			}
			for k, v := range m {
				switch k {
				case "url":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "gitlab.url", Expect: "字符串形式的站点根地址，例如 https://gitlab.example.com"}
					}
					u, err := normalizeGitLabSiteURL(s)
					if err != nil {
						return &ConfigError{Key: "gitlab.url", Expect: err.Error()}
					}
					cfg.GitLab.URL = u
				case "token_env":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "gitlab.token_env", Expect: "字符串形式的环境变量名，例如 GITLAB_TOKEN"}
					}
					s = strings.TrimSpace(s)
					if !validEnvName(s) {
						return &ConfigError{Key: "gitlab.token_env", Expect: "合法的环境变量名（字母或下划线开头，只含字母、数字、下划线）"}
					}
					cfg.GitLab.TokenEnv = s
				case "project":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "gitlab.project", Expect: "字符串形式的项目路径，例如 group/sub/project"}
					}
					s = strings.Trim(strings.TrimSpace(s), "/")
					if !validGitLabProjectPath(s) {
						return &ConfigError{Key: "gitlab.project", Expect: "GitLab 项目路径（group/sub/project，至少含命名空间与项目名）"}
					}
					cfg.GitLab.Project = s
				default:
					return &ConfigError{Key: "gitlab." + k, Expect: "无法识别的键；gitlab 下支持：url、token_env、project"}
				}
			}
		case "hooks":
			m, err := asMap(key, val)
			if err != nil {
				return err
			}
			for k, v := range m {
				switch k {
				case "after_create":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "hooks.after_create", Expect: "字符串形式的 shell 脚本"}
					}
					cfg.Hooks.AfterCreate = s
				case "before_run":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "hooks.before_run", Expect: "字符串形式的 shell 脚本"}
					}
					cfg.Hooks.BeforeRun = s
				case "after_run":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "hooks.after_run", Expect: "字符串形式的 shell 脚本"}
					}
					cfg.Hooks.AfterRun = s
				case "before_remove":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "hooks.before_remove", Expect: "字符串形式的 shell 脚本"}
					}
					cfg.Hooks.BeforeRemove = s
				case "timeout_ms":
					n, ok := v.(int)
					if !ok {
						return &ConfigError{Key: "hooks.timeout_ms", Expect: "整数毫秒，例如 60000"}
					}
					if n < 1 {
						return &ConfigError{Key: "hooks.timeout_ms", Expect: "不小于 1 的整数毫秒"}
					}
					cfg.Hooks.TimeoutMS = n
				default:
					return &ConfigError{Key: "hooks." + k, Expect: "无法识别的键；hooks 下支持：after_create、before_run、after_run、before_remove、timeout_ms"}
				}
			}
		case "gate":
			g, err := parseGate(val)
			if err != nil {
				return err
			}
			// 本层没写 retry_limit 时沿用上一层的值（与 budget 等段的逐键覆盖一致），
			// 免得项目层只写 commands 就把用户层的重试上限抹成默认。
			if g.RetryLimit == GateRetryUnset {
				g.RetryLimit = cfg.Gate.RetryLimit
			}
			cfg.Gate = g
		case "retry":
			r, err := parseRetry(val)
			if err != nil {
				return err
			}
			// 逐键覆盖：本层没写的键沿用上一层的值，免得项目层只写一个键就把另一个抹成默认。
			if r.ReviewLimit == RetryUnset {
				r.ReviewLimit = cfg.Retry.ReviewLimit
			}
			if r.MaxTurns == RetryUnset {
				r.MaxTurns = cfg.Retry.MaxTurns
			}
			cfg.Retry = r
		case "dispatch":
			m, err := asMap(key, val)
			if err != nil {
				return err
			}
			for k, v := range m {
				switch k {
				case "active_states":
					ss, err := asStringList("dispatch.active_states", v)
					if err != nil {
						return err
					}
					if len(ss) == 0 {
						return &ConfigError{Key: "dispatch.active_states", Expect: "至少一个状态，例如 [todo]"}
					}
					cfg.Dispatch.ActiveStates = ss
				case "terminal_states":
					ss, err := asStringList("dispatch.terminal_states", v)
					if err != nil {
						return err
					}
					cfg.Dispatch.TerminalStates = ss
				case "query_filter":
					s, ok := v.(string)
					if !ok {
						return &ConfigError{Key: "dispatch.query_filter", Expect: "字符串形式的查询表达式，例如 label:agent-ready"}
					}
					cfg.Dispatch.QueryFilter = s
				case "rules":
					rules, err := buildDispatchRules(v)
					if err != nil {
						return err
					}
					cfg.Dispatch.Rules = rules
				default:
					return &ConfigError{Key: "dispatch." + k, Expect: "无法识别的键；dispatch 下支持：active_states、terminal_states、query_filter、rules"}
				}
			}
		case "resources":
			m, err := asMap(key, val)
			if err != nil {
				return err
			}
			for k, v := range m {
				switch k {
				case "swap_limit_gb":
					f, ok := asFloat(v)
					if !ok || f <= 0 {
						return &ConfigError{Key: "resources.swap_limit_gb", Expect: "大于 0 的数字（swap 占用阈值，单位 GB）"}
					}
					cfg.Resources.SwapLimitGB = f
				case "min_mem_free_pct":
					n, ok := v.(int)
					if !ok || n < 1 || n > 100 {
						return &ConfigError{Key: "resources.min_mem_free_pct", Expect: "1~100 的整数（可用内存百分比下限）"}
					}
					cfg.Resources.MinMemFreePct = n
				default:
					return &ConfigError{Key: "resources." + k, Expect: "无法识别的键；resources 下支持：swap_limit_gb、min_mem_free_pct"}
				}
			}
		case "repos":
			repos, err := parseRepos(val)
			if err != nil {
				return err
			}
			cfg.Repos = repos
		case "projects":
			m, err := asMap(key, val)
			if err != nil {
				return err
			}
			for id, v := range m {
				s, ok := v.(string)
				if !ok {
					return &ConfigError{Key: "projects." + id, Expect: "字符串形式的项目配置文件路径"}
				}
				cfg.Projects[id] = s
			}
		case "name":
			s, ok := val.(string)
			if !ok {
				return &ConfigError{Key: key, Expect: "字符串形式的项目显示名"}
			}
			cfg.ProjectName = s
		case "description":
			s, ok := val.(string)
			if !ok {
				return &ConfigError{Key: key, Expect: "字符串形式的项目说明"}
			}
			cfg.ProjectDescription = s
		case "default_repo":
			s, ok := val.(string)
			if !ok {
				return &ConfigError{Key: key, Expect: "字符串形式的本机 checkout 路径"}
			}
			cfg.DefaultRepo = expandHome(s)
		case "workflow":
			s, ok := val.(string)
			if !ok {
				return &ConfigError{Key: key, Expect: "字符串形式的流程模板名"}
			}
			cfg.Workflow = s
		case "workspace_root":
			s, ok := val.(string)
			if !ok {
				return &ConfigError{Key: key, Expect: "字符串形式的目录路径"}
			}
			cfg.ProjectWorkspaceRoot = expandHome(s)
		case "max_concurrent":
			n, ok := val.(int)
			if !ok {
				return &ConfigError{Key: key, Expect: "整数（0 表示只受全局与资源约束）"}
			}
			if n < 0 {
				return &ConfigError{Key: key, Expect: "不小于 0 的整数"}
			}
			cfg.ProjectMaxConcurrent = n
		case "budget":
			if err := parseBudgetInto("budget", val, &cfg.Budget); err != nil {
				return err
			}
		case "global_budget":
			if err := parseBudgetInto("global_budget", val, &cfg.GlobalBudget); err != nil {
				return err
			}
		default:
			return &ConfigError{Key: key, Expect: "无法识别的键；支持的顶层键：" + strings.Join(topLevelKeys, "、")}
		}
	}
	return nil
}

// parseGate 解析 gate 段：命令清单、角色名、重试上限。未知键与坏值点名到具体键（ADR 0007）。
func parseGate(val any) (GateConfig, error) {
	m, err := asMap("gate", val)
	if err != nil {
		return GateConfig{}, err
	}
	var g GateConfig
	g.RetryLimit = GateRetryUnset
	for k, v := range m {
		switch k {
		case "commands":
			cmds, err := asStringList("gate.commands", v)
			if err != nil {
				return GateConfig{}, err
			}
			g.Commands = cmds
		case "role":
			s, ok := v.(string)
			if !ok {
				return GateConfig{}, &ConfigError{Key: "gate.role", Expect: "字符串形式的角色名（roles/<名>.yaml）"}
			}
			g.Role = strings.TrimSpace(s)
		case "retry_limit":
			n, ok := v.(int)
			if !ok {
				return GateConfig{}, &ConfigError{Key: "gate.retry_limit", Expect: "整数，例如 2（0 表示不回灌，一次判定即止）"}
			}
			if n < 0 {
				return GateConfig{}, &ConfigError{Key: "gate.retry_limit", Expect: "不小于 0 的整数（0 表示不回灌；不写这个键才用默认值）"}
			}
			g.RetryLimit = n
		default:
			return GateConfig{}, &ConfigError{Key: "gate." + k, Expect: "无法识别的键；gate 下支持：commands、role、retry_limit"}
		}
	}
	return g, nil
}

// parseRetry 解析 retry 段：评审重试上限与续跑回合总上限。未知键与坏值点名到具体键（ADR 0007）。
func parseRetry(val any) (RetryConfig, error) {
	m, err := asMap("retry", val)
	if err != nil {
		return RetryConfig{}, err
	}
	r := RetryConfig{ReviewLimit: RetryUnset, MaxTurns: RetryUnset}
	for k, v := range m {
		switch k {
		case "review_limit":
			n, ok := v.(int)
			if !ok {
				return RetryConfig{}, &ConfigError{Key: "retry.review_limit", Expect: "整数，例如 2（0 表示评审不通过不回灌）"}
			}
			if n < 0 {
				return RetryConfig{}, &ConfigError{Key: "retry.review_limit", Expect: "不小于 0 的整数（0 表示不回灌；不写这个键才用默认值）"}
			}
			r.ReviewLimit = n
		case "max_turns":
			n, ok := v.(int)
			if !ok {
				return RetryConfig{}, &ConfigError{Key: "retry.max_turns", Expect: "整数，例如 3（0 表示不续跑）"}
			}
			if n < 0 {
				return RetryConfig{}, &ConfigError{Key: "retry.max_turns", Expect: "不小于 0 的整数（0 表示不续跑；不写这个键才用默认值）"}
			}
			r.MaxTurns = n
		default:
			return RetryConfig{}, &ConfigError{Key: "retry." + k, Expect: "无法识别的键；retry 下支持：review_limit、max_turns"}
		}
	}
	return r, nil
}

// parseBudgetInto 解析一份预算映射（项目级 budget 或全局 global_budget 共用）。
// 金额单位美元、token 为整数，负数报错；未知键报错并列出支持的键（B7，不静默忽略）。
func parseBudgetInto(key string, val any, dst *BudgetConfig) error {
	m, err := asMap(key, val)
	if err != nil {
		return err
	}
	for k, v := range m {
		switch k {
		case "daily_usd", "weekly_usd", "monthly_usd":
			f, ok := asFloat(v)
			if !ok || f < 0 {
				return &ConfigError{Key: key + "." + k, Expect: "不小于 0 的金额（美元）"}
			}
			switch k {
			case "daily_usd":
				dst.DailyUSD = f
			case "weekly_usd":
				dst.WeeklyUSD = f
			case "monthly_usd":
				dst.MonthlyUSD = f
			}
		case "daily_tokens", "weekly_tokens", "monthly_tokens", "warn_percent":
			n, ok := v.(int)
			if !ok || n < 0 {
				return &ConfigError{Key: key + "." + k, Expect: "不小于 0 的整数"}
			}
			switch k {
			case "daily_tokens":
				dst.DailyTokens = n
			case "weekly_tokens":
				dst.WeeklyTokens = n
			case "monthly_tokens":
				dst.MonthlyTokens = n
			case "warn_percent":
				dst.WarnPercent = n
			}
		default:
			return &ConfigError{Key: key + "." + k,
				Expect: "无法识别的键；" + key + " 下支持：daily_usd、weekly_usd、monthly_usd、daily_tokens、weekly_tokens、monthly_tokens、warn_percent"}
		}
	}
	return nil
}

func asMap(key string, val any) (map[string]any, error) {
	if val == nil {
		return map[string]any{}, nil
	}
	m, ok := val.(map[string]any)
	if !ok {
		return nil, &ConfigError{Key: key, Expect: "一个映射（缩进的键值对）"}
	}
	return m, nil
}

// normalizeGitLabSiteURL 校验并归一 GitLab 站点地址：缺协议时补 https，去掉末尾斜杠。
func normalizeGitLabSiteURL(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("不能为空，例如 https://gitlab.example.com")
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", fmt.Errorf("合法的 http/https 站点地址，例如 https://gitlab.example.com")
	}
	return strings.TrimRight(s, "/"), nil
}

// validGitLabProjectPath 校验 GitLab 项目路径（命名空间 + 项目名，可含子组）。
func validGitLabProjectPath(s string) bool {
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	parts := strings.Split(s, "/")
	if len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return false
		}
	}
	return true
}

// validEnvName 校验环境变量名：字母或下划线开头，只含字母、数字、下划线。
func validEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			continue
		}
		if i > 0 && r >= '0' && r <= '9' {
			continue
		}
		return false
	}
	return true
}

// asStringList 把 YAML 序列解析成去空白、去空串的字符串列表；类型错误点名到具体下标。
func asStringList(key string, val any) ([]string, error) {
	if val == nil {
		return nil, nil
	}
	list, ok := val.([]any)
	if !ok {
		return nil, &ConfigError{Key: key, Expect: "字符串列表，例如 [todo, ready]"}
	}
	out := make([]string, 0, len(list))
	for i, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, &ConfigError{Key: fmt.Sprintf("%s[%d]", key, i), Expect: "字符串"}
		}
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out, nil
}

// parseRepos 解析 repos: 列表：每项含必填 path，可选 name、default_branch。
func parseRepos(val any) ([]repo.Spec, error) {
	if val == nil {
		return nil, nil
	}
	list, ok := val.([]any)
	if !ok {
		return nil, &ConfigError{Key: "repos", Expect: "仓库列表，每项含 path（可选 name、default_branch）"}
	}
	out := make([]repo.Spec, 0, len(list))
	for i, item := range list {
		key := fmt.Sprintf("repos[%d]", i)
		m, ok := item.(map[string]any)
		if !ok {
			return nil, &ConfigError{Key: key, Expect: "映射（缩进的键值对）"}
		}
		var spec repo.Spec
		for k, v := range m {
			s, ok := v.(string)
			if !ok {
				return nil, &ConfigError{Key: key + "." + k, Expect: "字符串"}
			}
			switch k {
			case "path":
				spec.Path = expandHome(s)
			case "name":
				spec.Name = s
			case "default_branch":
				spec.DefaultBranch = s
			default:
				return nil, &ConfigError{Key: key + "." + k, Expect: "无法识别的键；repos 每项支持：path、name、default_branch"}
			}
		}
		if strings.TrimSpace(spec.Path) == "" {
			return nil, &ConfigError{Key: key + ".path", Expect: "必填，指向本机已有的 git checkout 目录"}
		}
		out = append(out, spec)
	}
	return out, nil
}

// expandHome 把开头的 ~ 展开为用户主目录。
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// buildDispatchRules 解析 dispatch.rules 序列：每条规则只允许 name 与 match 两个键。
// 结构、未知键、坏 glob、坏的优先级谓词都在此一次性报错（启动即暴露，不等到派工时）。
func buildDispatchRules(val any) ([]DispatchRule, error) {
	if val == nil {
		return nil, nil
	}
	list, ok := val.([]any)
	if !ok {
		return nil, &ConfigError{Key: "dispatch.rules", Expect: "规则列表，每项含 match（可选 name、match）"}
	}
	out := make([]DispatchRule, 0, len(list))
	for i, item := range list {
		key := fmt.Sprintf("dispatch.rules[%d]", i)
		m, ok := item.(map[string]any)
		if !ok {
			return nil, &ConfigError{Key: key, Expect: "映射（缩进的键值对）"}
		}
		var rule DispatchRule
		for k, v := range m {
			switch k {
			case "name":
				s, ok := v.(string)
				if !ok {
					return nil, &ConfigError{Key: key + ".name", Expect: "字符串形式的规则名（用于日志）"}
				}
				rule.Name = strings.TrimSpace(s)
			case "match":
				rm, err := buildRuleMatch(key+".match", v)
				if err != nil {
					return nil, err
				}
				rule.Match = rm
			default:
				return nil, &ConfigError{Key: key + "." + k, Expect: "无法识别的键；规则每项支持：name、match"}
			}
		}
		out = append(out, rule)
	}
	return out, nil
}

// buildRuleMatch 解析一条规则的 match 块：每个键都是可选的，出现才校验。
func buildRuleMatch(key string, val any) (RuleMatch, error) {
	m, err := asMap(key, val)
	if err != nil {
		return RuleMatch{}, err
	}
	var rm RuleMatch
	for k, v := range m {
		switch k {
		case "labels":
			ss, err := asStringList(key+".labels", v)
			if err != nil {
				return RuleMatch{}, err
			}
			if err := validateGlobs(key+".labels", ss); err != nil {
				return RuleMatch{}, err
			}
			rm.Labels = ss
		case "issue_type":
			ss, err := asStringList(key+".issue_type", v)
			if err != nil {
				return RuleMatch{}, err
			}
			rm.IssueType = ss
		case "priority":
			p, err := buildPriorityPredicate(key+".priority", v)
			if err != nil {
				return RuleMatch{}, err
			}
			rm.Priority = p
		case "identifier":
			ss, err := asStringList(key+".identifier", v)
			if err != nil {
				return RuleMatch{}, err
			}
			if err := validateGlobs(key+".identifier", ss); err != nil {
				return RuleMatch{}, err
			}
			rm.Identifier = ss
		case "assignee":
			ss, err := asStringList(key+".assignee", v)
			if err != nil {
				return RuleMatch{}, err
			}
			rm.Assignee = ss
		case "title":
			ss, err := asStringList(key+".title", v)
			if err != nil {
				return RuleMatch{}, err
			}
			rm.Title = ss
		default:
			return RuleMatch{}, &ConfigError{Key: key + "." + k, Expect: "无法识别的匹配键；match 下支持：labels、issue_type、priority、identifier、assignee、title"}
		}
	}
	return rm, nil
}

// validateGlobs 用 path.Match 试跑每个模式，坏模式在加载时就点名到下标，不留到派工时。
func validateGlobs(key string, patterns []string) error {
	for i, p := range patterns {
		if _, err := path.Match(p, ""); err != nil {
			return &ConfigError{Key: fmt.Sprintf("%s[%d]", key, i), Expect: "合法的 glob 模式（支持 * ? [set]）：" + err.Error()}
		}
	}
	return nil
}

// buildPriorityPredicate 解析 priority 谓词：只允许一个比较键（eq/in/lt/lte/gt/gte）。
func buildPriorityPredicate(key string, val any) (*PriorityPredicate, error) {
	m, ok := val.(map[string]any)
	if !ok {
		return nil, &ConfigError{Key: key, Expect: "优先级谓词映射，例如 { lte: 2 }"}
	}
	if len(m) != 1 {
		return nil, &ConfigError{Key: key, Expect: "只填一个比较键（eq / in / lt / lte / gt / gte）"}
	}
	for op, v := range m {
		switch op {
		case "eq", "lt", "lte", "gt", "gte":
			n, ok := asInt(v)
			if !ok {
				return nil, &ConfigError{Key: key + "." + op, Expect: "整数优先级"}
			}
			return &PriorityPredicate{Op: op, Values: []int{n}}, nil
		case "in":
			ints, ok := asIntList(v)
			if !ok || len(ints) == 0 {
				return nil, &ConfigError{Key: key + ".in", Expect: "非空的整数列表，例如 [1, 2]"}
			}
			return &PriorityPredicate{Op: "in", Values: ints}, nil
		default:
			return nil, &ConfigError{Key: key + "." + op, Expect: "无法识别的比较键；支持：eq、in、lt、lte、gt、gte"}
		}
	}
	return nil, nil
}

// asFloat 兼容 YAML 把数字解成 int 或 float64 两种情况。
func asFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// asInt 把 YAML 整数解成 int（yaml.v3 对整数给 int，个别情况给 int64）。
func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	}
	return 0, false
}

// asIntList 把 YAML 整数序列解成 []int；任一项不是整数即失败。
func asIntList(v any) ([]int, bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]int, 0, len(list))
	for _, item := range list {
		n, ok := asInt(item)
		if !ok {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// LoadProjects 以用户层为基线，逐个加载 projects: 注册的项目配置层，同名键项目层覆盖用户层。
// 任一项目配置写错键，返回 *ConfigError 并指明错的键，拒绝启动（不静默降级）。
func LoadProjects(userPath string) ([]ProjectConfig, error) {
	base, err := Load(userPath, "")
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(base.Projects))
	for id := range base.Projects {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ProjectConfig, 0, len(ids))
	for _, id := range ids {
		pc, err := loadOneProject(base, id, base.Projects[id])
		if err != nil {
			return nil, err
		}
		out = append(out, pc)
	}
	return out, nil
}

// loadOneProject 在用户层基线上叠加一个项目配置层，产出该项目的有效配置。
// 项目配置路径可以是文件，也可以是一个仓库目录（此时读该仓库根的 museloop.yaml，
// 即「单仓库项目默认读该仓库的配置」）。
func loadOneProject(base *Config, id, path string) (ProjectConfig, error) {
	eff := cloneConfig(base)
	if err := applyFile(eff, resolveProjectFile(path)); err != nil {
		return ProjectConfig{}, err
	}
	name := strings.TrimSpace(eff.ProjectName)
	if name == "" {
		name = id
	}
	wsRoot := eff.ProjectWorkspaceRoot
	if wsRoot == "" {
		wsRoot = eff.Workspace.Root
	}
	return ProjectConfig{
		ID:                  id,
		Name:                name,
		Description:         eff.ProjectDescription,
		DefaultRepo:         eff.DefaultRepo,
		Workflow:            eff.Workflow,
		Budget:              eff.Budget,
		Gate:                eff.Gate,
		Retry:               eff.Retry,
		Roles:               rolesDirsFor(eff, resolveProjectFile(path)),
		MaxConcurrent:       eff.ProjectMaxConcurrent,
		MaxConcurrentAgents: eff.MaxConcurrentAgents,
		WorkspaceRoot:       wsRoot,
		Repos:               eff.Repos,
	}, nil
}

// rolesDirsFor 按「配置文件在哪，roles 就在它同级」推角色两层目录（ADR 0010）：
// 项目层取该项目仓库的 roles，个人层始终取用户层的 roles。
func rolesDirsFor(cfg *Config, projectFile string) RolesConfig {
	dirs := cfg.Roles
	dirs.RepoDir = filepath.Join(filepath.Dir(projectFile), "roles")
	return dirs
}

// resolveProjectFile 把项目配置路径归一成具体文件：传目录则指向其中的 museloop.yaml。
func resolveProjectFile(path string) string {
	if info, err := os.Stat(path); err == nil && info.IsDir() {
		return filepath.Join(path, "museloop.yaml")
	}
	return path
}

// cloneConfig 深拷贝一份配置，供每个项目在独立基线上叠加，互不污染。
func cloneConfig(c *Config) *Config {
	out := *c
	out.Repos = append([]repo.Spec(nil), c.Repos...)
	out.Gate.Commands = append([]string(nil), c.Gate.Commands...)
	out.Dispatch.ActiveStates = append([]string(nil), c.Dispatch.ActiveStates...)
	out.Dispatch.TerminalStates = append([]string(nil), c.Dispatch.TerminalStates...)
	out.Dispatch.Rules = cloneDispatchRules(c.Dispatch.Rules)
	out.MaxConcurrentAgentsByState = make(map[string]int, len(c.MaxConcurrentAgentsByState))
	for k, v := range c.MaxConcurrentAgentsByState {
		out.MaxConcurrentAgentsByState[k] = v
	}
	out.Projects = make(map[string]string, len(c.Projects))
	for k, v := range c.Projects {
		out.Projects[k] = v
	}
	return &out
}

// cloneDispatchRules 深拷贝规则集，供每个项目在独立基线上叠加，互不污染。
func cloneDispatchRules(in []DispatchRule) []DispatchRule {
	if in == nil {
		return nil
	}
	out := make([]DispatchRule, len(in))
	for i, r := range in {
		out[i] = r
		out[i].Match.Labels = append([]string(nil), r.Match.Labels...)
		out[i].Match.IssueType = append([]string(nil), r.Match.IssueType...)
		out[i].Match.Identifier = append([]string(nil), r.Match.Identifier...)
		out[i].Match.Assignee = append([]string(nil), r.Match.Assignee...)
		out[i].Match.Title = append([]string(nil), r.Match.Title...)
		if r.Match.Priority != nil {
			p := *r.Match.Priority
			p.Values = append([]int(nil), r.Match.Priority.Values...)
			out[i].Match.Priority = &p
		}
	}
	return out
}
