package scheduler

// 本文件是 #120 人工门在调度侧的接线适配层（形状同 #113 review_wire.go）：
//   - gateRerunner：把 flow.Runner 的续跑注入件接到 #110 continueTurn——
//     人写的补充说明（flow 层已原样拼进 prompt）在干活 agent 的原线程续跑一回合，
//     新回合独立一行 runs（turn_seq 递增），线程不变、工作区不变。
//
// 只做「接线」：门的三答复路由都在 internal/flow/gate.go，本文件不重复判定。
// 主流程挂接（loop.go / runone.go / verify_flow.go）归接线收尾（#114 域），本文件不改它们。

import (
	"context"
	"fmt"

	"github.com/musey168/museloop/internal/flow"
	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/store"
)

// gateRerunner 把「补充上下文重跑」接到通用续跑入口：原线程、原工作区、新回合行。
type gateRerunner struct {
	cfg    RunOneConfig
	drv    harness.Driver
	d      store.IssueDetail
	wsPath string
	thread harness.Thread // 干活的原线程
}

// Rerun 实现 flow.RerunFunc：prompt 里人的说明原样在内（flow 层拼好），这里不改一字。
func (g *gateRerunner) Rerun(ctx context.Context, issueID string, node flow.Node, prompt string) (flow.AgentResult, error) {
	if issueID != g.d.ID {
		return flow.AgentResult{}, fmt.Errorf("续跑器绑定工单 %s，收到 %s", g.d.ID, issueID)
	}
	runID, res, err := g.cfg.continueTurn(ctx, g.drv, g.d, g.wsPath, g.thread, prompt)
	if err != nil {
		return flow.AgentResult{RunID: runID, ThreadID: g.thread.ID}, err
	}
	return flow.AgentResult{RunID: runID, ThreadID: res.ThreadID}, nil
}

// buildGateRerunner 组装人工门续跑注入件：绑定当前票的 driver / 工作区 / 原线程。
// 最终由主流程在派工产出后构造（接线收尾），本函数独立可测。
func (cfg RunOneConfig) buildGateRerunner(drv harness.Driver, d store.IssueDetail, wsPath string, thread harness.Thread) flow.RerunFunc {
	g := &gateRerunner{cfg: cfg, drv: drv, d: d, wsPath: wsPath, thread: thread}
	return g.Rerun
}
