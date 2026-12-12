package flow

// 本文件是 #120 人工门的推进引擎：走到人工门就停（票 waiting_human + 入收件箱），
// 人的三种答复一等公民——批准放行、补充上下文重跑（说明原样进下一回合）、打回上游（重置下游）。
// agent 全程不等待输入：agent 节点执行由调用方注入的 Execute 完成（审批默认 never-ask，
// 需要人时只走人工门 + 收件箱，不在 agent 侧阻塞）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/musey168/museloop/internal/store"
)

// ErrNotWaiting 表示流程当前没有停在人工门，不能按人工答复推进。
var ErrNotWaiting = errors.New("流程没有停在人工门，不能按人工答复推进")

// defaultHolder 是推进引擎自己认领工单时的持有人标识（续跑期间占住票，防主循环重复派工）。
const defaultHolder = "flow"

// AgentResult 是一次 agent 节点执行 / 续跑的产出：回合运行行与本回合文本输出。
type AgentResult struct {
	RunID    string
	Text     string
	ThreadID string
}

// ExecuteFunc 执行一个 agent 节点（派工干活）。调度层注入：跑通一张票的既有主干。
// redo 非空表示这次是打回后的重做，内容是人的打回说明原文，注入方把它原样带进 agent 回合。
type ExecuteFunc func(ctx context.Context, issueID string, node Node, redo string) (AgentResult, error)

// RerunFunc 在 agent 的原线程上续跑一个回合（#110 continueTurn 的注入形状）。
// node 是这次续跑针对的 agent 节点（门前最近的上游 agent / 打回目标），prompt 里人的说明原样在内。
type RerunFunc func(ctx context.Context, issueID string, node Node, prompt string) (AgentResult, error)

// Runner 把一条流程定义在一张工单上推进。Execute / Rerun 可注入，
// 主流程挂接（loop.go / runone.go）归接线收尾，本类型独立可测。
type Runner struct {
	Flow  Flow
	Store *store.Store
	// Execute 执行 agent 节点；nil 表示 agent 节点由外部既有主干执行（Advance 走到 agent 节点即停，幂等）。
	Execute ExecuteFunc
	// Rerun 在原线程续跑；nil 时「补充上下文重跑」报错（不静默丢说明），
	// 「打回」走重新派工路径（重置后由既有主干重新认领执行）。
	Rerun RerunFunc
	// Holder 是续跑期间认领工单的持有人标识；空用 flow。
	Holder string
}

// NewRunner 校验流程定义并建 Runner。
func NewRunner(f Flow, st *store.Store) (*Runner, error) {
	if st == nil {
		return nil, fmt.Errorf("缺少 Store")
	}
	if err := f.validate(); err != nil {
		return nil, err
	}
	return &Runner{Flow: f, Store: st}, nil
}

// Advance 把流程往前推：当前是 agent 节点且注入了 Execute 则执行；走到人工门就停——
// 票推进 waiting_human 并入收件箱（EnqueueInbox 同门幂等），返回停下时的状态。
// 停在门上重复调用幂等；流程已终态（done/failed）原样返回。
func (r *Runner) Advance(ctx context.Context, issueID string) (State, error) {
	s, err := r.Load(ctx, issueID)
	if err != nil {
		return State{}, err
	}
	switch s.Phase {
	case PhaseDone, PhaseFailed:
		return s, nil
	case PhaseWaiting:
		return r.stopAtGate(ctx, issueID, s)
	}
	node := r.Flow.Nodes[s.Current]
	if node.Kind == NodeHumanGate {
		return r.stopAtGate(ctx, issueID, s)
	}
	if r.Execute == nil {
		// 未注入执行件：agent 节点由外部既有主干执行，推进停在当前节点（幂等）。
		return s, nil
	}
	if _, err := r.Execute(ctx, issueID, node, s.Redo); err != nil {
		s.Phase = PhaseFailed
		if serr := r.save(ctx, issueID, s, fmt.Sprintf("流程「%s」节点「%s」执行失败：%v", r.Flow.ID, node.ID, err)); serr != nil {
			return State{}, serr
		}
		return s, fmt.Errorf("流程「%s」节点「%s」执行失败：%w", r.Flow.ID, node.ID, err)
	}
	return r.completeNode(ctx, issueID, s)
}

// completeNode 把当前节点标记完成并继续推：下一个是门就停，是 agent 就交给注入件（没有则停下等外部主干）。
// 全部节点完成时票收敛 done（DecideInbox 批准路径已落 done 则保持）；停在门上由 stopAtGate 收敛 waiting_human。
func (r *Runner) completeNode(ctx context.Context, issueID string, s State) (State, error) {
	node := r.Flow.Nodes[s.Current]
	s.Current++
	s.Redo = ""
	if s.Current >= len(r.Flow.Nodes) {
		s.Phase = PhaseDone
		if err := r.markDone(ctx, issueID); err != nil {
			return State{}, err
		}
		if err := r.save(ctx, issueID, s, fmt.Sprintf("流程「%s」全部节点完成", r.Flow.ID)); err != nil {
			return State{}, err
		}
		return s, nil
	}
	s.Phase = PhaseRunning
	if err := r.save(ctx, issueID, s, fmt.Sprintf("流程「%s」节点「%s」完成，继续「%s」",
		r.Flow.ID, node.ID, r.Flow.Nodes[s.Current].ID)); err != nil {
		return State{}, err
	}
	return r.Advance(ctx, issueID)
}

// markDone 把走完全流程的票收敛 done（已 done 则无操作），经唯一写入口。
func (r *Runner) markDone(ctx context.Context, issueID string) error {
	d, err := r.Store.GetIssue(ctx, issueID)
	if err != nil {
		return err
	}
	if d.Status == "done" {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return r.Store.Write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "UPDATE issues SET status = 'done', updated_at = ? WHERE id = ?", now, issueID)
		return e
	})
}

// stopAtGate 在人工门停下：票 waiting_human、入收件箱、落快照。
// 入队与票状态推进复用 #119 既有入口（EnqueueInbox 强制 waiting_human、同门幂等）。
func (r *Runner) stopAtGate(ctx context.Context, issueID string, s State) (State, error) {
	node := r.Flow.Nodes[s.Current]
	d, err := r.Store.GetIssue(ctx, issueID)
	if err != nil {
		return State{}, err
	}
	if d.Status != "waiting_human" {
		if err := r.Store.MarkWaitingHuman(ctx, issueID); err != nil {
			return State{}, fmt.Errorf("工单 %s 推进到人工门失败：%w", issueID, err)
		}
	}
	id, err := r.Store.EnqueueInbox(ctx, store.InboxEntry{
		IssueID: issueID,
		Kind:    store.InboxKindHumanGate,
		Prompt:  r.gatePrompt(s.Current),
		Evidence: map[string]any{
			"flow_id": r.Flow.ID, "node_id": node.ID,
			"upstream": r.upstreamIDs(s.Current),
		},
	})
	if err != nil {
		return State{}, fmt.Errorf("工单 %s 入收件箱失败：%w", issueID, err)
	}
	s.Phase = PhaseWaiting
	s.InboxID = id
	if err := r.save(ctx, issueID, s, fmt.Sprintf("流程「%s」停在人工门「%s」，等人确认（收件箱 %s）",
		r.Flow.ID, node.ID, id)); err != nil {
		return State{}, err
	}
	return s, nil
}

func (r *Runner) upstreamIDs(gateIdx int) []string {
	ids := make([]string, 0, gateIdx)
	for i := 0; i < gateIdx; i++ {
		ids = append(ids, r.Flow.Nodes[i].ID)
	}
	return ids
}

// Decide 按收件箱条目的人工答复推进流程（三种答复一等公民）：
//   - approve：过门继续，票不再停在门；
//   - rerun：人的说明原样进 agent 下一回合（消费 inbox_rerun_note，经 Rerun 原线程续跑），
//     重跑完成后同门重新入收件箱等人再确认（票保持 waiting_human，不重新派工）；
//   - reject：退回指定上游 agent 节点重做，该节点及其下游状态重置（Current 回退后下游按位置推导回 pending）。
//
// 答复落库由调用方先走 #119 DecideInbox（条目状态 + 答复 + 票去向 + 事件同一写事务）；
// 本方法只做节点路由，不改收件箱语义。只认当前待处理的那条（State.InboxID），
// 旧条目重复推进、未答复条目、不属于本票的条目都显式报错。
func (r *Runner) Decide(ctx context.Context, issueID, inboxID string) (State, error) {
	s, err := r.Load(ctx, issueID)
	if err != nil {
		return State{}, err
	}
	if s.Phase != PhaseWaiting {
		return State{}, ErrNotWaiting
	}
	item, err := r.inboxItem(ctx, inboxID)
	if err != nil {
		return State{}, err
	}
	if item.IssueID != issueID {
		return State{}, fmt.Errorf("收件箱条目 %s 属于工单 %s，不是 %s", inboxID, item.IssueID, issueID)
	}
	if item.State == store.InboxPending {
		return State{}, fmt.Errorf("收件箱条目 %s 还没答复；先用 musey inbox approve|reject|rerun 处理", inboxID)
	}
	if s.InboxID != item.ID {
		return State{}, fmt.Errorf("收件箱条目 %s 不是流程当前待处理的条目（当前 %s），不能重复推进", inboxID, s.InboxID)
	}
	gate := r.Flow.Nodes[s.Current]
	if gate.Kind != NodeHumanGate {
		return State{}, fmt.Errorf("流程停在 %q 节点，不是人工门，状态不一致", gate.ID)
	}
	switch item.Decision {
	case store.InboxApprove:
		return r.approve(ctx, issueID, s)
	case store.InboxRerun:
		return r.rerun(ctx, issueID, s, item)
	case store.InboxReject:
		return r.reject(ctx, issueID, s, item)
	}
	return State{}, fmt.Errorf("收件箱条目 %s 的答复不合法：%q", inboxID, item.Decision)
}

// approve 过门继续：门完成，推进到下一节点。DecideInbox 已把票落 done（收件箱语义），
// 门后还有 agent 节点时把票退回可派状态（todo）让既有主干继续；没有后续节点则维持 done。
func (r *Runner) approve(ctx context.Context, issueID string, s State) (State, error) {
	gate := r.Flow.Nodes[s.Current]
	s.Current++
	s.InboxID = ""
	if s.Current >= len(r.Flow.Nodes) {
		s.Phase = PhaseDone
		if err := r.save(ctx, issueID, s, fmt.Sprintf("流程「%s」人工门「%s」批准，流程结束", r.Flow.ID, gate.ID)); err != nil {
			return State{}, err
		}
		return s, nil
	}
	s.Phase = PhaseRunning
	if err := r.save(ctx, issueID, s, fmt.Sprintf("流程「%s」人工门「%s」批准，继续「%s」",
		r.Flow.ID, gate.ID, r.Flow.Nodes[s.Current].ID)); err != nil {
		return State{}, err
	}
	if r.Flow.Nodes[s.Current].Kind == NodeAgent {
		if r.Execute == nil {
			// 门后 agent 由外部既有主干执行：退回可派状态，等主干认领。
			if err := r.requeue(ctx, issueID); err != nil {
				return State{}, err
			}
			return s, nil
		}
		// 注入了执行件：认领占住票再执行（防主循环重复派工），成败都释放租约。
		if err := r.claimForRun(ctx, issueID); err != nil {
			return State{}, err
		}
		defer r.releaseAfterRun(ctx, issueID) //nolint:errcheck // 释放失败只记日志，不掩盖推进结果
	}
	return r.Advance(ctx, issueID)
}

// rerun 补充上下文重跑：消费 inbox_rerun_note 的原样说明，经 Rerun 在原线程续跑一回合；
// 门不通过也不退回——重跑完成后流程重新停在同一道门（重新入收件箱），等人再次确认。
func (r *Runner) rerun(ctx context.Context, issueID string, s State, item store.InboxItem) (State, error) {
	note, err := r.rerunNote(ctx, issueID, item.ID)
	if err != nil {
		return State{}, err
	}
	if r.Rerun == nil {
		return State{}, fmt.Errorf("流程「%s」未注入续跑入口（Rerun），无法补充上下文重跑", r.Flow.ID)
	}
	gate := r.Flow.Nodes[s.Current]
	upstream, err := r.Flow.rejectTarget(s.Current)
	if err != nil {
		return State{}, err
	}
	if err := r.rerunTurn(ctx, issueID, &s, r.Flow.Nodes[upstream], rerunPrompt(gate.ID, note)); err != nil {
		return s, err
	}
	if err := r.Store.MarkWaitingHuman(ctx, issueID); err != nil {
		return State{}, fmt.Errorf("工单 %s 重跑后回到人工门失败：%w", issueID, err)
	}
	if err := r.save(ctx, issueID, s, fmt.Sprintf("流程「%s」人工门「%s」补充上下文重跑完成，重新等人确认", r.Flow.ID, gate.ID)); err != nil {
		return State{}, err
	}
	s.InboxID = ""
	return r.stopAtGate(ctx, issueID, s)
}

// reject 打回上游：退回人工门指定的上游 agent 节点重做，该节点及其下游全部重置
// （Current 回退后，下游按位置推导自动回 pending），票退回可派状态（todo）由既有主干
// 重新认领派工重做——打回说明留在快照 Redo 与事件里，注入的 Execute 原样带进重做回合。
// 打回是重新派工（新回合），不是原线程续跑；原线程续跑只属于「补充上下文重跑」。
func (r *Runner) reject(ctx context.Context, issueID string, s State, item store.InboxItem) (State, error) {
	gateIdx := s.Current
	target, err := r.Flow.rejectTarget(gateIdx)
	if err != nil {
		return State{}, err
	}
	gate := r.Flow.Nodes[gateIdx]
	node := r.Flow.Nodes[target]
	note := strings.TrimSpace(item.Note)
	s.Current = target
	s.Phase = PhaseRunning
	s.InboxID = ""
	s.Redo = note
	msg := fmt.Sprintf("流程「%s」人工门「%s」打回，退回「%s」重做，节点「%s」及其下游状态重置",
		r.Flow.ID, gate.ID, node.ID, node.ID)
	if note != "" {
		msg += "；打回说明：" + note
	}
	if err := r.save(ctx, issueID, s, msg); err != nil {
		return State{}, err
	}
	if err := r.requeue(ctx, issueID); err != nil {
		return State{}, err
	}
	return r.Advance(ctx, issueID)
}

// rerunTurn 在原线程续跑一回合：先认领占住票（防主循环重复派工），回合结束（成败都）释放租约，
// 成败语义由调用方收敛。续跑失败落 failed 快照并报错，票回 todo 可再处理。
func (r *Runner) rerunTurn(ctx context.Context, issueID string, s *State, node Node, prompt string) error {
	if err := r.claimForRun(ctx, issueID); err != nil {
		return err
	}
	_, err := r.Rerun(ctx, issueID, node, prompt)
	if err != nil {
		// 失败：释放认领并把票退回 todo 可再处理（复用既有 ReleaseIssue）。
		if _, rerr := r.Store.ReleaseIssue(ctx, issueID); rerr != nil && !errors.Is(rerr, store.ErrNotClaimed) {
			return fmt.Errorf("续跑失败（%v），且释放工单 %s 失败：%w", err, issueID, rerr)
		}
		s.Phase = PhaseFailed
		if serr := r.save(ctx, issueID, *s, fmt.Sprintf("流程「%s」节点「%s」续跑失败：%v", r.Flow.ID, node.ID, err)); serr != nil {
			return serr
		}
		return fmt.Errorf("节点「%s」续跑失败：%w", node.ID, err)
	}
	// 成功：只清租约持有人，票状态由调用方收敛（rerun 回 waiting_human）。
	r.releaseAfterRun(ctx, issueID)
	return nil
}

// claimForRun 在自己执行回合前认领占住票，防主循环把同一张票重复派工。
func (r *Runner) claimForRun(ctx context.Context, issueID string) error {
	holder := strings.TrimSpace(r.Holder)
	if holder == "" {
		holder = defaultHolder
	}
	if _, err := r.Store.ClaimIssue(ctx, issueID, holder, store.DefaultLeaseTTL); err != nil {
		return fmt.Errorf("工单 %s 执行前认领失败：%w", issueID, err)
	}
	return nil
}

// releaseAfterRun 释放自己认领的租约（不动票的终态语义）；失败只记日志，由租约到期兜底。
func (r *Runner) releaseAfterRun(ctx context.Context, issueID string) {
	if err := r.Store.Write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "UPDATE leases SET holder = '', expires_at = ? WHERE issue_id = ?",
			time.Now().UTC().Format(time.RFC3339Nano), issueID)
		return e
	}); err != nil {
		log.Printf("工单 %s 执行后释放租约失败（到期自动回收兜底）：%v", issueID, err)
	}
}

// requeue 把 DecideInbox 落库后的票退回可派状态（todo）：
// 批准（done）与打回（failed）都要重新可派才能被既有主干继续认领执行。
// 有活跃租约走既有 ReleaseIssue；done/failed 无租约时经唯一写入口直接改状态。
func (r *Runner) requeue(ctx context.Context, issueID string) error {
	d, err := r.Store.GetIssue(ctx, issueID)
	if err != nil {
		return err
	}
	switch d.Status {
	case "todo", "claimed", "running":
		return nil
	}
	if _, err := r.Store.ReleaseIssue(ctx, issueID); err != nil {
		if !errors.Is(err, store.ErrNotClaimed) {
			return fmt.Errorf("工单 %s 退回可派状态失败：%w", issueID, err)
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if werr := r.Store.Write(ctx, func(tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "UPDATE issues SET status = 'todo', updated_at = ? WHERE id = ?", now, issueID)
			return e
		}); werr != nil {
			return fmt.Errorf("工单 %s 退回可派状态失败：%w", issueID, werr)
		}
	}
	return nil
}

// rerunNote 取这次答复的原样说明：消费 inbox_rerun_note 事件（#119 落库的 message 即原文）。
// 找不到显式报错，绝不拿别条说明顶替，也绝不摘要或改写。
func (r *Runner) rerunNote(ctx context.Context, issueID, inboxID string) (string, error) {
	events, err := r.Store.ListRunEvents(ctx, issueID)
	if err != nil {
		return "", err
	}
	for i := len(events) - 1; i >= 0; i-- {
		e := events[i]
		if e.Kind != store.RunEventInboxRerunNote {
			continue
		}
		var data struct {
			InboxID string `json:"inbox_id"`
		}
		if err := json.Unmarshal([]byte(e.Data), &data); err != nil {
			return "", fmt.Errorf("解析补充说明事件失败（事件 %d）：%w", e.ID, err)
		}
		if data.InboxID == inboxID {
			return e.Message, nil
		}
	}
	return "", fmt.Errorf("工单 %s 找不到收件箱条目 %s 的补充说明事件（inbox_rerun_note），不能重跑", issueID, inboxID)
}

// rerunPrompt 把人的说明原样拼进下一回合提示词：说明是正文主体，指令只包一层壳。
func rerunPrompt(gateID, note string) string {
	return "人工门「" + gateID + "」选择了「补充上下文重跑」。下面是人写的补充说明（原样，未改写），" +
		"请把它作为最高优先级的上下文，在当前工作区继续完成这张票，并在回复中明确引用这份说明的关键内容：\n\n" + note
}

// inboxItem 按条目 id 取收件箱条目（复用 ListInbox，不改 store）。
func (r *Runner) inboxItem(ctx context.Context, id string) (store.InboxItem, error) {
	items, err := r.Store.ListInbox(ctx, "")
	if err != nil {
		return store.InboxItem{}, err
	}
	for _, it := range items {
		if it.ID == id {
			return it, nil
		}
	}
	return store.InboxItem{}, fmt.Errorf("收件箱条目 %s 不存在：%w", id, store.ErrInboxNotFound)
}
