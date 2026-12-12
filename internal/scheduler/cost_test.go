package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/musey168/museloop/internal/harness"
	"github.com/musey168/museloop/internal/harness/harnesstest"
	"github.com/musey168/museloop/internal/model"
	"github.com/musey168/museloop/internal/pricing"
	"github.com/musey168/museloop/internal/store"
)

// readRaw 打开同一个真实库文件的只读连接，用于核对账本原始行（不新增 store 读 API）。
func readRaw(t *testing.T, st *store.Store) *sql.DB {
	t.Helper()
	raw, err := sql.Open("sqlite", st.Path())
	if err != nil {
		t.Fatalf("打开只读连接失败：%v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	return raw
}

// writeCostTable 写一份真实磁盘价格表文件（非 mock）。
func writeCostTable(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "models.json")
	body := `{
  "version": "test-2026-12-12",
  "updated_at": "2026-12-12T00:00:00Z",
  "usd_cny_rate": 7.2,
  "usd_cny_rate_source": "测试用",
  "models": { "MiniMax-M2.7-highspeed": { "input_usd_per_mtok": 3, "output_usd_per_mtok": 12 } }
}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("写价格表失败：%v", err)
	}
	return path
}

// 真链路：回合用量 → RecordTurnCost（真价格表算钱）→ 真 SQLite 账本 → 项目日/月聚合。
func TestRecordTurnCostUsageToLedgerToAggregate(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	if _, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "1", Title: "成本票", State: "todo", Labels: []string{}, Extra: map[string]any{}},
		Source: "file", ProjectID: "p1",
	}); err != nil {
		t.Fatalf("造工单失败：%v", err)
	}
	tbl, err := pricing.Load(writeCostTable(t))
	if err != nil {
		t.Fatalf("加载价格表失败：%v", err)
	}

	usage := harness.Usage{InputTokens: 1_000_000, OutputTokens: 500_000}
	sum, err := RecordTurnCost(ctx, st, tbl, "file:1", "", "MiniMax-M2.7-highspeed", usage)
	if err != nil {
		t.Fatalf("回合落账失败：%v", err)
	}
	if !approxCost(sum.USD, 9) || !approxCost(sum.CNY, 64.8) {
		t.Fatalf("本回合成本应为 9 USD / 64.8 CNY，得到 %v / %v", sum.USD, sum.CNY)
	}

	// 账本里要留下价格表版本与 token 明细。
	var ver string
	var tin, tout int
	if err := readRaw(t, st).QueryRowContext(ctx,
		"SELECT pricing_version, tokens_in, tokens_out FROM costs WHERE issue_id = ?", "file:1").
		Scan(&ver, &tin, &tout); err != nil {
		t.Fatalf("读回账本失败：%v", err)
	}
	if ver != "test-2026-12-12" || tin != 1_000_000 || tout != 500_000 {
		t.Fatalf("账本明细不对：ver=%q in=%d out=%d", ver, tin, tout)
	}

	now := time.Now().UTC()
	daily, err := st.ProjectDailyCost(ctx, "p1", now)
	if err != nil {
		t.Fatalf("日聚合失败：%v", err)
	}
	monthly, err := st.ProjectMonthlyCost(ctx, "p1", now)
	if err != nil {
		t.Fatalf("月聚合失败：%v", err)
	}
	if !approxCost(daily.USD, 9) || !approxCost(daily.CNY, 64.8) || !approxCost(monthly.USD, 9) {
		t.Fatalf("项目日/月聚合应为 9 USD，得到 日 %v/%v 月 %v", daily.USD, daily.CNY, monthly.USD)
	}
	t.Logf("从用量到账本到聚合：本回合 %v USD/%v CNY；p1 日 %v USD，月 %v USD；版本 %s",
		sum.USD, sum.CNY, daily.USD, monthly.USD, ver)
}

// 缺价时接缝仍把 token 用量落账（成本记 0、版本标 price_missing），并把可复算的缺价错误返回，
// 绝不把缺价吞成「0 元成功」。
func TestRecordTurnCostMissingPriceStillRecordsTokens(t *testing.T) {
	ctx := context.Background()
	st := openStore(t)
	if _, err := st.UpsertIssue(ctx, store.IssueInput{
		Ticket: model.Ticket{ID: "1", Title: "成本票", State: "todo", Labels: []string{}, Extra: map[string]any{}},
		Source: "file", ProjectID: "p1",
	}); err != nil {
		t.Fatalf("造工单失败：%v", err)
	}
	tbl, err := pricing.Load(writeCostTable(t))
	if err != nil {
		t.Fatalf("加载价格表失败：%v", err)
	}
	sum, err := RecordTurnCost(ctx, st, tbl, "file:1", "", "不存在的模型", harness.Usage{InputTokens: 10, OutputTokens: 5})
	if err == nil {
		t.Fatalf("缺价应报错")
	}
	if !errors.Is(err, ErrPriceMissing) {
		t.Fatalf("缺价错误应是 ErrPriceMissing，得到 %v", err)
	}
	if !strings.Contains(err.Error(), "价格表缺") || !strings.Contains(err.Error(), "无法核算成本") {
		t.Fatalf("缺价错误应点明「价格表缺 <model>，无法核算成本」，得到 %v", err)
	}
	if sum.USD != 0 || sum.CNY != 0 {
		t.Fatalf("缺价不应给出非零成本，得到 %v / %v", sum.USD, sum.CNY)
	}
	// token 用量必须落账（一行），成本记 0，版本标记 price_missing。
	var n, tin, tout int
	var usd float64
	var ver string
	if err := readRaw(t, st).QueryRowContext(ctx,
		"SELECT tokens_in, tokens_out, cost_usd, pricing_version FROM costs WHERE issue_id = ?", "file:1").
		Scan(&tin, &tout, &usd, &ver); err != nil {
		t.Fatalf("缺价时 token 也应落账，读回失败：%v", err)
	}
	if tin != 10 || tout != 5 {
		t.Fatalf("缺价时 token 用量应为 10/5，得到 %d/%d", tin, tout)
	}
	if usd != 0 {
		t.Fatalf("缺价时记录成本应为 0，得到 %v", usd)
	}
	if !strings.HasPrefix(ver, "price_missing") {
		t.Fatalf("缺价记录的定价版本应标 price_missing，得到 %q", ver)
	}
	if err := readRaw(t, st).QueryRowContext(ctx, "SELECT COUNT(*) FROM costs").Scan(&n); err != nil {
		t.Fatalf("统计账本失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("缺价应恰好落一行 token 账，得到 %d 条", n)
	}
}

// loadTableForTest 直接解析一段价格表 JSON，返回可用作 cfg.Pricing 的表。
func loadTableForTest(t *testing.T, body string) *pricing.Table {
	t.Helper()
	tbl, err := pricing.Parse([]byte(body))
	if err != nil {
		t.Fatalf("解析价格表失败：%v", err)
	}
	return tbl
}

// missingModelTable 是一张不含当前测试模型（MiniMax-M2.7-highspeed）的价格表。
func missingModelTable(t *testing.T) *pricing.Table {
	return loadTableForTest(t, `{
  "version": "t-缺价", "updated_at": "2026-12-12T00:00:00Z",
  "usd_cny_rate": 7.2, "usd_cny_rate_source": "测试用",
  "models": { "other-model": { "input_usd_per_mtok": 1, "output_usd_per_mtok": 2 } }
}`)
}

// writeHandoffOnTurn 返回一个假 driver 的 OnTurn：在回合内写出合格代码交接（真实文件，非 mock）。
func writeHandoffOnTurn(pr int, branch string) func(string) error {
	return func(ws string) error {
		if err := os.MkdirAll(filepath.Join(ws, ".museloop"), 0o755); err != nil {
			return err
		}
		h := fmt.Sprintf(`{"pr_number":%d,"repo":"https://example.com/museloop/e2e.git","branch":%q}`, pr, branch)
		return os.WriteFile(filepath.Join(ws, ".museloop", "handoff.json"), []byte(h), 0o644)
	}
}

// soleCostRow 读某工单唯一一条成本账，返回 (tokens_in, tokens_out, cost_usd, pricing_version)。
// 只适用于「只跑了一个回合」的场景；多回合（如带自审的成功派工）用 costTotals。
func soleCostRow(t *testing.T, st *store.Store, issueID string) (int, int, float64, string) {
	t.Helper()
	var n, tin, tout int
	var usd float64
	var ver string
	if err := readRaw(t, st).QueryRowContext(context.Background(),
		"SELECT tokens_in, tokens_out, cost_usd, pricing_version FROM costs WHERE issue_id = ?", issueID).
		Scan(&tin, &tout, &usd, &ver); err != nil {
		t.Fatalf("读成本账失败（应有一行）：%v", err)
	}
	if err := readRaw(t, st).QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM costs WHERE issue_id = ?", issueID).Scan(&n); err != nil {
		t.Fatalf("统计成本账失败：%v", err)
	}
	if n != 1 {
		t.Fatalf("工单 %s 应恰好一条成本账，得到 %d 条", issueID, n)
	}
	return tin, tout, usd, ver
}

// costTotals 汇总某工单全部回合的成本账，返回 (回合数, tokens_in 合计, tokens_out 合计, usd 合计, 首行定价版本)。
// 每个回合一行账（#110），成功派工含干活与自审两个回合（#114）。
func costTotals(t *testing.T, st *store.Store, issueID string) (int, int, int, float64, string) {
	t.Helper()
	var n, tin, tout int
	var usd float64
	var ver string
	if err := readRaw(t, st).QueryRowContext(context.Background(),
		`SELECT COUNT(*), COALESCE(SUM(tokens_in),0), COALESCE(SUM(tokens_out),0), COALESCE(SUM(cost_usd),0), MIN(pricing_version)
		 FROM costs WHERE issue_id = ?`, issueID).
		Scan(&n, &tin, &tout, &usd, &ver); err != nil {
		t.Fatalf("汇总成本账失败：%v", err)
	}
	if n == 0 {
		t.Fatalf("工单 %s 应有成本账，实际 0 行", issueID)
	}
	return n, tin, tout, usd, ver
}

// hasEvent 判定某工单是否有一条指定 kind 且消息含 sub 的运行事件。
func hasEvent(t *testing.T, st *store.Store, issueID, kind, sub string) bool {
	t.Helper()
	events, err := st.ListRunEvents(context.Background(), issueID)
	if err != nil {
		t.Fatalf("查运行事件失败：%v", err)
	}
	for _, e := range events {
		if e.Kind == kind && strings.Contains(e.Message, sub) {
			return true
		}
	}
	return false
}

// 缺价 + USD 预算：回合必须显式失败，原因可见（价格表缺 <model>，无法核算成本），
// 且 token 用量仍落账（成本记 0、版本标 price_missing），不留超支盲区。
func TestDispatchMissingPriceWithUSDBudgetFails(t *testing.T) {
	ctx := context.Background()
	fx := newDispatchFixture(t, func() harness.Driver {
		f := harnesstest.New()
		f.Usage = harness.Usage{InputTokens: 1234, OutputTokens: 567}
		return f
	})
	fx.cfg.Pricing = missingModelTable(t)
	fx.cfg.Brake = NewCostBrake(fx.st, BudgetLimits{DailyUSD: 100})

	_, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"})
	if err == nil {
		t.Fatalf("缺价且有 USD 预算时回合应显式失败，却成功了")
	}
	if !strings.Contains(err.Error(), "价格表缺") || !strings.Contains(err.Error(), "无法核算成本") {
		t.Fatalf("失败原因应可见「价格表缺 <model>，无法核算成本」，得到：%v", err)
	}
	if tin, tout, usd, ver := soleCostRow(t, fx.st, "file:76"); tin != 1234 || tout != 567 || usd != 0 || !strings.HasPrefix(ver, "price_missing") {
		t.Fatalf("缺价时 token 仍应落账、成本记 0、版本标 price_missing；得到 in=%d out=%d usd=%v ver=%q", tin, tout, usd, ver)
	}
	if !hasEvent(t, fx.st, "file:76", store.RunEventPriceMissing, "价格表缺") {
		t.Fatalf("应留一条 price_missing 事件说明缺价原因")
	}
	gi, gerr := fx.st.GetIssue(ctx, "file:76")
	if gerr != nil {
		t.Fatalf("查工单失败：%v", gerr)
	}
	if gi.Status != "failed" {
		t.Fatalf("缺价且有 USD 预算时票应显式失败（阻断重试，避免持续超支），得到 %q", gi.Status)
	}
	t.Logf("缺价 + USD 预算：回合显式失败（%v），token 已落账（0 成本、price_missing 版本）", err)
}

// 缺价且无 USD 预算：记录 price_missing 事件后继续；token 仍落账，token 口径的刹车仍可用。
func TestDispatchMissingPriceNoBudgetRecordsTokensAndContinues(t *testing.T) {
	ctx := context.Background()
	fx := newDispatchFixture(t, func() harness.Driver {
		f := harnesstest.New()
		f.Usage = harness.Usage{InputTokens: 2000, OutputTokens: 800}
		f.OnTurn = writeHandoffOnTurn(76, "feat-76")
		return f
	})
	fx.cfg.Pricing = missingModelTable(t)
	// 不接刹车：无任何 USD 预算。

	rep, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"})
	if err != nil {
		t.Fatalf("缺价无预算不应阻断回合，得到：%v", err)
	}
	if rep.Result == nil {
		t.Fatalf("缺价无预算时回合应照常跑通到待确认")
	}
	// 两个回合各一行账（干活 + 自审），每回合 2000/800。
	if n, tin, tout, usd, ver := costTotals(t, fx.st, "file:76"); n != 2 || tin != 4000 || tout != 1600 || usd != 0 || !strings.HasPrefix(ver, "price_missing") {
		t.Fatalf("缺价无预算时每回合 token 都应落账（成本 0、price_missing 版本）；得到 行数=%d in=%d out=%d usd=%v ver=%q", n, tin, tout, usd, ver)
	}
	if !hasEvent(t, fx.st, "file:76", store.RunEventPriceMissing, "价格表缺") {
		t.Fatalf("应留一条 price_missing 事件，缺价不静默")
	}
	u, err := fx.st.IssueCost(ctx, "file:76")
	if err != nil {
		t.Fatalf("读单票累计成本失败：%v", err)
	}
	if u.Tokens != 5600 {
		t.Fatalf("单票累计 token 应为 5600（两回合各 2800，token 刹车口径），得到 %d", u.Tokens)
	}
	gi, err := fx.st.GetIssue(ctx, "file:76")
	if err != nil {
		t.Fatalf("查工单失败：%v", err)
	}
	if gi.Status != "waiting_human" {
		t.Fatalf("缺价无预算时票应推进到 waiting_human，得到 %q", gi.Status)
	}
	t.Logf("缺价无预算：回合照常跑通，两回合共落账 5600 token，price_missing 事件已记")
}

// 失败回合只要拿到 usage 也要记账（不再只记正常完成/续跑）。
func TestDispatchFailedTurnWithUsageRecordsCost(t *testing.T) {
	ctx := context.Background()
	fx := newDispatchFixture(t, func() harness.Driver {
		f := harnesstest.New()
		f.ExitReason = harness.ExitFailed
		f.Usage = harness.Usage{InputTokens: 300, OutputTokens: 100}
		return f
	})
	tbl, err := pricing.Load(writeCostTable(t))
	if err != nil {
		t.Fatalf("加载价格表失败：%v", err)
	}
	fx.cfg.Pricing = tbl

	_, derr := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"})
	if derr == nil {
		t.Fatalf("失败回合应返回错误")
	}
	if tin, tout, usd, ver := soleCostRow(t, fx.st, "file:76"); tin != 300 || tout != 100 || usd <= 0 || strings.HasPrefix(ver, "price_missing") {
		t.Fatalf("失败回合的 usage 必须按价落账；得到 in=%d out=%d usd=%v ver=%q", tin, tout, usd, ver)
	}
	t.Logf("失败回合 usage 已落账（in=300 out=100）；回合错误：%v", derr)
}

// 拿不到 usage（回合在产出用量前就出错）：按 0 记一笔账并留 usage_missing 事件，不漏账。
func TestDispatchTurnWithoutUsageRecordsZeroAndEvent(t *testing.T) {
	ctx := context.Background()
	fx := newDispatchFixture(t, func() harness.Driver {
		f := harnesstest.New()
		f.OnTurn = func(string) error { return errors.New("回合中途崩了，还没回用量") }
		return f
	})
	tbl, err := pricing.Load(writeCostTable(t))
	if err != nil {
		t.Fatalf("加载价格表失败：%v", err)
	}
	fx.cfg.Pricing = tbl

	if _, derr := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"}); derr == nil {
		t.Fatalf("回合出错应返回错误")
	}
	if tin, tout, _, _ := soleCostRow(t, fx.st, "file:76"); tin != 0 || tout != 0 {
		t.Fatalf("拿不到 usage 时应按 0 落账，得到 in=%d out=%d", tin, tout)
	}
	if !hasEvent(t, fx.st, "file:76", store.RunEventUsageMissing, "按 0 记账") {
		t.Fatalf("拿不到 usage 时应留一条 usage_missing 事件，不能静默漏账")
	}
	t.Logf("拿不到 usage：已按 0 落账并记 usage_missing 事件")
}

// 成功路径不回归：正常完成回合按真实价格落账。
func TestDispatchCompletedTurnRecordsPricedCost(t *testing.T) {
	ctx := context.Background()
	fx := newDispatchFixture(t, func() harness.Driver {
		f := harnesstest.New()
		f.Usage = harness.Usage{InputTokens: 1_000_000, OutputTokens: 500_000}
		f.OnTurn = writeHandoffOnTurn(76, "feat-76")
		return f
	})
	tbl, err := pricing.Load(writeCostTable(t))
	if err != nil {
		t.Fatalf("加载价格表失败：%v", err)
	}
	fx.cfg.Pricing = tbl

	if _, err := Dispatch(ctx, fx.cfg, DispatchOptions{Mode: DispatchManual, IssueID: "file:76"}); err != nil {
		t.Fatalf("成功回合不应报错：%v", err)
	}
	// 两个回合各按价落账 9 USD（干活 + 自审），合计 18 USD。
	n, tin, tout, usd, ver := costTotals(t, fx.st, "file:76")
	if n != 2 || tin != 2_000_000 || tout != 1_000_000 || !approxCost(usd, 18) || ver != "test-2026-12-12" {
		t.Fatalf("成功路径每回合都应按价落账（2 回合共 18 USD）、版本 test-2026-12-12；得到 行数=%d in=%d out=%d usd=%v ver=%q", n, tin, tout, usd, ver)
	}
	t.Logf("成功路径不回归：两回合共按价落账 %.0f USD，版本 %s", usd, ver)
}

func approxCost(a, b float64) bool {
	d := a - b
	return d < 1e-9 && d > -1e-9
}
