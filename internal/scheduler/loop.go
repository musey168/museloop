package scheduler

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/musey168/museloop/internal/store"
	"github.com/musey168/museloop/internal/workspace"
)

// DefaultTickInterval 是主循环默认每跳间隔（docs/规格-架构.md 三、主循环）。
const DefaultTickInterval = 30 * time.Second

// DefaultShutdownTimeout 是停机时等待在飞派工收尾的默认上限。
const DefaultShutdownTimeout = 30 * time.Second

// LoopConfig 是自动派工主循环的输入。
type LoopConfig struct {
	// RunOne 是跑通一张票所需的输入，主循环按阶段复用它。
	RunOne RunOneConfig
	// GitHubRepos 是要同步的 GitHub 任务源（#84）。空表示只同步文件型票。
	// owner/repo 由仓库远端或项目 default_repo 推导，token 从环境/gh 取。
	GitHubRepos []GitHubRepo
	// GitLabRepos 是要同步的 GitLab 任务源（#82）。来源推导与写回接线见 loop_gitlab.go。
	GitLabRepos []GitLabRepo
	// Interval 是每跳间隔；<=0 用 DefaultTickInterval（默认 30 秒）。
	Interval time.Duration
	// Concurrency 是四层并发准入配置（全局/项目/主机/资源 + 状态分桶）；零值即默认全局 10。
	Concurrency LimiterConfig
	// OnTick 在每跳结束时回调（用于刷新健康探针心跳），可空。
	OnTick func()
	// ShutdownTimeout 是收到停机后等待在飞派工收尾的上限；<=0 用 DefaultShutdownTimeout。
	// 超时即放弃等待，遗留的 running 交由启停对账（store 的 stall 收敛）兜底。
	ShutdownTimeout time.Duration
}

// Loop 是自动派工主循环：默认每 30 秒一跳，每跳串行做
// 同步任务源 → 认领 → 派工（跑 run-one）→ 回收（过期租约 + 读交接推进）。
//
// 并发约束（docs/规格-架构.md 四）：主循环只跑在一条 goroutine 上，准入决策与所有工单
// 状态写入（认领、回收、推进待确认）都在这条 goroutine 上发生；派工任务各自是 goroutine、
// 受 Limiter 的四层槽位限制，只跑 agent 回合与工作区写入，不改工单状态，写入统一经 store 单写入口。
type Loop struct {
	cfg             RunOneConfig
	githubRepos     []GitHubRepo
	gitlabRepos     []GitLabRepo
	interval        time.Duration
	limiter         *Limiter
	onTick          func()
	metrics         *Metrics
	wg              sync.WaitGroup
	shutdownTimeout time.Duration
}

// NewLoop 构造一个主循环；RunOne 配置不全时直接报错（启动即暴露，不带着坏配置跑）。
func NewLoop(c LoopConfig) (*Loop, error) {
	if err := validateRunOne(c.RunOne); err != nil {
		return nil, err
	}
	interval := c.Interval
	if interval <= 0 {
		interval = DefaultTickInterval
	}
	cfg := c.RunOne
	if strings.TrimSpace(cfg.Holder) == "" {
		cfg.Holder = "loop"
	}
	limiter := cfg.Limiter
	if limiter == nil {
		limiter = NewLimiter(c.Concurrency)
	}
	shutdownTimeout := c.ShutdownTimeout
	if shutdownTimeout <= 0 {
		shutdownTimeout = DefaultShutdownTimeout
	}
	return &Loop{
		cfg:             cfg,
		githubRepos:     c.GitHubRepos,
		gitlabRepos:     c.GitLabRepos,
		interval:        interval,
		limiter:         limiter,
		onTick:          c.OnTick,
		metrics:         newMetrics(200),
		shutdownTimeout: shutdownTimeout,
	}, nil
}

// Metrics 返回主循环的进程内指标，供查询/导出（#59 Prometheus 从这里取值）。
func (l *Loop) Metrics() *Metrics { return l.metrics }

// Run 起主循环：先立即跳一次，再按间隔持续跳，直到 ctx 取消；取消后等待在跑的派工收尾再返回。
// 收尾等待有上限（ShutdownTimeout），超时即返回，由启停对账把仍挂着的 running 收敛掉。
func (l *Loop) Run(ctx context.Context) {
	l.Tick(ctx)
	t := time.NewTicker(l.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			l.drain()
			return
		case <-t.C:
			l.Tick(ctx)
		}
	}
}

// drain 等待在飞派工收尾，最多 shutdownTimeout；超时即返回，绝不永久阻塞停机。
func (l *Loop) drain() {
	done := make(chan struct{})
	go func() {
		l.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(l.shutdownTimeout):
		log.Printf("停机等待在飞派工超时（%s），仍有未收尾的运行，交由启动对账处理", l.shutdownTimeout)
	}
}

// Tick 是单跳：① 同步任务源 → ② 认领并派工 → ③ 回收（过期租约 + 读交接推进）。
// 三段都在调用者 goroutine 上串行执行；派工回合在受限的 goroutine 里跑。
func (l *Loop) Tick(ctx context.Context) {
	start := time.Now()
	var dispatched, reclaimed, advanced int
	defer func() {
		dur := time.Since(start)
		l.metrics.record(start, dur, dispatched, reclaimed)
		log.Printf("主循环单跳完成：用时 %s，派工 %d 张，回收 %d 张，读交接推进 %d 张",
			dur.Round(time.Millisecond), dispatched, reclaimed, advanced)
		if l.onTick != nil {
			l.onTick()
		}
	}()

	// ① 同步任务源：文件型票逐个目录同步，GitHub 按配置的仓库同步（#84）。
	if err := syncFileTasks(ctx, l.cfg.Store, l.cfg.TasksDir); err != nil {
		log.Printf("主循环同步任务源失败：%v", err)
	}
	if len(l.githubRepos) > 0 {
		if err := syncGitHub(ctx, l.cfg.Store, l.githubRepos); err != nil {
			log.Printf("主循环同步 GitHub 任务源时部分失败：%v", err)
		}
	}
	if len(l.gitlabRepos) > 0 {
		if err := syncGitLab(ctx, l.cfg.Store, l.gitlabRepos); err != nil {
			log.Printf("主循环同步 GitLab 任务源时部分失败：%v", err)
		}
	}

	// ② 认领 + 派工：把可用槽位填满，逐张按四层准入；超限的票本跳不派，下一跳再看。
	dispatched = l.dispatch(ctx)

	// ③ 回收：先回收过期租约（崩溃/卡死的票回 todo），再读交接把跑完的票推进到待确认。
	if ids, err := l.cfg.Store.ReclaimExpired(ctx, time.Now()); err != nil {
		log.Printf("主循环回收过期租约失败：%v", err)
	} else {
		reclaimed = len(ids)
	}
	if n, err := l.advanceHandoffs(ctx); err != nil {
		log.Printf("主循环读交接推进失败：%v", err)
	} else {
		advanced = n
	}

	// ④ 写回 outbox（#81 P2）：先补偿「状态已推进但没写回」的 GitHub 票，再处理到期重试。
	// 与派工/回收同在这条 goroutine 上串行，写回失败只退避重试，绝不动本地工单状态。
	now := time.Now()
	if n, err := reconcileWritebackOutbox(ctx, l.cfg.Store, l.cfg.Writers, l.cfg.RepoWriters, now); err != nil {
		log.Printf("主循环写回补偿扫描失败：%v", err)
	} else if n > 0 {
		log.Printf("写回补偿：补入队 %d 张", n)
	}
	if done, failed, err := processDueWritebacks(ctx, l.cfg.Store, l.cfg.Writers, l.cfg.RepoWriters, now, defaultOutboxConfig()); err != nil {
		log.Printf("主循环处理写回 outbox 失败：%v", err)
	} else if done > 0 || failed > 0 {
		log.Printf("写回 outbox 本跳：成功 %d、失败 %d", done, failed)
	}
}

// dispatch 是派工阶段：先查全局成本刹车，再按工单号顺序遍历候选票（#85 筛选），
// 逐张过项目/单票成本闸与四层并发准入，能派就认领并起 goroutine，直到全局空槽用完或无票可派。
// 一个项目刹车或槽位用满只跳过该项目自己的票，不挡其他项目（隔离）。超限的票本跳跳过、
// 下一跳重新评估；单票超预算的票直接标失败（停止其新回合并留原因）。返回本跳派工张数。
func (l *Loop) dispatch(ctx context.Context) int {
	projects, err := l.cfg.Store.ListActiveProjects(ctx)
	if err != nil {
		log.Printf("主循环读取在册项目失败（本跳按无项目上限/预算处理）：%v", err)
		projects = nil
	}
	projByID := make(map[string]store.Project, len(projects))
	projectMax := make(map[string]int, len(projects))
	for _, p := range projects {
		projByID[p.ID] = p
		projectMax[p.ID] = p.MaxConcurrent
	}

	// 全局成本刹车：超了本跳整体不派工。
	if l.cfg.Brake != nil {
		g, err := l.cfg.Brake.GlobalState(ctx)
		if err != nil {
			log.Printf("全局成本刹车评估失败，按放行处理（fail-open）：%v", err)
		} else {
			if g.Warning != "" {
				log.Printf("成本警告：%s", g.Warning)
			}
			if g.Braked {
				log.Printf("全局成本刹车已触发：%s（本跳不派工）", g.Reason)
				return 0
			}
		}
	}

	// 候选不再只限文件型票：文件型、GitHub、内建板等来源统一进候选（#84）。
	issues, err := Candidates(ctx, l.cfg.Store, l.cfg.Filter, store.IssueFilter{})
	if err != nil {
		log.Printf("主循环列出候选票失败：%v", err)
		return 0
	}
	n := 0
	projectState := map[string]BrakeState{}
	for _, iss := range issues {
		if l.limiter.GlobalFree() <= 0 {
			break
		}
		pid := projectKey(iss)
		if !l.admitBudget(ctx, iss, projByID[pid], projectState) {
			continue
		}
		cand := slotOf(iss)
		if ok, reason := l.limiter.Acquire(iss.ID, cand, projectMax[pid]); !ok {
			log.Printf("工单 %s 本跳不派：%s（下一跳再试）", iss.ID, reason)
			continue
		}
		if _, err := l.cfg.Store.ClaimIssue(ctx, iss.ID, l.cfg.Holder, l.cfg.LeaseTTL); err != nil {
			l.limiter.Release(iss.ID)
			log.Printf("主循环认领工单 %s 失败：%v", iss.ID, err)
			continue
		}
		l.launch(ctx, iss.ID)
		n++
	}
	return n
}

// admitBudget 是派工前的成本闸：项目刹车则本跳跳过该票；单票超预算则把票标失败并留原因。
// 返回 false 表示这张票本跳不派。未接刹车（Brake==nil）时一律放行。
func (l *Loop) admitBudget(ctx context.Context, iss store.Issue, proj store.Project, cache map[string]BrakeState) bool {
	if l.cfg.Brake == nil {
		return true
	}
	pid := projectKey(iss)
	ps, ok := cache[pid]
	if !ok {
		ps = l.evalProjectBrake(ctx, proj)
		cache[pid] = ps
	}
	if ps.Braked {
		log.Printf("工单 %s 本跳不派：%s（本项目已刹车，下一跳再试）", iss.ID, ps.Reason)
		return false
	}
	warn := proj.Budget.WarnPercent
	limits, err := IssueLimitsFromExtra(iss.Extra)
	if err != nil {
		l.markBrakeFailed(ctx, iss.ID, "单票预算配置有误："+err.Error())
		return false
	}
	is, err := l.cfg.Brake.IssueState(ctx, iss.ID, limits, warn)
	if err != nil {
		log.Printf("工单 %s 单票成本刹车评估失败，按放行处理（fail-open）：%v", iss.ID, err)
		return true
	}
	if is.Warning != "" {
		log.Printf("成本警告：%s", is.Warning)
	}
	if is.Braked {
		l.markBrakeFailed(ctx, iss.ID, is.Reason)
		return false
	}
	return true
}

// evalProjectBrake 判定某项目是否刹车；未归项目（id 空）或评估失败按放行处理（fail-open）。
func (l *Loop) evalProjectBrake(ctx context.Context, p store.Project) BrakeState {
	if p.ID == "" {
		return BrakeState{}
	}
	st, err := l.cfg.Brake.ProjectState(ctx, p)
	if err != nil {
		log.Printf("项目 %s 成本刹车评估失败，按放行处理（fail-open）：%v", p.ID, err)
		return BrakeState{}
	}
	if st.Warning != "" {
		log.Printf("成本警告：%s", st.Warning)
	}
	return st
}

// markBrakeFailed 把被单票刹车拦下的票标失败并留原因（MarkFailed 会写一条 failed 运行事件，原因可查）。
func (l *Loop) markBrakeFailed(ctx context.Context, issueID, reason string) {
	if err := l.cfg.Store.MarkFailed(ctx, issueID, reason); err != nil {
		log.Printf("工单 %s 因成本刹车标失败时出错：%v（原因：%s）", issueID, err, reason)
		return
	}
	writeBack(ctx, l.cfg.Store, l.cfg.Writers, l.cfg.RepoWriters, issueID, "failed", reason)
	log.Printf("工单 %s 已刹车并标失败：%s", issueID, reason)
}

// slotOf 从工单取出占位元数据：项目（未归项目为空串）、本机主机、准入时状态（分桶键）。
func slotOf(iss store.Issue) slot {
	project := ""
	if iss.ProjectID != nil {
		project = *iss.ProjectID
	}
	return slot{project: project, host: localHost, state: iss.Status}
}

// projectKey 返回工单归属项目标识，未归项目为空串（不受项目层约束）。
func projectKey(iss store.Issue) string {
	if iss.ProjectID != nil {
		return *iss.ProjectID
	}
	return ""
}

// launch 在受限 goroutine 里派一张已认领并已占槽的票，结束释放槽位。
// 起回合失败由 dispatchClaimed 按有限退避/上限落事件或 failed；这里只记日志。
func (l *Loop) launch(ctx context.Context, issueID string) {
	l.wg.Add(1)
	go func() {
		defer l.wg.Done()
		defer l.limiter.Release(issueID)
		if _, err := dispatchClaimed(ctx, l.cfg, issueID); err != nil {
			log.Printf("主循环派工 %s 失败（按有限退避处理或已标 failed）：%v", issueID, err)
		}
	}()
}

// advanceHandoffs 读交接把跑完的票推进到待确认（回收阶段的「读交接推进」）。
//
// 只处理 claimed/running 且派工 goroutine 已结束的票：仍在跑的票跳过（回合可能还没写完交接）；
// 工作区路径按「Root/<清洗后的工单号>」确定性推得，与 workspace.Create 建目录的规则一致，
// 因此重启后也能对遗留的 claimed 票补做交接读取。
func (l *Loop) advanceHandoffs(ctx context.Context) (int, error) {
	count := 0
	for _, status := range []string{"claimed", "running"} {
		issues, err := l.cfg.Store.ListIssues(ctx, store.IssueFilter{Status: status})
		if err != nil {
			return count, err
		}
		for _, iss := range issues {
			if l.limiter.IsRunning(iss.ID) {
				continue
			}
			wsPath := filepath.Join(l.cfg.WorkspaceRoot, workspace.WorkspaceKey(firstNonEmpty(iss.Identifier, iss.ID)))
			if _, err := os.Stat(filepath.Join(wsPath, ".museloop", "handoff.json")); err != nil {
				continue // 还没产出交接，下一跳再看
			}
			// 门禁闸（#114 验收④）：读到交接不等于验过。没有对应当前产出的门禁放行记录，
			// 就先补跑一次门禁；不过则挡住，绝不把票推进待确认。
			if ok, why, gerr := l.ensureGateBeforeWaiting(ctx, iss, wsPath); gerr != nil {
				log.Printf("工单 %s 补跑门禁出错（本跳不推进待确认）：%v", iss.ID, gerr)
				continue
			} else if !ok {
				log.Printf("工单 %s 门禁未通过，不推进待确认：%s", iss.ID, why)
				continue
			}
			h, err := advanceHandoff(ctx, l.cfg.Store, l.cfg.Writers, l.cfg.RepoWriters, iss.ID, wsPath)
			if err != nil {
				log.Printf("读交接推进 %s 失败：%v", iss.ID, err)
				continue
			}
			count++
			log.Printf("工单 %s 读到交接并推进到待确认（分支 %s）", iss.ID, h.Branch)
		}
	}
	return count, nil
}
