// Package flow 是阶段二的最小流程模型（#120 人工门）：一条线性节点序列，
// 节点只有两种——agent（派工干活）与 human_gate（停下等人批准）。
// 不引入阶段四的条件路由、扇出与汇合；节点路由用「当前节点下标 + 阶段」的最小可测模型。
//
// 流程状态不新增表：每次状态迁移往 run_events 落一条 flow_state 快照事件，
// 最新一条即当前状态（复用 #119 的 inbox 与既有 run_events，无新迁移）。
// 人工门的三种答复（批准 / 补充上下文重跑 / 打回上游）是一等公民，见 Runner.Decide。
//
// 人工门语义（上游已完成、确认后继续、打回到哪）参考 LoopForge
// internal/domain/approval_reason.go、approvers.go（MIT，读语义，实现自己写）。
package flow

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// 节点类型：阶段二只有派工节点与人工门两种。
const (
	NodeAgent     = "agent"      // 派工节点：agent 在隔离工作区干活
	NodeHumanGate = "human_gate" // 人工门：流程停下等人批准，票进收件箱
)

// 流程阶段（State.Phase）：当前节点正在推进 / 停在人工门 / 整个流程走完 / 推进失败。
const (
	PhaseRunning = "running"
	PhaseWaiting = "waiting_human"
	PhaseDone    = "done"
	PhaseFailed  = "failed"
)

// 节点状态（由「当前下标 + 阶段」推导，不单独存）：
// 当前节点之前一律 done，之后一律 pending——打回把下标退回去，下游状态随之重置。
const (
	NodePending = "pending"
	NodeRunning = "running"
	NodeWaiting = "waiting"
	NodeDone    = "done"
	NodeFailed  = "failed"
)

// RunEventFlowState 是流程状态快照的运行事件类型：最新一条即当前流程状态。
const RunEventFlowState = "flow_state"

// Node 是流程里的一个节点。
type Node struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Prompt 是人工门给人看的确认要求（agent 节点忽略）。
	Prompt string `json:"prompt,omitempty"`
	// RejectTo 是人工门打回的目标上游 agent 节点；空则取最近的上游 agent 节点。
	RejectTo string `json:"reject_to,omitempty"`
}

// Flow 是一条线性流程定义（阶段二最小模型）。定义由调用方注入，
// 状态按工单落 run_events；LOOP 模板与条件路由归阶段四。
type Flow struct {
	ID    string `json:"id"`
	Nodes []Node `json:"nodes"`
}

// validate 校验流程定义：首节点必须是 agent（人工门的重跑/打回都要有上游活可续），
// 节点 ID 唯一、类型合法，人工门的打回目标必须指向它前面的 agent 节点。
func (f Flow) validate() error {
	if strings.TrimSpace(f.ID) == "" {
		return fmt.Errorf("流程缺少 ID")
	}
	if len(f.Nodes) == 0 {
		return fmt.Errorf("流程「%s」没有节点", f.ID)
	}
	seen := map[string]bool{}
	for i, n := range f.Nodes {
		if strings.TrimSpace(n.ID) == "" {
			return fmt.Errorf("流程「%s」第 %d 个节点缺少 ID", f.ID, i+1)
		}
		if seen[n.ID] {
			return fmt.Errorf("流程「%s」节点 ID 重复：%q", f.ID, n.ID)
		}
		seen[n.ID] = true
		switch n.Kind {
		case NodeAgent:
		case NodeHumanGate:
			if i == 0 {
				return fmt.Errorf("流程「%s」首节点必须是 agent，人工门「%s」前要有可续跑/可打回的上游节点", f.ID, n.ID)
			}
			if _, err := f.rejectTarget(i); err != nil {
				return err
			}
		default:
			return fmt.Errorf("流程「%s」节点「%s」类型不合法：%q（阶段二只有 agent / human_gate）", f.ID, n.ID, n.Kind)
		}
	}
	return nil
}

// nodeIndex 按 ID 找节点下标；找不到报错。
func (f Flow) nodeIndex(id string) (int, error) {
	for i, n := range f.Nodes {
		if n.ID == id {
			return i, nil
		}
	}
	return 0, fmt.Errorf("流程「%s」没有节点 %q", f.ID, id)
}

// rejectTarget 解析人工门的打回目标：显式 RejectTo 必须指向它前面的 agent 节点；
// 缺省取最近的上游 agent 节点。语义参考 LoopForge approval_reason.go 的 RejectTo（MIT）。
func (f Flow) rejectTarget(gateIdx int) (int, error) {
	gate := f.Nodes[gateIdx]
	if strings.TrimSpace(gate.RejectTo) != "" {
		idx, err := f.nodeIndex(gate.RejectTo)
		if err != nil {
			return 0, fmt.Errorf("人工门「%s」打回目标不存在：%w", gate.ID, err)
		}
		if idx >= gateIdx || f.Nodes[idx].Kind != NodeAgent {
			return 0, fmt.Errorf("人工门「%s」打回目标 %q 必须是它前面的 agent 节点", gate.ID, gate.RejectTo)
		}
		return idx, nil
	}
	for i := gateIdx - 1; i >= 0; i-- {
		if f.Nodes[i].Kind == NodeAgent {
			return i, nil
		}
	}
	return 0, fmt.Errorf("人工门「%s」前没有可打回的 agent 节点", gate.ID)
}

// State 是流程在一张工单上的当前状态快照（落 run_events 的 data）。
type State struct {
	FlowID  string `json:"flow_id"`
	Current int    `json:"current"`
	Phase   string `json:"phase"`
	InboxID string `json:"inbox_id,omitempty"`
	// Redo 是打回说明原文：打回后重做当前节点时，注入的 Execute 把它原样带进 agent 回合。
	Redo string `json:"redo,omitempty"`
}

// NodeStatus 推导某节点的状态：当前节点之前 done、之后 pending，当前节点随阶段。
// 打回把 Current 退回上游，下游节点因此回到 pending（重置）。
func (r *Runner) NodeStatus(s State, nodeID string) (string, error) {
	idx, err := r.Flow.nodeIndex(nodeID)
	if err != nil {
		return "", err
	}
	switch {
	case idx < s.Current:
		return NodeDone, nil
	case idx > s.Current:
		return NodePending, nil
	}
	switch s.Phase {
	case PhaseRunning:
		return NodeRunning, nil
	case PhaseWaiting:
		return NodeWaiting, nil
	case PhaseDone:
		return NodeDone, nil
	case PhaseFailed:
		return NodeFailed, nil
	}
	return "", fmt.Errorf("流程阶段不合法：%q", s.Phase)
}

// CurrentNode 返回当前节点。
func (r *Runner) CurrentNode(s State) Node { return r.Flow.Nodes[s.Current] }

// Load 读这张工单的最新流程状态；还没启动过则返回初始状态（首节点、running）。
func (r *Runner) Load(ctx context.Context, issueID string) (State, error) {
	events, err := r.Store.ListRunEvents(ctx, issueID)
	if err != nil {
		return State{}, err
	}
	for i := len(events) - 1; i >= 0; i-- {
		if events[i].Kind != RunEventFlowState {
			continue
		}
		var s State
		if err := json.Unmarshal([]byte(events[i].Data), &s); err != nil {
			return State{}, fmt.Errorf("解析流程状态快照失败（事件 %d）：%w", events[i].ID, err)
		}
		if s.FlowID != r.Flow.ID {
			return State{}, fmt.Errorf("工单 %s 的流程是 %q，与当前定义 %q 不一致", issueID, s.FlowID, r.Flow.ID)
		}
		return s, nil
	}
	return State{FlowID: r.Flow.ID, Current: 0, Phase: PhaseRunning}, nil
}

// save 把一次状态迁移落成 flow_state 快照事件（message 给人看，data 给程序读）。
func (r *Runner) save(ctx context.Context, issueID string, s State, message string) error {
	data := map[string]any{"flow_id": s.FlowID, "current": s.Current, "phase": s.Phase}
	if s.InboxID != "" {
		data["inbox_id"] = s.InboxID
	}
	if s.Redo != "" {
		data["redo"] = s.Redo
	}
	return r.Store.AppendRunEvent(ctx, issueID, RunEventFlowState, message, data)
}

// gatePrompt 拼人工门给人看的确认说明：上游已完成、确认后继续什么、打回到哪。
// 语义参考 LoopForge internal/domain/approval_reason.go ApprovalWaitReason（MIT）。
func (r *Runner) gatePrompt(gateIdx int) string {
	gate := r.Flow.Nodes[gateIdx]
	var b strings.Builder
	fmt.Fprintf(&b, "流程「%s」在节点「%s」设置了人工门", r.Flow.ID, gate.ID)
	var upstream []string
	for i := 0; i < gateIdx; i++ {
		upstream = append(upstream, "「"+r.Flow.Nodes[i].ID+"」")
	}
	if len(upstream) > 0 {
		b.WriteString("：" + strings.Join(upstream, "、") + "已完成，请检查结果后确认")
	}
	if gateIdx+1 < len(r.Flow.Nodes) {
		b.WriteString("，确认后继续「" + r.Flow.Nodes[gateIdx+1].ID + "」")
	} else {
		b.WriteString("，确认后流程结束")
	}
	if target, err := r.Flow.rejectTarget(gateIdx); err == nil {
		b.WriteString("；打回可退回「" + r.Flow.Nodes[target].ID + "」重做")
	}
	b.WriteString("。")
	if p := strings.TrimSpace(gate.Prompt); p != "" {
		b.WriteString("确认要求：" + p)
	}
	return b.String()
}
