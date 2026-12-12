// 命令 musey 是 museloop 的命令行入口。
// 业务能力一律经 HTTP 调引擎（status 已如此），init/doctor/serve 是启动前的本地命令。
// 规格见 docs/规格-接口.md。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/musey168/museloop/internal/client"
	"github.com/musey168/museloop/internal/config"
	"github.com/musey168/museloop/internal/doctor"
	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/codex"
	"github.com/musey168/museloop/internal/pricing"
	"github.com/musey168/museloop/internal/repo"
	"github.com/musey168/museloop/internal/scheduler"
	"github.com/musey168/museloop/internal/server"
	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/tracker"
	"github.com/musey168/museloop/internal/tracker/github"
	"github.com/musey168/museloop/internal/tracker/gitlab"
	"github.com/musey168/museloop/internal/workspace"
)

// version 由发布流程注入。
var version = "dev"

// shutdownTimeout 是停机时等待 HTTP 与在飞派工收尾的上限；超时即收敛仍挂着的运行。
const shutdownTimeout = 30 * time.Second

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(1)
	}
	// `musey <命令> --help/-h`：只打印该命令用法后正常退出，绝不执行命令本身
	// （init 不再生成配置、dispatch 不再把 --help 当工单号去发请求）。
	if handledCommandHelp(os.Args[1:]) {
		return
	}
	switch os.Args[1] {
	case "version", "--version", "-v":
		runVersion(os.Args[2:])
	case "init":
		runInit(os.Args[2:])
	case "doctor":
		runDoctor(os.Args[2:])
	case "serve":
		runServe()
	case "status":
		runStatus(os.Args[2:])
	case "issue":
		runIssue(os.Args[2:])
	case "dispatch":
		runDispatch(os.Args[2:])
	case "project":
		runProject(os.Args[2:])
	case "run":
		runRun(os.Args[2:])
	case "inbox":
		runInbox(os.Args[2:])
	case "workspace":
		runWorkspace(os.Args[2:])
	case "role":
		runRole(os.Args[2:])
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "未知命令：%s\n", os.Args[1])
		usage()
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, `musey <命令>

可用命令：
  init     生成用户层与仓库层两份配置骨架
  doctor   体检：codex、git、配置、磁盘与内存
  serve    启动引擎（HTTP 只绑 127.0.0.1:7878）
  status   查看引擎状态（经 HTTP 调 GET /api/v1/health）
  issue    工单列表、详情、建票与认领（issue list / show / add / claim / release）
  dispatch 手动派一张票（musey dispatch <工单号> [--dry-run]），与自动派工同流程
  project  项目列表、详情与归档（project list / show / archive）
  run      运行历史：列表、详情与实时跟随（run list / show / watch）
  inbox    待确认收件箱：列出与答复（inbox list / approve / reject / rerun）
  workspace 工作区列表与清理（workspace list / clean，清前先跑 before_remove 钩子）
  role     角色列表与详情（role list / show）
  version  打印版本（可加 --json）`)
}

// handledCommandHelp 识别 `musey <命令> [子命令] --help/-h`：命中已知命令时打印其用法并返回 true，
// 由 main 正常返回（退出码 0），不执行命令本身（历史坑：--help 被当参数去连引擎）。
// 未知命令返回 false，交回原分支报错。
func handledCommandHelp(args []string) bool {
	if len(args) < 2 {
		return false
	}
	text, ok := commandUsage(args[0])
	if !ok {
		return false
	}
	help := false
	for _, a := range args[1:] {
		if a == "--help" || a == "-h" {
			help = true
			break
		}
	}
	if !help {
		return false
	}
	fmt.Print(text)
	return true
}

// commandUsage 返回各子命令的用法文本（--help 用）；未知命令返回 ok=false。
func commandUsage(cmd string) (string, bool) {
	switch cmd {
	case "init":
		return "用法：musey init [--json]\n生成用户层 ~/.museloop/config.yaml 与仓库层 museloop.yaml 两份配置骨架（已存在则跳过）。\n", true
	case "doctor":
		return "用法：musey doctor [--json]\n体检 codex、git、配置、磁盘与内存，失败项给出下一步。\n", true
	case "serve":
		return "用法：musey serve\n启动引擎（HTTP 只绑 127.0.0.1:7878）。\n", true
	case "status":
		return "用法：musey status [--addr host:port] [--json]\n经 HTTP 查看引擎健康状态。\n", true
	case "issue":
		return "用法：musey issue list [--status --source --repo --label --q --project] [--json] | " +
			"musey issue add \"<标题>\" [--json] | musey issue show|claim|release <工单号> [--json]\n", true
	case "dispatch":
		return "用法：musey dispatch <工单号> [--dry-run] [--json] [--addr host:port]\n与自动派工同流程；--dry-run 只输出计划，不产生副作用。\n", true
	case "project":
		return "用法：musey project list [--all] [--json] | musey project show <标识> [--json] | musey project archive <标识> [--json]\n", true
	case "run":
		return "用法：musey run list [--issue --status --limit] [--json] | musey run show <运行ID> [--json] | musey run watch <运行ID> [--json]\n" +
			"watch --json 逐行输出运行详情 JSON（与 GET /api/v1/runs/{运行ID} 同形）。\n", true
	case "inbox":
		return "用法：musey inbox list [--state pending|approved|rejected|rerun] [--json] | " +
			"musey inbox approve|reject <条目ID> [--note \"说明\"] [--json] | " +
			"musey inbox rerun <条目ID> --note \"补充上下文\" [--json]\n" +
			"待确认收件箱：列出需要人介入的票并答复（批准 / 驳回 / 补充上下文重跑），全局可加 --addr host:port。\n", true
	case "workspace":
		return "用法：musey workspace list [--json] | musey workspace clean [--json]\n", true
	case "role":
		return "用法：musey role list [--json] | musey role show <名字> [--json]\n经 HTTP 调 GET /api/v1/roles，列出仓库层与个人层角色（同名个人层覆盖仓库层），并标出角色来自哪一层。\n", true
	case "version":
		return "用法：musey version [--json]\n打印版本；--json 输出 {\"version\":\"...\"}。\n", true
	}
	return "", false
}

// runVersion 打印版本；--json 给脚本可解析的对象。纯本地命令，无对应接口。
func runVersion(args []string) {
	asJSON := false
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		default:
			failUsage(args, "未知参数："+a, "musey version [--json]")
		}
	}
	if asJSON {
		printJSON(struct {
			Version string `json:"version"`
		}{version})
		return
	}
	fmt.Println("musey", version)
}

func runInit(args []string) {
	asJSON := hasJSONFlag(args)
	cwd, _ := os.Getwd()
	results, err := config.WriteSkeletons(config.UserConfigPath(), config.RepoConfigPath(cwd))
	if err != nil {
		if asJSON {
			failJSON("init_failed", "musey init 失败："+err.Error(), "确认配置目录可写后重试 musey init")
		}
		fmt.Fprintln(os.Stderr, "musey init 失败："+err.Error())
		os.Exit(1)
	}
	if asJSON {
		printJSON(initResults(results))
		return
	}
	for _, r := range results {
		if r.Created {
			fmt.Printf("已生成：%s\n", r.Path)
		} else {
			fmt.Printf("已存在，跳过：%s\n", r.Path)
		}
	}
	fmt.Println("下一步：按注释填好待填项，再运行 musey doctor 体检。")
}

// initFileResult 是 init 的机器可读结果：哪份配置、是新建还是已存在。
type initFileResult struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
}

func initResults(results []config.FileResult) []initFileResult {
	out := make([]initFileResult, 0, len(results))
	for _, r := range results {
		out = append(out, initFileResult{Path: r.Path, Created: r.Created})
	}
	return out
}

// doctorCheckResult 是体检项的机器可读结果，等级用 ok/warn/fail 供脚本判断。
type doctorCheckResult struct {
	Name   string `json:"name"`
	Level  string `json:"level"`
	Detail string `json:"detail"`
	Next   string `json:"next,omitempty"`
}

func doctorLevel(l doctor.Level) string {
	switch l {
	case doctor.OK:
		return "ok"
	case doctor.Warn:
		return "warn"
	default:
		return "fail"
	}
}

func runDoctor(args []string) {
	asJSON := hasJSONFlag(args)
	cwd, _ := os.Getwd()
	checks := doctor.Run(config.UserConfigPath(), config.RepoConfigPath(cwd))
	hasFail := false
	results := make([]doctorCheckResult, 0, len(checks))
	for _, c := range checks {
		results = append(results, doctorCheckResult{Name: c.Name, Level: doctorLevel(c.Level), Detail: c.Detail, Next: c.Next})
		if c.Level == doctor.Fail {
			hasFail = true
		}
		if asJSON {
			continue
		}
		fmt.Printf("[%s] %s：%s\n", c.Level, c.Name, c.Detail)
		if c.Next != "" {
			fmt.Printf("        下一步：%s\n", c.Next)
		}
	}
	if asJSON {
		printJSON(results)
		if hasFail {
			os.Exit(1)
		}
		return
	}
	if hasFail {
		os.Exit(1)
	}
}

func runServe() {
	// 捕获 SIGINT/SIGTERM：收到即优雅停机，不再收新活，收尾在飞派工并把仍挂着的运行收敛为 stalled。
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cwd, _ := os.Getwd()
	cfg, err := config.Load(config.UserConfigPath(), config.RepoConfigPath(cwd))
	if err != nil {
		fmt.Fprintln(os.Stderr, "启动失败："+err.Error())
		fmt.Fprintln(os.Stderr, "下一步：运行 musey doctor 查看配置问题，或按对应配置文件注释修正该键。")
		os.Exit(1)
	}
	// 组合根：按配置 harness 选实现。P0 只有 codex；未知名字拒绝启动并列出可用值。
	drv, err := selectHarness(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "启动失败："+err.Error())
		os.Exit(1)
	}
	// 这里只校验 harness 配置；真正派工的 driver 由主循环按票用 CodexFactory 现造（每票私有 CODEX_HOME）。
	defer func() { _ = drv.Close(context.Background()) }()

	// 首次启动即建表并迁移；数据库路径默认在用户配置目录，可用 MUSELOOP_DB 覆盖。
	dbPath := os.Getenv("MUSELOOP_DB")
	if dbPath == "" {
		dbPath = store.DefaultPath()
	}
	st, err := store.Open(context.Background(), dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "打开状态库失败："+err.Error())
		fmt.Fprintln(os.Stderr, "下一步：确认数据库路径可写，或用 MUSELOOP_DB 指定其它路径。")
		os.Exit(1)
	}
	defer st.Close()
	if err := st.Migrate(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, "数据库迁移失败："+err.Error())
		os.Exit(1)
	}
	ver, _ := st.CurrentVersion(context.Background())
	fmt.Printf("状态库：%s（迁移版本 %d，WAL 已启用）\n", st.Path(), ver)

	registerProjects(context.Background(), st)

	// 启动对账（生产审计 P2）：把上次进程遗留的 running 运行收敛为 stalled，避免崩溃/重启后永久 running。
	// 判活看租约持有人进程号：死进程/无租约的遗留一律收敛，当前进程刚建的在跑记录（活租约）不动。
	if stalled, rerr := st.ReconcileInterruptedRuns(ctx, store.OrphanRunOptions{LiveLease: liveLeaseOnHost()}); rerr != nil {
		fmt.Fprintf(os.Stderr, "提示：启动对账失败（不影响启动）：%v\n", rerr)
	} else if len(stalled) > 0 {
		fmt.Printf("启动对账：%d 条上次遗留的运行标记为 stalled（原因：%s）\n", len(stalled), store.RunInterruptEngineRestart)
	}

	// 产物快照保留 90 天（run 历史永久，别混）：启动即清一次旧快照，失败只记日志、不阻断启动。
	if n, err := st.DeleteArtifactsBefore(context.Background(), time.Now().Add(-store.ArtifactRetention)); err != nil {
		fmt.Fprintf(os.Stderr, "提示：清理过期产物快照失败（不影响启动）：%v\n", err)
	} else if n > 0 {
		fmt.Printf("已清理过期产物快照 %d 条（保留 %d 天）\n", n, int(store.ArtifactRetention.Hours()/24))
	}

	engine := server.NewEngine(version)
	engine.SetStore(st)
	// 角色两层目录（ADR 0010）：GET /api/v1/roles 用仓库层 <仓库>/roles 与个人层 ~/.museloop/roles。
	engine.SetRoleDirs(cfg.Roles.RepoDir, cfg.Roles.PersonalDir)
	// 成本刹车：真实账本 + 配置阈值（全局 + 各项目预算 + 单票 Extra），供派工准入与状态接口共用。
	brake := buildBrake(cfg, st)
	price := loadPricingTable()
	engine.SetCostBrake(brake)
	// 工作区清理：独立于派工，按配置的工作区根与钩子注入，HTTP 清理接口照常可用。
	engine.SetWorkspaceCleaner(func(ctx context.Context) (workspace.CleanReport, error) {
		return workspace.Clean(ctx, st, cfg.Workspace.Root, hooksFromConfig(cfg.Hooks))
	})

	// 手动派工与自动主循环共用同一个准入器，自动+手动合计不突破全局/主机/状态/资源阈值。
	limiter := newDispatchLimiter(cfg)
	// 自动派工主循环（#84）：配置齐全就起真循环，否则降级为仅心跳 + 过期回收（HTTP 照常可用）。
	started, loopDone, err := startDispatchLoop(ctx, cfg, st, engine, brake, price, limiter)
	if err != nil {
		fmt.Fprintln(os.Stderr, "启动自动派工主循环失败："+err.Error())
		os.Exit(1)
	}
	if !started {
		go server.TickEvery(engine, tickInterval())
	}
	// 手动派工（#79）：独立于自动循环，只要配置了 repos 就能派/演练；缺凭据只影响真跑。
	if err := wireManualDispatcher(cfg, st, engine, brake, price, limiter); err != nil {
		fmt.Fprintln(os.Stderr, "提示：手动派工未启用（"+err.Error()+"）；musey dispatch 将返回不可用。")
	}

	ln, err := net.Listen("tcp", server.ListenAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "监听 %s 失败：%v\n下一步：确认 7878 端口未被占用。\n", server.ListenAddr, err)
		os.Exit(1)
	}
	srv := &http.Server{Handler: engine.Handler()}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()
	fmt.Printf("musey 引擎已启动：监听 %s（只绑回环地址），健康探针 GET /api/v1/health\n", server.ListenAddr)

	fatal := false
	select {
	case <-ctx.Done():
		fmt.Println("收到停机信号，开始优雅停机…")
	case err := <-serveErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Fprintln(os.Stderr, "服务异常退出："+err.Error())
			fatal = true
		}
	}

	// 先停 HTTP（不再接手动派工等新请求），再等主循环把在飞派工收尾（有上限）。
	shCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shCtx); err != nil {
		fmt.Fprintf(os.Stderr, "提示：HTTP 优雅关闭超时：%v\n", err)
	}
	if loopDone != nil {
		select {
		case <-loopDone:
		case <-time.After(shutdownTimeout):
			fmt.Fprintln(os.Stderr, "提示：主循环停机超时，仍有派工在飞")
		}
	}
	// 兜底：把仍在 running 的运行收敛为 stalled（引擎停机），避免崩溃/重启后永久 running。
	if stalled, serr := st.StallRunningRuns(context.Background(), store.RunInterruptEngineShutdown); serr != nil {
		fmt.Fprintf(os.Stderr, "停机收尾标记运行失败：%v\n", serr)
	} else if len(stalled) > 0 {
		fmt.Printf("停机收尾：%d 条在跑运行标记为 stalled（原因：%s）\n", len(stalled), store.RunInterruptEngineShutdown)
	}
	fmt.Println("musey 引擎已停止。")
	if fatal {
		os.Exit(1)
	}
}

// availableHarnesses 是组合根当前注册的 harness 实现；P0 只有 codex（ADR 0021）。
var availableHarnesses = []string{"codex"}

// selectHarness 按配置选择 harness 实现。未知名字拒绝启动，并列出可用值。
func selectHarness(cfg *config.Config) (harness.Driver, error) {
	switch cfg.Harness {
	case "codex":
		return codex.New(codex.Options{Path: cfg.Codex.Path}), nil
	default:
		return nil, fmt.Errorf("未知 harness %q；可用：%s", cfg.Harness, strings.Join(availableHarnesses, "、"))
	}
}

// tickInterval 读主循环每跳间隔：默认 30 秒，可用 MUSELOOP_TICK_INTERVAL 覆盖（如 10s、1m）。
func tickInterval() time.Duration {
	if v := strings.TrimSpace(os.Getenv("MUSELOOP_TICK_INTERVAL")); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
		fmt.Fprintf(os.Stderr, "MUSELOOP_TICK_INTERVAL=%q 不是合法时长（如 10s），改用默认 %s\n", v, scheduler.DefaultTickInterval)
	}
	return scheduler.DefaultTickInterval
}

// holderPID 从认领持有人里解析进程号：`engine:<pid>`、`cli:<pid>` 这类带 pid 的返回可解析，
// 其它（如 test/manual）返回 ok=false，交给调用方退化为按租约是否过期判活。
func holderPID(holder string) (int, bool) {
	i := strings.LastIndexByte(holder, ':')
	if i < 0 || i == len(holder)-1 {
		return 0, false
	}
	pid, err := strconv.Atoi(holder[i+1:])
	if err != nil || pid <= 0 {
		return 0, false
	}
	return pid, true
}

// processAlive 判断某进程号是否仍存活：发 0 号信号探活，EPERM 表示进程存在但无权限（仍算活）。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

// liveLeaseOnHost 是启动对账的租约判活：带 pid 的持有人按进程探活（与租约是否过期无关，
// 崩溃后租约可能还没到期但进程已死）；无 pid 的持有人按租约是否过期判活。
func liveLeaseOnHost() func(holder string, expiresAt time.Time) bool {
	return func(holder string, expiresAt time.Time) bool {
		holder = strings.TrimSpace(holder)
		if holder == "" {
			return false
		}
		if pid, ok := holderPID(holder); ok {
			return processAlive(pid)
		}
		return expiresAt.After(time.Now())
	}
}

// newDispatchLimiter 按配置造唯一的派工准入器，手动与自动共用。
func newDispatchLimiter(cfg *config.Config) *scheduler.Limiter {
	return scheduler.NewLimiter(scheduler.LimiterConfig{
		GlobalMax:   cfg.MaxConcurrentAgents,
		PerHostMax:  cfg.MaxConcurrentAgentsPerHost,
		PerStateMax: cfg.MaxConcurrentAgentsByState,
		ResourceOK: scheduler.NewHostResourceProbe(scheduler.ResourceThresholds{
			SwapLimitGB:   cfg.Resources.SwapLimitGB,
			MinMemFreePct: cfg.Resources.MinMemFreePct,
		}),
	})
}

// startDispatchLoop 起自动派工主循环（#84）：同步 → 认领 → 派工 → 回收。
// 缺模型凭据或节点 checkout 时返回 started=false，由调用方降级为仅心跳（不派工也不退出）。
// 起成功后返回的 done 在主循环收尾退出时关闭，供 serve 在停机时等待在飞派工收完（有上限）。
func startDispatchLoop(ctx context.Context, cfg *config.Config, st *store.Store, engine *server.Engine, brake *scheduler.CostBrake, price *pricing.Table, limiter *scheduler.Limiter) (bool, <-chan struct{}, error) {
	provider, env, ok := codexProviderFromEnv()
	if !ok {
		fmt.Fprintln(os.Stderr, "提示：未设置 MINIMAX_API_KEY，自动派工未启用（仅心跳与过期回收）。设好凭据后重启即自动开工。")
		return false, nil, nil
	}
	loc, err := repo.Load(context.Background(), cfg.Repos, nil)
	if err != nil {
		return false, nil, fmt.Errorf("加载节点 checkout 失败：%w", err)
	}
	if len(loc.Checkouts()) == 0 {
		fmt.Fprintln(os.Stderr, "提示：配置里没有节点 checkout（repos），自动派工未启用。在 museloop.yaml 里声明 repos 后再重启。")
		return false, nil, nil
	}
	cwd, _ := os.Getwd()
	interval := tickInterval()
	githubRepos := githubReposForLoop(context.Background(), st, loc)
	gitlabRepos := gitlabReposForLoop(context.Background(), st, loc, cfg.GitLab)
	repoWriters, writers := buildWritebackTargets(githubRepos)
	glRepoWriters, glWriters := buildGitLabWritebackTargets(gitlabRepos)
	mergeWriterMaps(repoWriters, glRepoWriters)
	mergeWriterMaps(writers, glWriters)
	loop, err := scheduler.NewLoop(scheduler.LoopConfig{
		RunOne: scheduler.RunOneConfig{
			Store:          st,
			Locator:        loc,
			TasksDir:       filepath.Join(cwd, "tasks"),
			WorkspaceRoot:  cfg.Workspace.Root,
			Hooks:          hooksFromConfig(cfg.Hooks),
			Provider:       provider,
			Holder:         "engine:" + strconv.Itoa(os.Getpid()),
			LeaseTTL:       store.DefaultLeaseTTL,
			Limiter:        limiter,
			NewDriver:      scheduler.CodexFactory(cfg.Codex.Path, env, nil, st),
			Pricing:        price,
			Brake:          brake,
			Writers:        writers,
			RepoWriters:    repoWriters,
			GateCommands:   cfg.Gate.Commands,
			GateRole:       cfg.Gate.Role,
			GateRetryLimit: cfg.Gate.RetryLimit,
			Roles:          cfg.Roles,
			Filter: scheduler.FilterConfig{
				ActiveStates:   cfg.Dispatch.ActiveStates,
				TerminalStates: cfg.Dispatch.TerminalStates,
				QueryFilter:    cfg.Dispatch.QueryFilter,
				Rules:          cfg.Dispatch.Rules,
			},
		},
		GitHubRepos: githubRepos,
		GitLabRepos: gitlabRepos,
		Interval:    interval,
		OnTick:      engine.MarkTick,
		// 停机时等待在飞派工收尾的上限，与 serve 的 HTTP 关闭上限一致。
		ShutdownTimeout: shutdownTimeout,
	})
	if err != nil {
		return false, nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		loop.Run(ctx)
	}()
	fmt.Printf("自动派工主循环已启动：每 %s 一跳\n", interval)
	return true, done, nil
}

// githubReposForLoop 推导主循环要同步的 GitHub 源（#84）：owner/repo 既从已注册项目的
// default_repo / project_repos 推导，也从节点 checkout 的 git remote 推导（覆盖单仓库、
// 未登记项目的情形），只取 github.com 的仓库。同一 owner/repo 只同步一次，优先带项目归属的那条。
func githubReposForLoop(ctx context.Context, st *store.Store, loc *repo.Locator) []scheduler.GitHubRepo {
	var out []scheduler.GitHubRepo
	seen := map[string]bool{}
	add := func(owner, name, projectID string) {
		key := owner + "/" + name
		if seen[key] {
			return
		}
		seen[key] = true
		out = append(out, scheduler.GitHubRepo{Owner: owner, Repo: name, ProjectID: projectID})
	}

	// 先按项目登记（能带上项目归属），再按节点 checkout 的 remote 兜底。
	projects, err := st.ListActiveProjects(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "提示：读取项目失败，GitHub 同步未启用：%v\n", err)
	}
	for _, p := range projects {
		urls := []string{}
		if strings.TrimSpace(p.DefaultRepoURL) != "" {
			urls = append(urls, p.DefaultRepoURL)
		}
		if _, repos, gerr := st.GetProject(ctx, p.ID); gerr == nil {
			for _, r := range repos {
				urls = append(urls, r.RepoURL)
			}
		}
		for _, u := range urls {
			owner, name, ok := parseGitHubRepo(u)
			if !ok {
				continue
			}
			add(owner, name, p.ID)
		}
	}
	if loc != nil {
		for _, co := range loc.Checkouts() {
			pid, _ := loc.ProjectFor(co.Path)
			for _, remote := range co.Remotes {
				owner, name, ok := parseGitHubRepo(remote)
				if !ok {
					continue
				}
				add(owner, name, pid)
			}
		}
	}
	return out
}

// buildWritebackTargets 按 GitHub 源建写回目标（#81）：每个源一个 github 适配器（同时实现 Source+Writer），
// 以归一化仓库键（github.com/owner/repo）索引进 RepoWriters；只有一个 GitHub 源时再填 Writers["github"]
// 作单源兜底。多源时不用首个源冒充兜底，否则会把别的仓库的票写错平台。
func buildWritebackTargets(repos []scheduler.GitHubRepo) (repoWriters, writers map[string]tracker.Writer) {
	repoWriters = make(map[string]tracker.Writer, len(repos))
	writers = map[string]tracker.Writer{}
	for _, r := range repos {
		a, err := github.NewAdapter(github.Config{
			Owner: r.Owner, Repo: r.Repo, BaseURL: r.BaseURL, HTTP: r.HTTP, Token: r.Token,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "提示：为 GitHub 源 %s/%s 建写回适配器失败（该源不写回）：%v\n", r.Owner, r.Repo, err)
			continue
		}
		repoWriters[repo.NormalizeRemote("https://github.com/"+r.Owner+"/"+r.Repo)] = a
		if len(repos) == 1 {
			writers["github"] = a
		}
	}
	return repoWriters, writers
}

// parseGitHubRepo 从归一化仓库地址（github.com/owner/repo）解析 owner/repo；非 github.com 返回 ok=false。
func parseGitHubRepo(repoURL string) (owner, name string, ok bool) {
	norm := repo.NormalizeRemote(repoURL)
	const host = "github.com/"
	if !strings.HasPrefix(norm, host) {
		return "", "", false
	}
	parts := strings.SplitN(strings.TrimPrefix(norm, host), "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// gitlabReposForLoop 推导主循环要同步的 GitLab 源（#82）：项目 default_repo / project_repos
// 与节点 checkout 的 remote 都算，只有非 github.com 且明确是 GitLab 的远端才收：
// 主机与 gitlab.url 精确一致（或公共主机白名单，如 gitlab.com）；gitlab.project 再补充一个显式项目。
// 同一 host:port/project 只同步一次，优先保留带项目归属的那条。
//
// 安全（#82 A5/A6）：token 只挂到 host 与配置 gitlab.url host 精确一致的源；其余派生源保持匿名，
// 避免把一份站点令牌发给别的 host。TokenHost 也随仓库下传，供适配器对隐式令牌做同样的 host 门禁。
func gitlabReposForLoop(ctx context.Context, st *store.Store, loc *repo.Locator, cfg config.GitLabConfig) []scheduler.GitLabRepo {
	var out []scheduler.GitLabRepo
	seen := map[string]int{}
	token := gitlabTokenFromEnv(cfg.TokenEnv)
	siteHost, _ := gitlabSite(cfg.URL)

	addRepo := func(r scheduler.GitLabRepo, projectID string) {
		r.Project = strings.Trim(strings.TrimSpace(r.Project), "/")
		r.BaseURL = strings.TrimRight(strings.TrimSpace(r.BaseURL), "/")
		if r.BaseURL == "" {
			r.BaseURL = "https://gitlab.com"
		}
		if r.Project == "" {
			return
		}
		r.TokenHost = siteHost
		// 仅当该源的实际站点 host 与配置 host 精确一致时才发 token，跨 host 一律匿名。
		if repoHost, _ := gitlabSite(r.BaseURL); strings.EqualFold(repoHost, siteHost) {
			r.Token = token
		}
		key := repo.NormalizeRemoteKeepPort(scheduler.GitLabRepoURL(r))
		if i, ok := seen[key]; ok {
			if out[i].ProjectID == "" && projectID != "" {
				out[i].ProjectID = projectID
			}
			return
		}
		r.ProjectID = projectID
		seen[key] = len(out)
		out = append(out, r)
	}
	addRemote := func(raw, projectID string) {
		r, ok := gitlabSourceFromRemote(raw, cfg)
		if !ok {
			return
		}
		addRepo(r, projectID)
	}

	// 先按项目登记（能带上项目归属），再按节点 checkout 的 remote 兜底。
	projects, err := st.ListActiveProjects(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "提示：读取项目失败，GitLab 同步未启用：%v\n", err)
	}
	for _, p := range projects {
		urls := []string{}
		if strings.TrimSpace(p.DefaultRepoURL) != "" {
			urls = append(urls, p.DefaultRepoURL)
		}
		if _, repos, gerr := st.GetProject(ctx, p.ID); gerr == nil {
			for _, r := range repos {
				urls = append(urls, r.RepoURL)
			}
		}
		for _, u := range urls {
			addRemote(u, p.ID)
		}
	}
	if loc != nil {
		for _, co := range loc.Checkouts() {
			pid, _ := loc.ProjectFor(co.Path)
			for _, remote := range co.Remotes {
				addRemote(remote, pid)
			}
		}
	}
	// 配置里显式指定的项目：补充没有项目登记 / 节点 checkout 的 GitLab 源。
	if project := strings.TrimSpace(cfg.Project); project != "" {
		base := strings.TrimSpace(cfg.URL)
		if base == "" {
			base = "https://gitlab.com"
		}
		addRepo(scheduler.GitLabRepo{Project: project, BaseURL: base}, "")
	}
	return out
}

// gitlabPublicHosts 是默认可匿名识别的公共 GitLab 主机白名单（配置站点之外也收，但绝不发站点 token）。
var gitlabPublicHosts = map[string]bool{"gitlab.com": true}

// gitlabSourceFromRemote 判断一个仓库远端是否是 GitLab 源并拆成适配器配置。
// 只收非 github.com、且 host 与 gitlab.url 主机精确一致（或公共主机白名单）的远端，
// 避免把 example.com/o/r 这类普通远端误当 GitLab，也避免用 host 含 "gitlab" 子串这种易误判的口径。
// 子路径部署（gitlab.url=https://h/gitlab）时先剥掉站点子路径，得到真正的项目路径。
func gitlabSourceFromRemote(raw string, cfg config.GitLabConfig) (scheduler.GitLabRepo, bool) {
	host, projectPath, scheme, ok := parseGitLabRemote(raw)
	if !ok || strings.EqualFold(host, "github.com") {
		return scheduler.GitLabRepo{}, false
	}
	siteHost, siteBase := gitlabSite(cfg.URL)
	isSite := strings.EqualFold(host, siteHost)
	if !isSite && !gitlabPublicHosts[strings.ToLower(host)] {
		return scheduler.GitLabRepo{}, false
	}
	base := siteBase
	project := projectPath
	if isSite {
		// 剥掉站点子路径后再当 project，避免 /gitlab 重复导致读错项目。
		project = gitlab.ProjectFromRemotePath(cfg.URL, projectPath)
	} else {
		base = scheme + "://" + host
	}
	if !validProjectPath(project) {
		return scheduler.GitLabRepo{}, false
	}
	return scheduler.GitLabRepo{Project: project, BaseURL: base}, true
}

// parseGitLabRemote 把仓库远端拆成 host / 项目路径 / 协议：
// 支持 https、ssh、scp（git@host:path）以及归一化后的 host/path。
func parseGitLabRemote(raw string) (host, projectPath, scheme string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", "", false
	}
	switch {
	case strings.Contains(s, "://"):
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", "", "", false
		}
		host = u.Hostname()
		// 只有 HTTP(S) 远端的端口是站点端口；ssh:// 的端口是 SSH 端口，不能拿来拼 API 地址。
		if p := u.Port(); p != "" && (strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https")) {
			host += ":" + p
		}
		scheme = strings.ToLower(u.Scheme)
		if scheme != "http" {
			scheme = "https"
		}
		projectPath = strings.Trim(u.Path, "/")
	case strings.Contains(s, "@") && strings.Contains(s, ":"):
		at := strings.Index(s, "@")
		rest := s[at+1:]
		colon := strings.Index(rest, ":")
		if colon <= 0 {
			return "", "", "", false
		}
		host = rest[:colon]
		projectPath = rest[colon+1:]
		scheme = "https"
	default:
		slash := strings.Index(s, "/")
		if slash <= 0 {
			return "", "", "", false
		}
		host = s[:slash]
		projectPath = s[slash+1:]
		scheme = "https"
	}
	projectPath = strings.Trim(strings.TrimSuffix(strings.Trim(projectPath, "/"), ".git"), "/")
	if host == "" || projectPath == "" {
		return "", "", "", false
	}
	return host, projectPath, scheme, true
}

// validProjectPath 要求至少 namespace/project 两段；单个仓库名不是 GitLab 项目路径。
func validProjectPath(p string) bool {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// gitlabSite 返回配置的 GitLab 站点主机（含端口）与归一化根地址；缺省为 gitlab.com。
func gitlabSite(raw string) (host, base string) {
	base = strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		base = "https://gitlab.com"
	}
	if !strings.Contains(base, "://") {
		base = "https://" + base
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "gitlab.com", "https://gitlab.com"
	}
	return u.Host, base
}

// gitlabTokenFromEnv 按配置的环境变量名取令牌；未配置时返回空，交给适配器按
// GITLAB_TOKEN / GL_TOKEN / glab 的默认顺序解析。
func gitlabTokenFromEnv(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	return strings.TrimSpace(os.Getenv(name))
}

// buildGitLabWritebackTargets 为每个 GitLab 源建一个适配器（同时实现 Source+Writer），
// 以保留 host:port 的归一仓库键（host:port/path）索引进 RepoWriters；只有一个 GitLab 源时再填
// Writers["gitlab"] 作单源兜底。多源时不用首个源冒充兜底，否则会把别的项目写错。
// 保留端口（NormalizeRemoteKeepPort）避免同 host 不同端口的自建实例在 RepoWriters 撞键、写回错实例。
func buildGitLabWritebackTargets(repos []scheduler.GitLabRepo) (repoWriters, writers map[string]tracker.Writer) {
	repoWriters = make(map[string]tracker.Writer, len(repos))
	writers = map[string]tracker.Writer{}
	for _, r := range repos {
		a, err := gitlab.NewAdapter(gitlab.Config{
			Project: r.Project, BaseURL: r.BaseURL, HTTP: r.HTTP, Token: r.Token,
			TokenHost: r.TokenHost, MaxPages: r.MaxPages,
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "提示：为 GitLab 源 %s 建写回适配器失败（该源不写回）：%v\n",
				scheduler.GitLabRepoURL(r), err)
			continue
		}
		repoWriters[repo.NormalizeRemoteKeepPort(scheduler.GitLabRepoURL(r))] = a
		if len(repos) == 1 {
			writers["gitlab"] = a
		}
	}
	return repoWriters, writers
}

// mergeWriterMaps 把 GitLab 的写回器合并进 GitHub 的同名映射；两平台按来源键区分，不会互相覆盖。
func mergeWriterMaps(dst, src map[string]tracker.Writer) {
	for k, v := range src {
		dst[k] = v
	}
}

// codexProviderFromEnv 从环境变量组装私有 CODEX_HOME 的模型提供方；缺密钥时 ok=false。
// 凭据只走环境变量，不落库、不写日志（ADR 0012）。
func codexProviderFromEnv() (workspace.CodexProvider, []string, bool) {
	key := strings.TrimSpace(os.Getenv("MINIMAX_API_KEY"))
	if key == "" {
		return workspace.CodexProvider{}, nil, false
	}
	value := func(k, def string) string {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
		return def
	}
	provider := workspace.CodexProvider{
		Name:    "minimax",
		BaseURL: value("MINIMAX_BASE_URL", "https://api.minimaxi.com/v1"),
		Model:   value("MINIMAX_MODEL", "MiniMax-M2.7-highspeed"),
		WireAPI: value("MINIMAX_WIRE_API", "responses"),
		EnvKey:  "MINIMAX_API_KEY",
	}
	return provider, []string{"MINIMAX_API_KEY=" + key}, true
}

// hooksFromConfig 把配置里的四钩子脚本转成工作区钩子参数（含超时）。
func hooksFromConfig(h config.HooksConfig) workspace.Hooks {
	return workspace.Hooks{
		AfterCreate:  h.AfterCreate,
		BeforeRun:    h.BeforeRun,
		AfterRun:     h.AfterRun,
		BeforeRemove: h.BeforeRemove,
		Timeout:      time.Duration(h.TimeoutMS) * time.Millisecond,
	}
}

// buildBrake 用全局预算配置造成本刹车判定器（项目预算在判定时从项目记录读取）。
func buildBrake(cfg *config.Config, st *store.Store) *scheduler.CostBrake {
	g := cfg.GlobalBudget
	return scheduler.NewCostBrake(st, scheduler.BudgetLimits{
		DailyUSD: g.DailyUSD, WeeklyUSD: g.WeeklyUSD, MonthlyUSD: g.MonthlyUSD,
		DailyTokens: g.DailyTokens, WeeklyTokens: g.WeeklyTokens, MonthlyTokens: g.MonthlyTokens,
		WarnPercent: g.WarnPercent,
	})
}

// loadPricingTable 读仓库内 pricing/models.json；缺失或空表只让「回合成本不落账」，不阻断启动。
func loadPricingTable() *pricing.Table {
	cwd, _ := os.Getwd()
	path := filepath.Join(cwd, "pricing", "models.json")
	t, err := pricing.Load(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "提示：价格表加载失败，回合成本不落账（成本刹车看不到花费）：%v\n", err)
		return nil
	}
	return t
}

// wireManualDispatcher 把 scheduler.Dispatch 接到 HTTP 派工接口（manual 模式）。
// 只依赖 repos 配置即可支撑 dry-run（不碰模型）；真派工还需 MINIMAX_API_KEY 才能起 codex。
// 无 repos 或无 checkout 时返回错误，由调用方降级为「派工不可用」，不影响引擎其余接口。
func wireManualDispatcher(cfg *config.Config, st *store.Store, engine *server.Engine, brake *scheduler.CostBrake, price *pricing.Table, limiter *scheduler.Limiter) error {
	loc, err := repo.Load(context.Background(), cfg.Repos, nil)
	if err != nil {
		return fmt.Errorf("加载节点 checkout 失败：%w", err)
	}
	if len(loc.Checkouts()) == 0 {
		return fmt.Errorf("配置里没有节点 checkout（repos），无法定位仓库")
	}
	provider, env, _ := codexProviderFromEnv()
	if provider.Model == "" {
		// 缺凭据时真跑起不来，但 dry-run 仍需展示默认模型：用与自动循环一致的默认值。
		provider = workspace.CodexProvider{
			Name: "minimax", BaseURL: "https://api.minimaxi.com/v1",
			Model: "MiniMax-M2.7-highspeed", WireAPI: "responses", EnvKey: "MINIMAX_API_KEY",
		}
	}
	cwd, _ := os.Getwd()
	githubRepos := githubReposForLoop(context.Background(), st, loc)
	gitlabRepos := gitlabReposForLoop(context.Background(), st, loc, cfg.GitLab)
	repoWriters, writers := buildWritebackTargets(githubRepos)
	glRepoWriters, glWriters := buildGitLabWritebackTargets(gitlabRepos)
	mergeWriterMaps(repoWriters, glRepoWriters)
	mergeWriterMaps(writers, glWriters)
	rc := scheduler.RunOneConfig{
		Store:          st,
		Locator:        loc,
		TasksDir:       filepath.Join(cwd, "tasks"),
		WorkspaceRoot:  cfg.Workspace.Root,
		Hooks:          hooksFromConfig(cfg.Hooks),
		Provider:       provider,
		Holder:         "cli-dispatch:" + strconv.Itoa(os.Getpid()),
		LeaseTTL:       store.DefaultLeaseTTL,
		Limiter:        limiter,
		NewDriver:      scheduler.CodexFactory(cfg.Codex.Path, env, nil, st),
		Pricing:        price,
		Brake:          brake,
		Writers:        writers,
		RepoWriters:    repoWriters,
		GateCommands:   cfg.Gate.Commands,
		GateRole:       cfg.Gate.Role,
		GateRetryLimit: cfg.Gate.RetryLimit,
		Roles:          cfg.Roles,
		Filter: scheduler.FilterConfig{
			ActiveStates:   cfg.Dispatch.ActiveStates,
			TerminalStates: cfg.Dispatch.TerminalStates,
			QueryFilter:    cfg.Dispatch.QueryFilter,
			Rules:          cfg.Dispatch.Rules,
		},
	}
	engine.SetDispatcher(func(ctx context.Context, issueID string, dryRun bool) (scheduler.DispatchReport, error) {
		return scheduler.Dispatch(ctx, rc, scheduler.DispatchOptions{
			Mode: scheduler.DispatchManual, IssueID: issueID, DryRun: dryRun,
		})
	})
	return nil
}

// runStatus 经 HTTP 读取引擎健康状态，是命令行走接口的最小示例。
// 支持 --addr host:port 覆盖地址，默认与引擎监听地址一致。
func runStatus(args []string) {
	addr := server.ListenAddr
	asJSON := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		default:
			failUsage(args, "未知参数："+args[i], "musey status [--addr host:port] [--json]")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	h, err := client.New(addr).Health(ctx)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(h)
		return
	}
	fmt.Printf("引擎状态：%s\n版本：%s\n最后心跳：%s\n", h.Status, h.Version, h.LastTick.Format(time.RFC3339))
}

// runIssue 分派 issue 子命令：list / show / claim / release。
func runIssue(args []string) {
	if len(args) == 0 {
		failUsage(args, "缺少 issue 子命令",
			"musey issue list | add \"<标题>\" | show|claim|release <工单号>（可加 --json）")
	}
	switch args[0] {
	case "list":
		runIssueList(args[1:])
	case "add":
		runIssueAdd(args[1:])
	case "show":
		runIssueShow(args[1:])
	case "claim":
		runIssueClaim(args[1:])
	case "release":
		runIssueRelease(args[1:])
	default:
		failUsage(args, "未知子命令：musey issue "+args[0],
			"可用 list / add / show / claim / release，如 musey issue list --json")
	}
}

// runIssueList 经 HTTP 读取工单列表，支持过滤与 --json。
func runIssueList(args []string) {
	addr := server.ListenAddr
	asJSON := false
	q := url.Values{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		case "--status", "--source", "--repo", "--label", "--q", "--project":
			key := strings.TrimPrefix(args[i], "--")
			if i+1 < len(args) {
				q.Set(key, args[i+1])
				i++
			}
		case "--keyword":
			if i+1 < len(args) {
				q.Set("q", args[i+1])
				i++
			}
		default:
			failUsage(args, "未知参数："+args[i],
				"musey issue list [--status --source --repo --label --q --project] [--json]")
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	issues, err := client.New(addr).ListIssues(ctx, q)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(issues)
		return
	}
	if len(issues) == 0 {
		fmt.Println("没有符合条件的工单")
		return
	}
	for _, it := range issues {
		fmt.Printf("%s\t%s\t%s\t%s\n", it.ID, it.Status, it.Source, it.Title)
	}
}

// runIssueAdd 在内建需求板建一张票：musey issue add "<标题>"。
func runIssueAdd(args []string) {
	addr := server.ListenAddr
	asJSON := false
	var parts []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		default:
			parts = append(parts, args[i])
		}
	}
	title := strings.Join(parts, " ")
	if len(parts) == 0 {
		failUsage(args, "建票缺少标题", "musey issue add \"<标题>\" [--json]")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := client.New(addr).CreateIssue(ctx, title, "")
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		outputIssueDetail(d, true)
		return
	}
	fmt.Printf("已建票：%s（来源 %s，状态 %s，标题 %s）\n", d.ID, d.Source, d.Status, d.Title)
}

// parseIssueTarget 解析「[--addr host:port] [--json] <工单号>」这类参数，show/claim/release 共用。
func parseIssueTarget(args []string, usageText string) (addr string, asJSON bool, id string) {
	addr = server.ListenAddr
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		default:
			if id == "" {
				id = args[i]
			} else {
				failUsage(args, "多余参数："+args[i], usageText)
			}
		}
	}
	if id == "" {
		failUsage(args, "缺少目标标识", usageText)
	}
	return addr, asJSON, id
}

// runIssueShow 经 HTTP 读取单张工单详情。
func runIssueShow(args []string) {
	addr, asJSON, id := parseIssueTarget(args, "musey issue show <工单号> [--json]")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := client.New(addr).GetIssue(ctx, id)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	outputIssueDetail(d, asJSON)
}

// runIssueClaim 经 HTTP 手动认领一张票，holder 记为 cli:<pid>，防止自动派工抢走。
func runIssueClaim(args []string) {
	addr, asJSON, id := parseIssueTarget(args, "musey issue claim <工单号> [--json]")
	holder := "cli:" + strconv.Itoa(os.Getpid())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := client.New(addr).ClaimIssue(ctx, id, holder)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if !asJSON {
		fmt.Printf("已认领：%s（持有人 %s，第 %d 次尝试）\n", d.ID, d.ClaimedBy, d.Attempt)
	}
	outputIssueDetail(d, asJSON)
}

// runIssueRelease 经 HTTP 释放一张票的认领，票回到 todo。
func runIssueRelease(args []string) {
	addr, asJSON, id := parseIssueTarget(args, "musey issue release <工单号> [--json]")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := client.New(addr).ReleaseIssue(ctx, id)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if !asJSON {
		fmt.Printf("已释放：%s（状态回到 %s）\n", d.ID, d.Status)
	}
	outputIssueDetail(d, asJSON)
}

// outputIssueDetail 打印工单详情；asJSON 时输出原始 JSON，否则输出中文可读版。
func outputIssueDetail(d client.IssueDetail, asJSON bool) {
	if asJSON {
		printJSON(d)
		return
	}
	project := "待分配"
	if d.ProjectID != nil {
		project = *d.ProjectID
	}
	fmt.Printf("工单：%s\n来源：%s\n状态：%s\n交付类型：%s\n项目：%s\n仓库：%s\n标题：%s\n"+
		"认领人：%s\n尝试次数：%d\n运行次数：%d\n花费：$%.4f / ¥%.4f\n平台链接：%s\n",
		d.ID, d.Source, d.Status, d.WorkType, project, d.RepoURL, d.Title,
		orDash(d.ClaimedBy), d.Attempt, d.Runs, d.CostUSD, d.CostCNY, orDash(d.URL))
}

// runDispatch 手动派一张票：musey dispatch <工单号> [--dry-run] [--json] [--addr host:port]。
// 走 HTTP 调引擎，与自动派工同一套编排；--dry-run 只输出计划，不产生副作用。
func runDispatch(args []string) {
	addr := server.ListenAddr
	asJSON := false
	dryRun := false
	id := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		case "--dry-run":
			dryRun = true
		default:
			if id == "" {
				id = args[i]
			} else {
				failUsage(args, "多余参数："+args[i], "musey dispatch <工单号> [--dry-run] [--json] [--addr host:port]")
			}
		}
	}
	if id == "" {
		failUsage(args, "派工缺少工单号", "musey dispatch <工单号> [--dry-run] [--json] [--addr host:port]")
	}
	// 真派工要等一张票跑完（可能几分钟），给足超时；dry-run 会很快返回。
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Hour)
	defer cancel()
	rep, err := client.New(addr).DispatchIssue(ctx, id, dryRun)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(rep)
		return
	}
	if rep.DryRun {
		printDispatchPlan(rep.Plan)
		return
	}
	printDispatchOutcome(rep)
}

// printDispatchPlan 打印演练计划：将要认领哪张票、用哪个 checkout、建哪个 worktree/分支、什么 harness/模型、跑哪些步骤。
func printDispatchPlan(p client.DispatchPlan) {
	fmt.Println("演练（--dry-run）：只输出将要做什么，不认领、不建目录、不起进程。")
	fmt.Printf("工单：%s（%s）%s\n", p.IssueID, orDash(p.Identifier), p.Title)
	fmt.Printf("交付类型：%s\n", p.WorkType)
	fmt.Printf("仓库：%s\n节点 checkout：%s\n", p.RepoURL, p.RepoPath)
	fmt.Printf("工作区：%s\n分支：%s\n", p.WorkspacePath, p.Branch)
	fmt.Printf("harness：%s　模型：%s\n", p.Harness, p.Model)
	if len(p.GateCommands) > 0 {
		fmt.Printf("门禁命令：%s\n", strings.Join(p.GateCommands, "；"))
	} else {
		fmt.Println("门禁命令：无")
	}
	if len(p.Reactions) > 0 {
		fmt.Printf("默认反应：%s\n", strings.Join(p.Reactions, "、"))
	}
	fmt.Println("将跑的步骤：")
	for i, s := range p.Steps {
		fmt.Printf("  %d. %s\n", i+1, s)
	}
}

// printDispatchOutcome 打印真派工结果。
func printDispatchOutcome(rep client.DispatchReport) {
	id := rep.Plan.IssueID
	if rep.Result != nil {
		id = rep.Result.IssueID
		fmt.Printf("已派工：%s\n", id)
		fmt.Printf("工作区：%s\n分支：%s\n线程：%s\n交接 PR：#%v\n",
			rep.Result.WorkspacePath, rep.Result.Branch, rep.Result.ThreadID, rep.Result.PRNumber)
	} else {
		fmt.Printf("已派工：%s\n", id)
	}
	fmt.Printf("已推进到待确认（waiting_human），可用 musey issue show %s 查看。\n", id)
}

// failClient 把客户端错误按统一格式打到 stderr 并退出；asJSON 时 stdout 另给可解析的统一错误体。
// 错误码与说明原样取自接口错误体，命令行不另造一套说法（规格-接口 · 错误约定）。
func failClient(err error, addr string, asJSON bool) {
	code, message, next := "engine_unavailable", err.Error(), "先运行 musey serve 启动引擎（监听 "+addr+"）"
	var ae *client.APIError
	if errors.As(err, &ae) {
		code, message, next = ae.Code, ae.Message, ae.Next
	}
	if asJSON {
		failJSON(code, message, next)
	}
	fmt.Fprintf(os.Stderr, "请求失败：%s\n下一步：%s\n", message, next)
	os.Exit(1)
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}

// registerProjects 在启动时按配置注册表把项目登记进状态库（配置是项目注册的真相，不自动扫盘）。
// id 已存在不覆盖（标识不可改）；已归档项目不再绑定新仓库。
func registerProjects(ctx context.Context, st *store.Store) {
	pcs, err := config.LoadProjects(config.UserConfigPath())
	if err != nil {
		fmt.Fprintln(os.Stderr, "加载项目配置失败："+err.Error())
		os.Exit(1)
	}
	for _, pc := range pcs {
		loc, err := repo.Load(ctx, pc.Repos, nil)
		if err != nil {
			fmt.Fprintf(os.Stderr, "项目 %s 的仓库配置有误：%v\n", pc.ID, err)
			os.Exit(1)
		}
		pathURL := map[string]string{}
		defaultRepoURL := ""
		for _, co := range loc.Checkouts() {
			u := repo.NormalizeRemote(firstRemote(co))
			pathURL[co.Path] = u
			if defaultRepoURL == "" {
				defaultRepoURL = u
			}
		}
		if pc.DefaultRepo != "" {
			if abs, err := filepath.Abs(pc.DefaultRepo); err == nil {
				if u, ok := pathURL[abs]; ok && u != "" {
					defaultRepoURL = u
				}
			}
		}
		proj := store.Project{
			ID:             pc.ID,
			Name:           pc.Name,
			Description:    pc.Description,
			DefaultRepoURL: defaultRepoURL,
			Workflow:       pc.Workflow,
			MaxConcurrent:  pc.MaxConcurrent,
			WorkspaceRoot:  pc.WorkspaceRoot,
			Budget: store.ProjectBudget{
				DailyUSD:      pc.Budget.DailyUSD,
				WeeklyUSD:     pc.Budget.WeeklyUSD,
				MonthlyUSD:    pc.Budget.MonthlyUSD,
				DailyTokens:   pc.Budget.DailyTokens,
				WeeklyTokens:  pc.Budget.WeeklyTokens,
				MonthlyTokens: pc.Budget.MonthlyTokens,
				WarnPercent:   pc.Budget.WarnPercent,
			},
		}
		if err := st.CreateProject(ctx, proj); err != nil && !errors.Is(err, store.ErrProjectExists) {
			fmt.Fprintf(os.Stderr, "注册项目 %s 失败：%v\n", pc.ID, err)
			os.Exit(1)
		}
		if p, _, err := st.GetProject(ctx, pc.ID); err == nil && p.State == store.ProjectArchived {
			continue
		}
		for _, co := range loc.Checkouts() {
			u := pathURL[co.Path]
			if u == "" {
				continue
			}
			if err := st.BindRepo(ctx, pc.ID, u, co.Path, "default"); err != nil {
				fmt.Fprintf(os.Stderr, "绑定项目 %s 的仓库 %s 失败：%v\n", pc.ID, co.Path, err)
				os.Exit(1)
			}
		}
	}
}

func firstRemote(c repo.Checkout) string {
	if len(c.Remotes) > 0 {
		return c.Remotes[0]
	}
	return ""
}

// runProject 分派 project 子命令：list / show / archive。
func runProject(args []string) {
	if len(args) == 0 {
		failUsage(args, "缺少 project 子命令",
			"musey project list [--all] | show <标识> | archive <标识>（可加 --json）")
	}
	switch args[0] {
	case "list":
		runProjectList(args[1:])
	case "show":
		runProjectShow(args[1:])
	case "archive":
		runProjectArchive(args[1:])
	default:
		failUsage(args, "未知子命令：musey project "+args[0],
			"可用 list / show / archive，如 musey project list --json")
	}
}

// runProjectList 经 HTTP 读取项目列表，默认只列 active，--all 连归档一起列。
func runProjectList(args []string) {
	addr := server.ListenAddr
	asJSON, all := false, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		case "--all":
			all = true
		default:
			failUsage(args, "未知参数："+args[i], "musey project list [--all] [--json]")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	projects, err := client.New(addr).ListProjects(ctx, all)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(projects)
		return
	}
	if len(projects) == 0 {
		fmt.Println("没有项目")
		return
	}
	for _, p := range projects {
		brake := ""
		if p.Braked {
			brake = "\t已刹车：" + p.BrakeReason
		}
		fmt.Printf("%s\t%s\t%s\t在跑 %d\t今日 $%.4f\t预算余量 $%.2f%s\n",
			p.ID, p.Name, p.State, p.RunningCount, p.CostTodayUSD, p.BudgetRemainingUSD, brake)
	}
}

// runProjectShow 经 HTTP 读取单个项目详情。
func runProjectShow(args []string) {
	addr, asJSON, id := parseIssueTarget(args, "musey project show <标识> [--json]")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := client.New(addr).GetProject(ctx, id)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	outputProject(p, asJSON)
}

// runProjectArchive 经 HTTP 归档一个项目（只归档不删，历史保留）。
func runProjectArchive(args []string) {
	addr, asJSON, id := parseIssueTarget(args, "musey project archive <标识> [--json]")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	p, err := client.New(addr).ArchiveProject(ctx, id)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if !asJSON {
		fmt.Printf("已归档：%s（状态 %s）\n", p.ID, p.State)
		return
	}
	printJSON(p)
}

// outputProject 打印项目详情；asJSON 时输出原始 JSON，否则输出中文可读版。
func outputProject(p client.ProjectSummary, asJSON bool) {
	if asJSON {
		printJSON(p)
		return
	}
	fmt.Printf("项目：%s\n显示名：%s\n状态：%s\n流程：%s\n并发上限：%d\n工作区根：%s\n默认仓库：%s\n"+
		"日预算：$%.2f（警告 %d%%）\n",
		p.ID, p.Name, p.State, orDash(p.Workflow), p.MaxConcurrent, p.WorkspaceRoot, orDash(p.DefaultRepoURL),
		p.Budget.DailyUSD, p.Budget.WarnPercent)
	if p.Braked {
		fmt.Printf("成本刹车：已刹车——%s\n", p.BrakeReason)
	}
	if len(p.Repos) > 0 {
		fmt.Println("绑定仓库：")
		for _, r := range p.Repos {
			fmt.Printf("  - %s（%s）%s\n", r.RepoURL, r.Role, r.Path)
		}
	}
}

// runRun 分派 run 子命令：list / show / watch。
func runRun(args []string) {
	if len(args) == 0 {
		failUsage(args, "缺少 run 子命令",
			"musey run list [--issue --status --limit] | show <运行ID> | watch <运行ID>（可加 --json）")
	}
	switch args[0] {
	case "list":
		runRunList(args[1:])
	case "show":
		runRunShow(args[1:])
	case "watch":
		runRunWatch(args[1:])
	default:
		failUsage(args, "未知子命令：musey run "+args[0],
			"可用 list / show / watch，如 musey run list --json")
	}
}

// runRunList 经 HTTP 读取运行历史列表。
func runRunList(args []string) {
	addr := server.ListenAddr
	asJSON := false
	var issueID, status string
	limit := 0
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		case "--issue", "--status", "--limit":
			key := strings.TrimPrefix(args[i], "--")
			if i+1 < len(args) {
				val := args[i+1]
				i++
				switch key {
				case "issue":
					issueID = val
				case "status":
					status = val
				case "limit":
					if n, err := strconv.Atoi(val); err == nil && n > 0 {
						limit = n
					}
				}
			}
		default:
			failUsage(args, "未知参数："+args[i], "musey run list [--issue --status --limit] [--json]")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	runs, err := client.New(addr).ListRuns(ctx, issueID, status, limit)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(runs)
		return
	}
	if len(runs) == 0 {
		fmt.Println("没有运行记录")
		return
	}
	for _, r := range runs {
		fmt.Printf("%s\t%s\t%s\t耗时 %s\t$%.4f\t%s\n",
			r.ID, r.Status, r.IssueID, runDuration(r), r.CostUSD, orDash(r.ExitReason))
	}
}

// runRunShow 经 HTTP 读取一次运行的详情：回合、事件、日志、成本。
func runRunShow(args []string) {
	addr, asJSON, id := parseIssueTarget(args, "musey run show <运行ID> [--json]")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	d, err := client.New(addr).GetRun(ctx, id)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(d)
		return
	}
	printRunHeader(d.Run)
	fmt.Println("日志：")
	if len(d.Logs) == 0 {
		fmt.Println("  （无）")
	} else {
		for _, line := range d.Logs {
			fmt.Println(line)
		}
	}
	fmt.Println("事件：")
	if len(d.Events) == 0 {
		fmt.Println("  （无）")
	} else {
		for _, e := range d.Events {
			printRunEvent(e)
		}
	}
}

// runRunWatch 轮询跟随某次运行的实时输出，直到运行进入终态。
// --json 时逐行输出运行详情 JSON（与 GET /api/v1/runs/{运行ID} 同形），供脚本边跑边解析。
func runRunWatch(args []string) {
	addr, asJSON, id := parseIssueTarget(args, "musey run watch <运行ID> [--json]")
	c := client.New(addr)
	if !asJSON {
		fmt.Printf("跟随运行 %s（Ctrl-C 退出）\n", id)
	}
	lastID := int64(0)
	lastStatus := ""
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		d, err := c.GetRun(ctx, id)
		cancel()
		if err != nil {
			failClient(err, addr, asJSON)
		}
		if asJSON {
			// 只在有新事件或状态变化时吐一行，避免空转刷屏。
			if len(d.Events) > 0 && d.Events[len(d.Events)-1].ID > lastID || d.Status != lastStatus {
				out, merr := json.Marshal(d)
				if merr != nil {
					failJSON("internal_error", "运行详情编码失败："+merr.Error(), "查看引擎日志并把此现象反馈给开发者")
				}
				fmt.Println(string(out))
			}
		} else {
			for _, e := range d.Events {
				if e.ID > lastID {
					printRunEvent(e)
					lastID = e.ID
				}
			}
		}
		if len(d.Events) > 0 {
			lastID = d.Events[len(d.Events)-1].ID
		}
		lastStatus = d.Status
		if d.Status != "running" {
			if !asJSON {
				fmt.Printf("— 运行结束：%s（%s），耗时 %s，成本 $%.4f\n",
					d.Status, orDash(d.ExitReason), runDuration(d.Run), d.CostUSD)
			}
			return
		}
		time.Sleep(700 * time.Millisecond)
	}
}

// printRunHeader 打印一次运行的元信息。
func printRunHeader(r client.Run) {
	fmt.Printf("运行：%s\n工单：%s\n状态：%s\n尝试：第 %d 次\n模型：%s\n线程：%s\n"+
		"开始：%s\n结束：%s\n耗时：%s\n成本：$%.4f / ¥%.4f\n失败原因：%s\n工作区：%s\n",
		r.ID, r.IssueID, r.Status, r.Attempt, orDash(r.Model), orDash(r.ThreadID),
		orDash(r.StartedAt), orDash(r.FinishedAt), runDuration(r),
		r.CostUSD, r.CostCNY, orDash(r.ExitReason), orDash(r.Workspace))
}

// printRunEvent 打印一条运行事件的单行表示。
func printRunEvent(e client.RunEvent) {
	stamp := e.CreatedAt
	if t, err := time.Parse(time.RFC3339Nano, e.CreatedAt); err == nil {
		stamp = t.Local().Format("15:04:05")
	}
	msg := strings.TrimRight(e.Message, "\n")
	switch e.Kind {
	case "tool":
		fmt.Printf("[%s] 工具调用：%s\n", stamp, msg)
	case "text":
		fmt.Printf("[%s] %s\n", stamp, msg)
	default:
		fmt.Printf("[%s] %s：%s\n", stamp, e.Kind, msg)
	}
}

// runDuration 依据起止时间算耗时；未完成为「进行中」。
func runDuration(r client.Run) string {
	start, err := time.Parse(time.RFC3339Nano, r.StartedAt)
	if err != nil {
		return "—"
	}
	if r.FinishedAt == "" {
		return "进行中"
	}
	end, err := time.Parse(time.RFC3339Nano, r.FinishedAt)
	if err != nil {
		return "—"
	}
	return end.Sub(start).Round(time.Millisecond).String()
}

// runWorkspace 分派 workspace 子命令：list / clean。
func runWorkspace(args []string) {
	if len(args) == 0 {
		failUsage(args, "缺少 workspace 子命令", "musey workspace list | clean（可加 --json）")
	}
	switch args[0] {
	case "list":
		runWorkspaceList(args[1:])
	case "clean":
		runWorkspaceClean(args[1:])
	default:
		failUsage(args, "未知子命令：musey workspace "+args[0],
			"可用 list / clean，如 musey workspace list --json")
	}
}

// parseAddrJSON 解析「[--addr host:port] [--json]」公共参数，返回地址与是否 JSON 输出。
func parseAddrJSON(args []string) (addr string, asJSON bool) {
	addr = server.ListenAddr
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		default:
			failUsage(args, "未知参数："+args[i], "musey workspace list|clean [--addr host:port] [--json]")
		}
	}
	return addr, asJSON
}

// runWorkspaceList 经 HTTP 读取工作区列表，展示路径、工单、分支与状态。
func runWorkspaceList(args []string) {
	addr, asJSON := parseAddrJSON(args)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ws, err := client.New(addr).ListWorkspaces(ctx)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(ws)
		return
	}
	if len(ws) == 0 {
		fmt.Println("没有工作区")
		return
	}
	for _, w := range ws {
		issue := orDash(w.Identifier)
		if w.Title != "" {
			issue += " " + w.Title
		}
		exists := "在"
		if !w.Exists {
			exists = "缺失"
		}
		fmt.Printf("%s\t%s\t工单：%s\t状态：%s／%s\t目录：%s\n",
			w.Path, orDash(w.Branch), issue, w.State, orDash(w.IssueStatus), exists)
	}
}

// runWorkspaceClean 经 HTTP 清理终态工单的工作区（引擎删前先跑 before_remove 钩子）。
func runWorkspaceClean(args []string) {
	addr, asJSON := parseAddrJSON(args)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	rep, err := client.New(addr).CleanWorkspaces(ctx)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(rep)
		return
	}
	fmt.Printf("清理工作区（根：%s）\n", rep.Root)
	fmt.Printf("已删除 %d 个：\n", len(rep.Removed))
	for _, it := range rep.Removed {
		fmt.Printf("  - %s（工单 %s）\n", it.Path, orDash(it.IssueID))
	}
	fmt.Printf("跳过 %d 个：\n", len(rep.Skipped))
	for _, it := range rep.Skipped {
		fmt.Printf("  - %s：%s\n", it.Path, it.Reason)
	}
	fmt.Printf("无锚点目录 %d 个（只提示，未清理）：\n", len(rep.Unanchored))
	for _, p := range rep.Unanchored {
		fmt.Printf("  - %s\n", p)
	}
}

// ===== role 子命令（经 HTTP 调 GET /api/v1/roles，与界面同一套接口）=====

// runRole 分派 role 子命令：list / show。
func runRole(args []string) {
	if len(args) == 0 {
		failUsage(args, "缺少 role 子命令", "musey role list | show <名字>（可加 --json）")
	}
	switch args[0] {
	case "list":
		runRoleList(args[1:])
	case "show":
		runRoleShow(args[1:])
	case "-h", "--help":
		if text, ok := commandUsage("role"); ok {
			fmt.Print(text)
		}
	default:
		failUsage(args, "未知子命令：musey role "+args[0], "可用 list / show，如 musey role list --json")
	}
}

// runRoleList 列出两层角色，标出名字、来源层与文件路径。
func runRoleList(args []string) {
	addr, asJSON := server.ListenAddr, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		case "-h", "--help":
			if text, ok := commandUsage("role"); ok {
				fmt.Print(text)
			}
			return
		default:
			failUsage(args, "未知参数："+args[i], "musey role list [--addr host:port] [--json]")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	roles, err := client.New(addr).ListRoles(ctx)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		printJSON(roles)
		return
	}
	if len(roles) == 0 {
		fmt.Println("没有角色")
		return
	}
	for _, r := range roles {
		fmt.Printf("%s\t%s\t%s\n", r.Name, layerLabel(r.Layer), r.Path)
	}
}

// runRoleShow 显示单个角色详情（个人层优先）。
func runRoleShow(args []string) {
	addr, asJSON := server.ListenAddr, false
	name := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		case "-h", "--help":
			if text, ok := commandUsage("role"); ok {
				fmt.Print(text)
			}
			return
		default:
			if name == "" {
				name = args[i]
			} else {
				failUsage(args, "多余参数："+args[i], "musey role show <名字> [--json]")
			}
		}
	}
	if name == "" {
		failUsage(args, "缺少角色名", "musey role show <名字> [--json]")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	roles, err := client.New(addr).ListRoles(ctx)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	var found *client.Role
	for i := range roles {
		if roles[i].Name == name {
			found = &roles[i]
			break
		}
	}
	if found == nil {
		message := "角色不存在：" + name
		next := "先运行 musey role list 查看现有角色名"
		if asJSON {
			failJSON("role_not_found", message, next)
		}
		fmt.Fprintf(os.Stderr, "%s\n下一步：%s\n", message, next)
		os.Exit(1)
	}
	if asJSON {
		printJSON(found)
		return
	}
	outputRole(*found)
}

// outputRole 打印角色详情的中文可读版。
func outputRole(r client.Role) {
	fmt.Printf("角色：%s\n来源：%s\n文件：%s\n", r.Name, layerLabel(r.Layer), r.Path)
	fmt.Printf("提示词：\n%s\n", strings.TrimRight(r.Prompt, "\n"))
	if len(r.Rules) > 0 {
		fmt.Println("规则：")
		for _, rule := range r.Rules {
			fmt.Printf("  - %s\n", rule)
		}
	}
	if len(r.Artifacts) > 0 {
		fmt.Println("产物要求：")
		for _, a := range r.Artifacts {
			req := ""
			if a.Required {
				req = "（必需）"
			}
			fmt.Printf("  - %s → %s%s\n", a.Name, a.Path, req)
		}
	}
	if len(r.Gates) > 0 {
		fmt.Println("门禁清单：")
		for _, g := range r.Gates {
			fmt.Printf("  - %s：%s\n", g.Name, strings.Join(g.Commands, "；"))
		}
	}
	fmt.Printf("续跑策略：回合上限 %d，评审上限 %d，用尽后 %s\n",
		r.Retry.MaxTurns, r.Retry.MaxReviews, orDash(r.Retry.OnExhausted))
}

// layerLabel 把来源层转成中文展示。
func layerLabel(l string) string {
	switch l {
	case "personal":
		return "个人层"
	case "repo":
		return "仓库层"
	}
	return l
}
