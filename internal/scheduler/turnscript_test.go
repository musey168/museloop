package scheduler

import (
	"context"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
)

// turnScriptDriver 按回合序号给假 driver 换一份干活脚本。
//
// 派工主流程从 #114 起每次至少两个回合：第 1 回合干活，第 2 回合是第一层自审（#111），
// 之后才是门禁回灌等续跑。既有闭环用例的「干活脚本」只该在第 1 回合跑，
// 否则自审回合会再提交一次（无改动可提交）而报错。
// 这里只包 RunTurn 按回合切脚本，其余行为原样透传，不改 driver 契约、不改判定语义。
type turnScriptDriver struct {
	*harnesstest.Fake
	turn int
	// byTurn 按回合序号（从 1 起）指定脚本；未指定的回合不跑脚本（自审回合只需正常完成）。
	byTurn map[int]func(ws string) error
}

// newTurnScriptDriver 造一个按回合切脚本的假 driver；first 是第 1 回合（干活）的脚本。
func newTurnScriptDriver(first func(ws string) error) *turnScriptDriver {
	return &turnScriptDriver{Fake: harnesstest.New(), byTurn: map[int]func(string) error{1: first}}
}

// onTurn 追加某个回合序号的脚本（如门禁回灌后的第 3 回合）。
func (d *turnScriptDriver) onTurn(turn int, fn func(ws string) error) *turnScriptDriver {
	d.byTurn[turn] = fn
	return d
}

func (d *turnScriptDriver) RunTurn(ctx context.Context, th harness.Thread, p harness.RunTurnParams) (harness.TurnResult, error) {
	d.turn++
	d.Fake.OnTurn = d.byTurn[d.turn]
	return d.Fake.RunTurn(ctx, th, p)
}
