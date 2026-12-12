package reaction

import (
	"context"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/musey168/museloop/internal/store"
)

// Target 是一次探测的输入：哪张票、哪一类反应、已记的状态与当前时刻。
// 探测器只读外部事实，不改状态；状态由运行时统一写。
type Target struct {
	Issue store.Issue
	Kind  Kind
	State store.Reaction
	Now   time.Time
}

// Observation 是一次探测的结果。
// Hit=false 表示这次没命中（没新事实），按本类周期继续查；
// Hit=true 且 Fingerprint 与上次触发相同时视为同一事实抖动，不重复触发。
// 探测本身出错走 Detect 的 error，那条路径才退避（口径同 Sortie ci_reconcile.go）。
type Observation struct {
	Hit         bool
	Fingerprint string
	Payload     string
	Detail      string
}

// Detector 是一类反应的探测器：每类一个实现（评审 #116、CI #117、冲突/标签 #118 等）。
// Detect 只负责读外部事实，返回是否命中与要喂回 agent 的内容；不写状态、不派工。
type Detector interface {
	Kind() Kind
	Detect(ctx context.Context, t Target) (Observation, error)
}

// FireFunc 是命中后的续跑动作，由调用方注入（主循环把 scheduler 的续跑入口包成它）。
// 返回错误表示这次续跑没跑成，运行时按退避重试，不把这次算成已触发。
type FireFunc func(ctx context.Context, t Target, obs Observation) error

// EscalateFunc 是触发次数用尽后的升级动作（打 needs-human 标签 / 进收件箱），可空。
type EscalateFunc func(ctx context.Context, t Target) error

// Config 是反应运行时的输入。
type Config struct {
	// Store 是唯一状态存储，反应状态全部落 reactions 表。
	Store *store.Store
	// Now 是可注入时钟；nil 用 time.Now().UTC()。
	Now func() time.Time
	// Policies 是各类自己的周期/冷却/上限；缺省的类走默认值，互不影响。
	Policies map[Kind]Policy
	// Fire 是命中后的续跑动作；nil 表示只记状态不真续跑（骨架期与演练用）。
	Fire FireFunc
	// Escalate 是用尽后的升级动作，可空。
	Escalate EscalateFunc
	// BatchLimit 是每类每跳最多处理多少条到期反应；<=0 用默认 100。
	BatchLimit int
	// ReloadFrom 是每跳重读反应配置的入口（#124）。非空时 Pass 每跳先热重载一次：
	// 改完配置下一个 tick 即生效；读失败保留上次可用配置，引擎照常跑。
	ReloadFrom ConfigLoader
}

// Report 是一跳的产出，供日志与指标（#125）读取。
type Report struct {
	Checked   map[Kind]int `json:"checked"`
	Fired     map[Kind]int `json:"fired"`
	Cooldown  map[Kind]int `json:"cooldown"`
	Exhausted map[Kind]int `json:"exhausted"`
	Escalated map[Kind]int `json:"escalated"`
	Errors    map[Kind]int `json:"errors"`
}

func newReport() Report {
	return Report{
		Checked: map[Kind]int{}, Fired: map[Kind]int{}, Cooldown: map[Kind]int{},
		Exhausted: map[Kind]int{}, Escalated: map[Kind]int{}, Errors: map[Kind]int{},
	}
}

// Runtime 是七类反应的运行时：每类一个探测器、各自周期与退避，命中才触发，
// 同票同类有冷却，可按票关停。Tick 由主循环每跳调一次，各类是否到期由自己的 next_check_at 决定。
//
// 并发口径（docs/规格-架构.md 四）：Tick 在调用者 goroutine 上串行跑；探测器可能做网络 IO，
// 因此单个探测器卡住不会拖住别的类——每类各起一条 goroutine，本跳按类收结果。
type Runtime struct {
	store      *store.Store
	now        func() time.Time
	fire       FireFunc
	escalate   EscalateFunc
	batchLimit int
	reloadFrom ConfigLoader

	// 热重载（#124）：policies 整体快照替换，读写同一把 reloadMu，读方永远拿到完整一份。
	// 与下面管探测器的 mu 分开，热重载不与探测器注册互相阻塞。
	reloadMu      sync.RWMutex
	policies      map[Kind]Policy
	lastReloadErr error
	rebuilt       bool

	mu        sync.RWMutex
	detectors map[Kind]Detector
}

// New 构造运行时；缺 Store 直接报错（启动即暴露，不带着坏配置跑）。
func New(c Config) (*Runtime, error) {
	if c.Store == nil {
		return nil, fmt.Errorf("反应运行时缺少状态存储（Store）")
	}
	now := c.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	policies := normalizedPolicies(c.Policies)
	limit := c.BatchLimit
	if limit <= 0 {
		limit = 100
	}
	return &Runtime{
		store:      c.Store,
		now:        now,
		policies:   policies,
		fire:       c.Fire,
		escalate:   c.Escalate,
		batchLimit: limit,
		reloadFrom: c.ReloadFrom,
		detectors:  map[Kind]Detector{},
	}, nil
}

// Register 注册一类反应的探测器；未知类别或重复注册直接报错，不静默覆盖。
func (r *Runtime) Register(d Detector) error {
	if d == nil {
		return fmt.Errorf("注册反应探测器为空")
	}
	k := d.Kind()
	if !ValidKind(k) {
		return fmt.Errorf("未知反应类别 %q（可选 %v）", k, Kinds)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.detectors[k]; ok {
		return fmt.Errorf("反应类别 %q 已注册探测器，不重复注册", k)
	}
	r.detectors[k] = d
	return nil
}

// Watch 登记一张票要盯的反应：逐类建行，首次建行时按交付类型定默认开关（ADR 0020）。
// 已存在的行原样保留：触发次数、冷却与人工改过的开关都不被冲掉（派工收尾与重启重建反复调它）。
func (r *Runtime) Watch(ctx context.Context, iss store.Issue) error {
	now := r.now()
	for _, k := range Kinds {
		if _, err := r.store.EnsureReaction(ctx, iss.ID, string(k), Enabled(iss.WorkType, k), now); err != nil {
			return err
		}
	}
	return nil
}

// Tick 跑一跳：各类各查一次到期列表，各自探测。一类的周期长短、探测器快慢都不影响另一类。
func (r *Runtime) Tick(ctx context.Context) (Report, error) {
	rep := newReport()
	now := r.now()

	r.mu.RLock()
	kinds := make([]Kind, 0, len(r.detectors))
	for k := range r.detectors {
		kinds = append(kinds, k)
	}
	r.mu.RUnlock()
	sort.Slice(kinds, func(i, j int) bool { return kindOrder(kinds[i]) < kindOrder(kinds[j]) })

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, k := range kinds {
		wg.Add(1)
		go func(kind Kind) {
			defer wg.Done()
			if err := r.tickKind(ctx, kind, now, &mu, rep); err != nil {
				log.Printf("反应 %s 本轮检查失败：%v", kind, err)
			}
		}(k)
	}
	wg.Wait()
	return rep, nil
}

// tickKind 处理一类到期的反应：逐条探测 → 冷却/指纹去重 → 触发或用尽/升级 → 记下次检查时间。
// 单条出错只跳过这条并计数，不影响同类其他票、更不影响别的类。
func (r *Runtime) tickKind(ctx context.Context, kind Kind, now time.Time, mu *sync.Mutex, rep Report) error {
	due, err := r.store.ListDueReactions(ctx, string(kind), now, r.batchLimit)
	if err != nil {
		return err
	}
	if len(due) == 0 {
		return nil
	}
	r.mu.RLock()
	det := r.detectors[kind]
	r.mu.RUnlock()
	policy := r.policyFor(kind)

	for _, rec := range due {
		iss, err := r.store.GetIssue(ctx, rec.IssueID)
		if err != nil {
			log.Printf("反应 %s 读工单 %s 失败（本条跳过）：%v", kind, rec.IssueID, err)
			mu.Lock()
			rep.Errors[kind]++
			mu.Unlock()
			continue
		}
		// 票已收尾就不再盯它：否则会对已关票每跳白打平台 API。
		if terminalIssue(iss.Status) {
			continue
		}
		target := Target{Issue: iss.Issue, Kind: kind, State: rec, Now: now}
		obs, err := det.Detect(ctx, target)
		if err != nil {
			failures := rec.PollFailures + 1
			next := now.Add(backoff(failures, policy.Interval, policy.BackoffMax))
			if werr := r.store.NoteReactionCheck(ctx, rec.IssueID, string(kind), now, next, failures); werr != nil {
				log.Printf("反应 %s 记录探测失败：%v", kind, werr)
			}
			log.Printf("反应 %s 探测工单 %s 失败，%.0f 秒后重试：%v", kind, rec.IssueID, next.Sub(now).Seconds(), err)
			mu.Lock()
			rep.Checked[kind]++
			rep.Errors[kind]++
			mu.Unlock()
			continue
		}
		mu.Lock()
		rep.Checked[kind]++
		mu.Unlock()
		r.settle(ctx, target, obs, policy, mu, rep)
	}
	return nil
}

// settle 把一次探测结果收敛成状态：没命中就退避；命中但同一事实或在冷却期内就不重复触发；
// 否则触发续跑，次数到顶置用尽并按需升级。
func (r *Runtime) settle(ctx context.Context, t Target, obs Observation, policy Policy, mu *sync.Mutex, rep Report) {
	kind, rec, now := t.Kind, t.State, t.Now
	if !obs.Hit {
		next := now.Add(policy.Interval)
		if err := r.store.NoteReactionCheck(ctx, rec.IssueID, string(kind), now, next, 0); err != nil {
			log.Printf("反应 %s 记录检查时间失败：%v", kind, err)
		}
		return
	}
	// 同一事实抖动：上次触发用的就是这个指纹，不重复续跑（冷却之外的第二道闸）。
	if obs.Fingerprint != "" && obs.Fingerprint == rec.FiredFingerprint {
		next := now.Add(policy.Interval)
		if err := r.store.NoteReactionCheck(ctx, rec.IssueID, string(kind), now, next, 0); err != nil {
			log.Printf("反应 %s 记录检查时间失败：%v", kind, err)
		}
		mu.Lock()
		rep.Cooldown[kind]++
		mu.Unlock()
		return
	}
	// 冷却期内同类再次出现：不重复触发，等冷却结束再看。
	if now.Before(rec.CooldownUntil) {
		next := rec.CooldownUntil
		if err := r.store.NoteReactionCheck(ctx, rec.IssueID, string(kind), now, next, 0); err != nil {
			log.Printf("反应 %s 记录冷却失败：%v", kind, err)
		}
		log.Printf("反应 %s 工单 %s 命中但在冷却期内（至 %s），本次不触发", kind, rec.IssueID, rec.CooldownUntil.Format(time.RFC3339))
		mu.Lock()
		rep.Cooldown[kind]++
		mu.Unlock()
		return
	}
	// 次数用尽：不再自动续跑，置 exhausted 并按需升级。
	if rec.Attempts >= policy.MaxAttempts {
		r.exhaust(ctx, t, policy, mu, rep)
		return
	}
	if r.fire != nil {
		if err := r.fire(ctx, t, obs); err != nil {
			failures := rec.PollFailures + 1
			next := now.Add(backoff(failures, policy.Interval, policy.BackoffMax))
			if werr := r.store.NoteReactionCheck(ctx, rec.IssueID, string(kind), now, next, failures); werr != nil {
				log.Printf("反应 %s 记录续跑失败：%v", kind, werr)
			}
			log.Printf("反应 %s 工单 %s 续跑未成，稍后重试：%v", kind, rec.IssueID, err)
			mu.Lock()
			rep.Errors[kind]++
			mu.Unlock()
			return
		}
	}
	attempts := rec.Attempts + 1
	fire := store.ReactionFire{
		At: now, Attempts: attempts, Fingerprint: obs.Fingerprint, Payload: obs.Payload,
		CooldownUntil: now.Add(policy.Cooldown), NextCheckAt: now.Add(maxDuration(policy.Interval, policy.Cooldown)),
	}
	if err := r.store.MarkReactionFired(ctx, rec.IssueID, string(kind), fire); err != nil {
		log.Printf("反应 %s 记录触发失败：%v", kind, err)
		mu.Lock()
		rep.Errors[kind]++
		mu.Unlock()
		return
	}
	log.Printf("反应 %s 工单 %s 第 %d 次触发续跑：%s", kind, rec.IssueID, attempts, obs.Detail)
	mu.Lock()
	rep.Fired[kind]++
	mu.Unlock()

	if attempts >= policy.MaxAttempts {
		// 用刚落的行去收敛：升级动作要看到本次触发后的真实次数与状态，不能用触发前的旧快照。
		fresh, ok, err := r.store.GetReaction(ctx, rec.IssueID, string(kind))
		if err != nil || !ok {
			log.Printf("反应 %s 读回触发后的状态失败（本轮不收敛用尽）：%v", kind, err)
			return
		}
		t.State = fresh
		r.exhaust(ctx, t, policy, mu, rep)
	}
}

// exhaust 把一类反应收敛到用尽：先置 exhausted，再按注入的升级动作转 escalated。
func (r *Runtime) exhaust(ctx context.Context, t Target, policy Policy, mu *sync.Mutex, rep Report) {
	kind, rec := t.Kind, t.State
	if rec.State != store.ReactionExhausted && rec.State != store.ReactionEscalated {
		if err := r.store.SetReactionState(ctx, rec.IssueID, string(kind), store.ReactionExhausted,
			fmt.Sprintf("已触发 %d 次，达到上限 %d", rec.Attempts, policy.MaxAttempts)); err != nil {
			log.Printf("反应 %s 置用尽失败：%v", kind, err)
			return
		}
		mu.Lock()
		rep.Exhausted[kind]++
		mu.Unlock()
	}
	if r.escalate == nil {
		return
	}
	if rec.State == store.ReactionEscalated {
		return
	}
	if err := r.escalate(ctx, t); err != nil {
		log.Printf("反应 %s 工单 %s 升级失败：%v", kind, rec.IssueID, err)
		mu.Lock()
		rep.Errors[kind]++
		mu.Unlock()
		return
	}
	if err := r.store.SetReactionState(ctx, rec.IssueID, string(kind), store.ReactionEscalated,
		"次数用尽，已升级交给人"); err != nil {
		log.Printf("反应 %s 置升级失败：%v", kind, err)
		return
	}
	log.Printf("反应 %s 工单 %s 次数用尽，已升级交给人", kind, rec.IssueID)
	mu.Lock()
	rep.Escalated[kind]++
	mu.Unlock()
}

// kindOrder 给类别一个稳定顺序，让每跳的日志与报表顺序固定。
func kindOrder(k Kind) int {
	for i, known := range Kinds {
		if k == known {
			return i
		}
	}
	return len(Kinds)
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}

// terminalIssue 判定工单是否已收尾（docs/规格-数据表.md · issues.status）。
// failed 不算收尾：失败票仍可能被评审/CI 反馈拉回来修。
func terminalIssue(status string) bool {
	switch status {
	case "done", "closed":
		return true
	default:
		return false
	}
}
