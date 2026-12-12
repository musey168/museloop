package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/musey168/museloop/internal/client"
	"github.com/musey168/museloop/internal/server"
)

// runInbox 分派 inbox 子命令：list / approve / reject / rerun（docs/规格-接口.md）。
func runInbox(args []string) {
	if len(args) == 0 {
		failUsage(args, "缺少 inbox 子命令",
			"musey inbox list [--state ...] | approve|reject <条目ID> [--note \"说明\"] | rerun <条目ID> --note \"补充上下文\"（可加 --json）")
	}
	switch args[0] {
	case "list":
		runInboxList(args[1:])
	case "approve", "reject", "rerun":
		runInboxDecide(args[0], args[1:])
	default:
		failUsage(args, "未知子命令：musey inbox "+args[0],
			"可用 list / approve / reject / rerun，如 musey inbox list --json")
	}
}

// inboxHelpRequested 识别子命令级 --help/-h：只打印用法后正常退出，绝不执行（历史坑）。
func inboxHelpRequested(args []string) bool {
	for _, a := range args {
		if a == "--help" || a == "-h" {
			text, _ := commandUsage("inbox")
			fmt.Print(text)
			return true
		}
	}
	return false
}

// runInboxList 经 HTTP 列出待确认收件箱，中文齐全，--json 供脚本处理。
func runInboxList(args []string) {
	if inboxHelpRequested(args) {
		return
	}
	addr := server.ListenAddr
	asJSON := false
	state := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--addr":
			if i+1 < len(args) {
				addr = args[i+1]
				i++
			}
		case "--json":
			asJSON = true
		case "--state":
			if i+1 < len(args) {
				state = args[i+1]
				i++
			}
		default:
			failUsage(args, "未知参数："+args[i],
				"musey inbox list [--state pending|approved|rejected|rerun] [--json]")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	items, err := client.New(addr).ListInbox(ctx, state)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		out, _ := json.MarshalIndent(items, "", "  ")
		fmt.Println(string(out))
		return
	}
	if len(items) == 0 {
		if state != "" {
			fmt.Println("没有该状态的收件箱条目")
		} else {
			fmt.Println("没有待确认的事项")
		}
		return
	}
	for _, it := range items {
		printInboxItem(it)
	}
}

// runInboxDecide 经 HTTP 答复一条待确认条目：批准 / 驳回 / 补充上下文重跑。
func runInboxDecide(decision string, args []string) {
	if inboxHelpRequested(args) {
		return
	}
	addr := server.ListenAddr
	asJSON := false
	note := ""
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
		case "--note":
			if i+1 < len(args) {
				note = args[i+1]
				i++
			}
		default:
			if id == "" {
				id = args[i]
			} else {
				failUsage(args, "多余参数："+args[i],
					fmt.Sprintf("musey inbox %s <条目ID> [--note \"说明\"] [--json]", decision))
			}
		}
	}
	if id == "" {
		failUsage(args, "缺少收件箱条目 ID",
			fmt.Sprintf("musey inbox %s <条目ID> [--note \"说明\"] [--json]", decision))
	}
	if decision == "rerun" && strings.TrimSpace(note) == "" {
		failUsage(args, "补充上下文重跑必须带说明（说明会进入下一回合）",
			"musey inbox rerun "+id+" --note \"补充上下文\"")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	item, err := client.New(addr).DecideInbox(ctx, id, decision, note)
	if err != nil {
		failClient(err, addr, asJSON)
	}
	if asJSON {
		out, _ := json.MarshalIndent(item, "", "  ")
		fmt.Println(string(out))
		return
	}
	switch decision {
	case "approve":
		fmt.Printf("已批准条目 %s：工单 %s 按批准继续往下走（done）。\n", item.ID, item.IssueID)
	case "reject":
		fmt.Printf("已驳回条目 %s：工单 %s 打回上游重做（failed）。\n", item.ID, item.IssueID)
	default:
		fmt.Printf("已安排重跑条目 %s：工单 %s 回待派（todo），补充上下文已记录。\n", item.ID, item.IssueID)
	}
	if item.Note != "" {
		fmt.Printf("说明：%s\n", item.Note)
	}
	fmt.Printf("处理时间：%s\n", item.DecidedAt)
}

// printInboxItem 用中文打印一条收件箱记录：工单、卡在哪道门、问题、动作、证据与答复留痕。
func printInboxItem(it client.InboxItem) {
	fmt.Printf("条目 %s｜%s｜%s｜工单 %s\n", it.ID, inboxStateLabel(it.State), inboxKindLabel(it.Kind), it.IssueID)
	fmt.Printf("  问题：%s\n", it.Prompt)
	if len(it.Options) > 0 {
		labels := make([]string, 0, len(it.Options))
		for _, opt := range it.Options {
			labels = append(labels, inboxDecisionLabel(opt))
		}
		fmt.Printf("  可选动作：%s\n", strings.Join(labels, " / "))
	}
	if len(it.Evidence) > 0 {
		ev, _ := json.Marshal(it.Evidence)
		fmt.Printf("  证据：%s\n", ev)
	}
	fmt.Printf("  入队时间：%s\n", it.CreatedAt)
	if it.State != "pending" {
		fmt.Printf("  答复：%s", inboxDecisionLabel(it.Decision))
		if it.Note != "" {
			fmt.Printf("；说明：%s", it.Note)
		}
		fmt.Printf("；处理时间：%s\n", it.DecidedAt)
	}
}

func inboxStateLabel(state string) string {
	switch state {
	case "pending":
		return "待处理"
	case "approved":
		return "已批准"
	case "rejected":
		return "已驳回"
	case "rerun":
		return "已补充上下文重跑"
	default:
		return state
	}
}

func inboxKindLabel(kind string) string {
	switch kind {
	case "human_gate":
		return "人工门"
	case "verify_final":
		return "最终人工验收"
	case "escalation":
		return "升级为需要人"
	default:
		return kind
	}
}

func inboxDecisionLabel(decision string) string {
	switch decision {
	case "approve":
		return "批准"
	case "reject":
		return "驳回"
	case "rerun":
		return "补充上下文重跑"
	default:
		return decision
	}
}
