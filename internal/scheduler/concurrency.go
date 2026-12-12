package scheduler

// 并发准入：四层槽位取最小（全局 / 项目 / 主机 / 资源）+ 按状态分桶。
// 主循环是单 goroutine 做准入决策，这里只维护在跑槽位的元数据并给出「此刻能否再派一张」，
// 不做调度轮转（轮转在 loop 的候选遍历里）。参考 Sortie internal/orchestrator/slot.go 与
// hostpool.go 的 GlobalAvailableSlots / StateAvailableSlots / per-host cap 形状（Apache-2.0 §4）。

import (
	"fmt"
	"log"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// defaultGlobalMax 是全局并发上限默认值（docs/功能规格.md F10）。
	defaultGlobalMax = 10
	// localHost 是 P0 唯一主机的槽位标签（单节点调度，主机层上限落在节点这一桶）。
	localHost = "local"
	// 资源层默认阈值（docs/功能规格.md F10、规格-架构 四、museloop AGENTS）：
	// swap 占用超 3.5G 或可用内存低于 30% 不派新工。阈值可被配置覆盖。
	defaultSwapLimitGB   = 3.5
	defaultMinMemFreePct = 30
	// 资源探针缓存窗口：一次派工准入只读一次系统资源，避免每票 fork sysctl + memory_pressure。
	defaultResourceProbeTTL = 2 * time.Second
)

// AdmissionBlockedError 表示派工被并发/资源准入拦下，原因可直接给手动派工调用方。
type AdmissionBlockedError struct {
	Reason string
}

func (e *AdmissionBlockedError) Error() string {
	if e.Reason == "" {
		return "并发或资源不足"
	}
	return "并发或资源不足：" + e.Reason
}

// LimiterConfig 是四层并发准入的配置。GlobalMax<=0 用默认 10；PerHostMax<=0 表示不限；
// PerStateMax 为空表示不按状态分桶；ResourceOK 为 nil 表示不做资源层判断（生产在组合根注入真探针）。
type LimiterConfig struct {
	GlobalMax   int
	PerHostMax  int
	PerStateMax map[string]int
	ResourceOK  func() (bool, string)
}

// slot 是一张在跑工单占用的槽位：项目、主机、准入时的工单状态（分桶键）。
type slot struct {
	project string
	host    string
	state   string
}

// Limiter 管理在跑槽位并判断准入；方法本身加锁，可在多 goroutine 下安全调用。
type Limiter struct {
	mu          sync.Mutex
	globalMax   int
	perHostMax  int
	perStateMax map[string]int
	resourceOK  func() (bool, string)
	running     map[string]slot
}

// NewLimiter 按配置造一个准入器；非法/缺省值收敛到安全默认。
func NewLimiter(c LimiterConfig) *Limiter {
	g := c.GlobalMax
	if g <= 0 {
		g = defaultGlobalMax
	}
	perState := make(map[string]int, len(c.PerStateMax))
	for k, v := range c.PerStateMax {
		if v > 0 {
			perState[strings.ToLower(strings.TrimSpace(k))] = v
		}
	}
	return &Limiter{
		globalMax:   g,
		perHostMax:  c.PerHostMax,
		perStateMax: perState,
		resourceOK:  c.ResourceOK,
		running:     map[string]slot{},
	}
}

// Admit 判断一张候选工单此刻能否派工：四层各算可用槽位取最小，任一为 0 即不放行。
// projectMax<=0 表示该项目不限，只受其余三层约束（F10 / 规格-架构 §四）。
// ok=false 时 reason 说明卡在哪一层，供日志与本跳决策说明。
func (l *Limiter) Admit(cand slot, projectMax int) (bool, string) {
	// 资源探针会起子进程，放在锁外算，避免阻塞在跑的派工 goroutine 释放槽位。
	resOK, resReason := true, ""
	if l.resourceOK != nil {
		resOK, resReason = l.resourceOK()
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	return l.admitLocked(cand, projectMax, resOK, resReason)
}

// Acquire 是准入 + 占槽的原子操作：判定通过才写入 running，供自动派工与手动派工并发共用。
// 同一工单已占槽时直接拒绝，避免手动派工覆盖自动派工的槽位后误释放。
func (l *Limiter) Acquire(id string, cand slot, projectMax int) (bool, string) {
	resOK, resReason := true, ""
	if l.resourceOK != nil {
		resOK, resReason = l.resourceOK()
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.running[id]; ok {
		return false, "工单已在派工中"
	}
	if ok, reason := l.admitLocked(cand, projectMax, resOK, resReason); !ok {
		return false, reason
	}
	l.running[id] = cand
	return true, ""
}

// admitLocked 是 Admit/Acquire 共用的四层判定；调用方必须已持锁。
func (l *Limiter) admitLocked(cand slot, projectMax int, resOK bool, resReason string) (bool, string) {
	avail := l.globalMax - len(l.running)
	if avail <= 0 {
		return false, "全局槽位已满"
	}
	reason := ""
	if projectMax > 0 {
		if a := projectMax - l.countByProject(cand.project); a < avail {
			avail, reason = a, "项目槽位已满"
		}
	}
	if l.perHostMax > 0 {
		if a := l.perHostMax - l.countByHost(cand.host); a < avail {
			avail, reason = a, "主机槽位已满"
		}
	}
	if limit, ok := l.perStateMax[strings.ToLower(strings.TrimSpace(cand.state))]; ok {
		if a := limit - l.countByState(cand.state); a < avail {
			avail, reason = a, "状态桶已满"
		}
	}
	if !resOK {
		avail = 0
		reason = resReason
	}
	if avail <= 0 {
		if reason == "" {
			reason = "无可用槽位"
		}
		return false, reason
	}
	return true, ""
}

// Reserve 记下一张已派工单占用的槽位；派工前置调用，使后续准入立刻看到占用。
func (l *Limiter) Reserve(id string, cand slot) {
	l.mu.Lock()
	l.running[id] = cand
	l.mu.Unlock()
}

// Release 释放一张工单占用的槽位。
func (l *Limiter) Release(id string) {
	l.mu.Lock()
	delete(l.running, id)
	l.mu.Unlock()
}

// IsRunning 报告某张票是否正占用槽位（派工 goroutine 尚未结束）。
func (l *Limiter) IsRunning(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.running[id]
	return ok
}

// GlobalFree 返回全局还剩几个空槽（不小于 0）。
func (l *Limiter) GlobalFree() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.globalMax - len(l.running)
	if n < 0 {
		n = 0
	}
	return n
}

// GlobalMax 返回生效的全局并发上限（供测试与状态展示）。
func (l *Limiter) GlobalMax() int { return l.globalMax }

// Running 返回当前占用槽位数。
func (l *Limiter) Running() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.running)
}

// 以下计数均假设调用方已持锁（Admit 内部使用）。
func (l *Limiter) countByProject(project string) int {
	n := 0
	for _, s := range l.running {
		if s.project == project {
			n++
		}
	}
	return n
}

func (l *Limiter) countByHost(host string) int {
	n := 0
	for _, s := range l.running {
		if s.host == host {
			n++
		}
	}
	return n
}

func (l *Limiter) countByState(state string) int {
	key := strings.ToLower(strings.TrimSpace(state))
	n := 0
	for _, s := range l.running {
		if strings.ToLower(strings.TrimSpace(s.state)) == key {
			n++
		}
	}
	return n
}

// ResourceThresholds 是资源层阈值：swap 占用超过 SwapLimitGB 或可用内存低于 MinMemFreePct 即刹车。
// 零值字段回落默认（swap 3.5G / 可用内存 30%），与 docs/规格-架构 四 和 museloop AGENTS 一致。
type ResourceThresholds struct {
	SwapLimitGB   float64
	MinMemFreePct int
}

func (t ResourceThresholds) normalized() ResourceThresholds {
	if t.SwapLimitGB <= 0 {
		t.SwapLimitGB = defaultSwapLimitGB
	}
	if t.MinMemFreePct <= 0 || t.MinMemFreePct > 100 {
		t.MinMemFreePct = defaultMinMemFreePct
	}
	return t
}

// resourceProbe 把「读系统资源」与「按阈值判定」拆开：读取函数可注入（测试阈值分支），
// 生产默认走真实 sysctl/memory_pressure；判定逻辑 decideResources 两条路共用。
type resourceProbe struct {
	th   ResourceThresholds
	swap func() (float64, bool) // 已用 swap，单位 GB
	mem  func() (int, bool)     // 可用内存百分比
}

// check 读一次资源并按阈值判定，供 Limiter 的资源层调用。
func (p resourceProbe) check() (bool, string) {
	swapGB, haveSwap := p.swap()
	memPct, haveMem := p.mem()
	if !haveSwap && !haveMem {
		// 失败策略（G4 判断项，按铁律定并写明）：两个指标都读不到就无法判定，
		// 按放行处理并打一条告警——把传感器故障变成整体停机比偶发 OOM 更难恢复；
		// 不静默，warning 进日志（E2）。要改成保守停手，把下面这行返回 false 即可。
		log.Printf("资源探针读取失败（sysctl vm.swapusage 与 memory_pressure 均不可用），本跳按放行处理")
		return true, ""
	}
	return decideResources(p.th, swapGB, haveSwap, memPct, haveMem)
}

// NewHostResourceProbe 造一个生产用资源层探针：读节点 swap 与可用内存百分比，按阈值判定。
// shortcut: 只认 macOS 的 `sysctl -n vm.swapusage` 与 `memory_pressure`；跨平台换读取函数即可。
func NewHostResourceProbe(th ResourceThresholds) func() (bool, string) {
	probe := resourceProbe{th: th.normalized(), swap: readSwapUsedGB, mem: readMemFreePercent}
	return newCachedResourceProbe(probe.check, defaultResourceProbeTTL, time.Now).check
}

// cachedResourceProbe 给资源探针加短 TTL：同一窗口内只真实读一次，避免每次准入都 fork 两个进程。
// now 可注入，测试用固定时钟验证窗口边界；生产用 time.Now。
type cachedResourceProbe struct {
	mu     sync.Mutex
	probe  func() (bool, string)
	ttl    time.Duration
	now    func() time.Time
	valid  bool
	at     time.Time
	ok     bool
	reason string
}

// newCachedResourceProbe 造一个带 TTL 的探针；ttl<=0 回落默认 2 秒。
func newCachedResourceProbe(probe func() (bool, string), ttl time.Duration, now func() time.Time) *cachedResourceProbe {
	if ttl <= 0 {
		ttl = defaultResourceProbeTTL
	}
	if now == nil {
		now = time.Now
	}
	return &cachedResourceProbe{probe: probe, ttl: ttl, now: now}
}

// check 返回窗口内的缓存结果；窗口过期时只由一个调用者重新探测，其余等待同一结果。
func (p *cachedResourceProbe) check() (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if p.valid && now.Sub(p.at) < p.ttl {
		return p.ok, p.reason
	}
	p.ok, p.reason = p.probe()
	p.at = now
	p.valid = true
	return p.ok, p.reason
}

// readSwapUsedGB 用真实 sysctl 读已用 swap；命令缺失或解析失败返回 ok=false。
func readSwapUsedGB() (float64, bool) {
	out, err := exec.Command("sysctl", "-n", "vm.swapusage").Output()
	if err != nil {
		return 0, false
	}
	return parseSwapUsedGB(string(out))
}

// readMemFreePercent 用真实 memory_pressure 读可用内存百分比；命令缺失或解析失败返回 ok=false。
func readMemFreePercent() (int, bool) {
	out, err := exec.Command("memory_pressure").Output()
	if err != nil {
		return 0, false
	}
	return parseMemFreePercent(string(out))
}

// decideResources 是资源层的纯判定：swap 超阈值或可用内存低于阈值即不放行；探不到的量不参与判断。
func decideResources(th ResourceThresholds, swapGB float64, haveSwap bool, memPct int, haveMem bool) (bool, string) {
	th = th.normalized()
	if haveSwap && swapGB > th.SwapLimitGB {
		return false, fmt.Sprintf("swap 占用 %.1fG，超过 %.1fG 阈值", swapGB, th.SwapLimitGB)
	}
	if haveMem && memPct < th.MinMemFreePct {
		return false, fmt.Sprintf("可用内存 %d%%，低于 %d%% 阈值", memPct, th.MinMemFreePct)
	}
	return true, ""
}

// parseSwapUsedGB 从 vm.swapusage 输出里取 used 并换算成 GB。
// 形如：total = 3072.00M  used = 1759.81M  free = 1312.19M
func parseSwapUsedGB(out string) (float64, bool) {
	const marker = "used ="
	i := strings.Index(out, marker)
	if i < 0 {
		return 0, false
	}
	fields := strings.Fields(out[i+len(marker):])
	if len(fields) == 0 {
		return 0, false
	}
	return parseSizeGB(fields[0])
}

// parseSizeGB 把 "1234.5M" / "512K" / "2G" 这类带单位的大小换算成 GB。
func parseSizeGB(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if len(s) < 2 {
		return 0, false
	}
	v, err := strconv.ParseFloat(s[:len(s)-1], 64)
	if err != nil {
		return 0, false
	}
	switch s[len(s)-1] {
	case 'K', 'k':
		return v / (1024 * 1024), true
	case 'M', 'm':
		return v / 1024, true
	case 'G', 'g':
		return v, true
	default:
		return 0, false
	}
}

// parseMemFreePercent 从 memory_pressure 输出取「System-wide memory free percentage: NN%」。
func parseMemFreePercent(out string) (int, bool) {
	const marker = "free percentage:"
	i := strings.Index(out, marker)
	if i < 0 {
		return 0, false
	}
	line := strings.SplitN(strings.TrimSpace(out[i+len(marker):]), "\n", 2)[0]
	line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), "%"))
	n, err := strconv.Atoi(line)
	if err != nil {
		return 0, false
	}
	return n, true
}
