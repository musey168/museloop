// 本文件落地 #111「第一层自审」：把本次改动的 diff 与关键命令输出原样交给「干活的同一个
// agent、同一线程」，由它给出 pass / fail / soft_fail 判定；结论连同证据写进本次运行记录。
// 自审不通过只算软失败，不阻断流程，票继续往下一层验证走。
//
// 判定方式对齐 Sortie internal/orchestrator/self_review.go：把 diff 与命令结果拼进提示词，
// 让 agent 把判定写进工作区里的判定文件，再由本层读取解析（只读形状，Apache-2.0 §4）。
// 「同一线程」由调度侧的 TurnRunner 保证——它复用 #110 的 continueTurn 在原线程上续跑评审回合，
// 本层不自己开线程。
package verify

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// VerdictFileRel 是 agent 写回自审判定的文件（相对工作区根）。放 .museloop 控制目录，随工作区丢弃。
const VerdictFileRel = ".museloop/self_review.json"

// RunEventSelfReview 是自审结论落 run_events 的事件类型（判定者、结论、耗时均可回查）。
const RunEventSelfReview = "self_review"

// ArtifactSelfReview 是自审证据落 artifacts 的 kind。
const ArtifactSelfReview = "self_review"

// maxDiffBytes 截断过大的 diff，避免把整仓改动塞进提示词；被截断时明确标注，绝不静默。
const maxDiffBytes = 256 * 1024

// TurnRunner 在「原线程」上跑一个自审回合，返回该回合的运行 ID 与回合序号。
// 调度侧用 #110 的 continueTurn 实现它（resume 原线程、绝不新开线程）。
type TurnRunner interface {
	RunReviewTurn(ctx context.Context, prompt string) (runID string, turnSeq int, err error)
}

// ArtifactInput 是一条待落库的证据快照。
type ArtifactInput struct {
	RunID    string
	IssueID  string
	Kind     string
	Command  string
	ExitCode int
	Stdout   string
	Stderr   string
}

// Recorder 把证据落到运行记录（artifacts + run_events）。调度侧用 store 实现。
type Recorder interface {
	RecordArtifact(ctx context.Context, a ArtifactInput) (id int64, err error)
	AppendRunEvent(ctx context.Context, runID, issueID, kind, message string, data map[string]any) error
}

// SelfReview 是第一层自审实现。
type SelfReview struct {
	Turn     TurnRunner
	Evidence Recorder
}

var _ Validator = (*SelfReview)(nil)

// Layer 实现 Validator。
func (*SelfReview) Layer() Layer { return LayerSelfReview }

// Verify 执行第一层自审：拼提示词 → 在原线程跑评审回合 → 读判定文件 → 落证据与事件。
//
// 无论判定是什么（pass / fail / soft_fail），都以 Blocking=false 返回、且不返回错误：
// 这样上层 Chain 一定继续到下一层（票不因自审不通过而失败）。只有 ctx 取消会中断。
func (s *SelfReview) Verify(ctx context.Context, in Input) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	start := time.Now()
	prompt := BuildSelfReviewPrompt(in)
	runID, turnSeq, turnErr := s.Turn.RunReviewTurn(ctx, prompt)
	duration := time.Since(start)

	verdict := VerdictSoftFail
	message := ""
	rawVerdict := ""
	if turnErr != nil {
		message = "自审回合执行失败，按软失败处理：" + turnErr.Error()
	} else {
		raw, rerr := os.ReadFile(filepath.Join(in.WorkspacePath, VerdictFileRel))
		if rerr != nil {
			message = "未读到自审判定文件（按软失败处理）：" + rerr.Error()
		} else {
			rawVerdict = string(raw)
			v, msg, perr := ParseSelfReviewVerdict(raw)
			if perr != nil {
				message = "判定文件无法解析（按软失败处理）：" + perr.Error()
			} else {
				verdict = v
				message = msg
			}
		}
	}

	evidenceBody := formatEvidence(in.Diff, in.Commands)
	verdictBody := "== AGENT VERDICT RAW ==\n" + rawVerdict + "\n== PARSED ==\nverdict=" + verdict.String() + "\nmessage=" + message + "\n"
	artifactID := s.record(ctx, in, runID, verdict, evidenceBody, verdictBody)

	res := Result{
		Layer:    LayerSelfReview,
		Verdict:  verdict,
		Judge:    in.ThreadID,
		Duration: duration,
		TurnSeq:  turnSeq,
		RunID:    runID,
		Message:  message,
		Blocking: false,
	}
	if artifactID != 0 {
		res.Evidence = []ArtifactRef{{Kind: ArtifactSelfReview, ID: artifactID, RunID: runID, Command: ArtifactSelfReview}}
	}
	s.appendEvent(ctx, in, res, artifactID)
	return res, nil
}

// record 落一条自审证据快照；落库失败只记日志，不因审计写失败中断验证。
func (s *SelfReview) record(ctx context.Context, in Input, runID string, verdict Verdict, stdout, stderr string) int64 {
	if s.Evidence == nil {
		return 0
	}
	exit := 0
	if verdict == VerdictFail {
		exit = 1
	}
	id, err := s.Evidence.RecordArtifact(ctx, ArtifactInput{
		RunID: runID, IssueID: in.IssueID, Kind: ArtifactSelfReview, Command: ArtifactSelfReview,
		ExitCode: exit, Stdout: stdout, Stderr: stderr,
	})
	if err != nil {
		log.Printf("工单 %s：落自审证据失败：%v", in.IssueID, err)
		return 0
	}
	return id
}

// appendEvent 把判定者、结论、耗时写进运行历史（run_events）。写失败只记日志。
func (s *SelfReview) appendEvent(ctx context.Context, in Input, res Result, artifactID int64) {
	if s.Evidence == nil {
		return
	}
	msg := fmt.Sprintf("自审完成：%s（判定者线程 %s，耗时 %dms）", res.Verdict, res.Judge, res.Duration.Milliseconds())
	data := map[string]any{
		"judge":       res.Judge,
		"verdict":     res.Verdict.String(),
		"duration_ms": res.Duration.Milliseconds(),
		"turn":        res.TurnSeq,
		"run_id":      res.RunID,
		"message":     res.Message,
	}
	if artifactID != 0 {
		data["artifact_id"] = artifactID
	}
	if err := s.Evidence.AppendRunEvent(ctx, res.RunID, in.IssueID, RunEventSelfReview, msg, data); err != nil {
		log.Printf("工单 %s：落自审事件失败：%v", in.IssueID, err)
	}
}

// formatEvidence 把 diff 与关键命令输出原样拼成证据文本（非二次摘要）。
func formatEvidence(diff string, commands []CommandResult) string {
	var b strings.Builder
	b.WriteString("== DIFF ==\n")
	if strings.TrimSpace(diff) == "" {
		b.WriteString("[无差异]\n")
	} else {
		b.WriteString(diff)
		if !strings.HasSuffix(diff, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString("\n== COMMANDS ==\n")
	if len(commands) == 0 {
		b.WriteString("[未配置关键命令]\n")
	}
	for _, c := range commands {
		fmt.Fprintf(&b, "\n$ %s\n[exit %d]\n**stdout:**\n%s\n**stderr:**\n%s\n", c.Command, c.ExitCode, c.Stdout, c.Stderr)
	}
	return b.String()
}

// BuildSelfReviewPrompt 组装自审提示词：任务 + 原始 diff + 原始命令输出 + 判定要求。
func BuildSelfReviewPrompt(in Input) string {
	var b strings.Builder
	b.WriteString("## 第一层自审\n\n")
	b.WriteString("你现在不是继续干活，而是审阅你自己刚落地的改动。只做审阅，不要修改任何代码或文件，")
	b.WriteString("把最终判定写入工作区里的 `.museloop/self_review.json` 文件。\n")
	b.WriteString("不需要运行命令或查看其它文件，直接依据下面给出的 diff 与命令输出判断即可。\n\n")

	b.WriteString("### 任务\n\n")
	if t := strings.TrimSpace(in.Title); t != "" {
		b.WriteString(t)
		b.WriteString("\n")
	}
	if body := strings.TrimSpace(in.Body); body != "" {
		b.WriteString(body)
		b.WriteString("\n")
	}
	b.WriteString("\n")

	b.WriteString("### 本次改动（diff 原文）\n\n")
	diff := in.Diff
	truncated := false
	if len(diff) > maxDiffBytes {
		diff = diff[:maxDiffBytes]
		truncated = true
	}
	if strings.TrimSpace(diff) == "" {
		b.WriteString("[无差异]\n\n")
	} else {
		if truncated {
			fmt.Fprintf(&b, "[diff 已截断到 %d 字节]\n\n", maxDiffBytes)
		}
		b.WriteString("```diff\n")
		b.WriteString(diff)
		if !strings.HasSuffix(diff, "\n") {
			b.WriteString("\n")
		}
		b.WriteString("```\n\n")
	}

	b.WriteString("### 关键命令输出（原文）\n\n")
	if len(in.Commands) == 0 {
		b.WriteString("[未配置关键命令]\n\n")
	}
	for _, c := range in.Commands {
		fmt.Fprintf(&b, "#### `%s`（退出码 %d）\n\n", c.Command, c.ExitCode)
		b.WriteString("stdout:\n```\n")
		b.WriteString(c.Stdout)
		b.WriteString("\n```\n\n")
		b.WriteString("stderr:\n```\n")
		b.WriteString(c.Stderr)
		b.WriteString("\n```\n\n")
	}

	b.WriteString("### 判定要求\n\n")
	b.WriteString("对照任务判断改动是否正确、完整、质量是否达标；命令失败或改动明显不满足任务时判 `fail`。\n")
	b.WriteString("把结果写成 JSON 文件 `.museloop/self_review.json`，格式：\n\n")
	b.WriteString("```json\n{\n  \"verdict\": \"pass 或 fail 或 soft_fail\",\n  \"message\": \"一句话说明理由\"\n}\n```\n\n")
	b.WriteString("`pass`=改动正确且完成；`fail`=存在需要修复的问题；`soft_fail`=有疑虑但不致阻断。\n")
	b.WriteString("写完文件后用一句话回复你的判定，不要改动其它任何文件。\n")
	return b.String()
}

// ParseSelfReviewVerdict 解析 agent 写的判定文件。verdict 必须是 pass / fail / soft_fail 之一。
func ParseSelfReviewVerdict(raw []byte) (Verdict, string, error) {
	var v struct {
		Verdict string `json:"verdict"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", "", fmt.Errorf("不是合法 JSON：%w", err)
	}
	got := Verdict(strings.ToLower(strings.TrimSpace(v.Verdict)))
	switch got {
	case VerdictPass, VerdictFail, VerdictSoftFail:
		return got, strings.TrimSpace(v.Message), nil
	default:
		return "", "", fmt.Errorf("无法识别的判定 %q（只接受 pass / fail / soft_fail）", v.Verdict)
	}
}
