// 本文件落地 #113「第二层独立评审」：由另一个角色（reviewer）在独立会话里复核产出。
// 与第一层自审的关键区别是「谁判」：自审是干活的同一 agent、同一线程；独立评审必须换一个
// 角色、另开一个会话（评审线程标识与干活线程不同），避免自己给自己盖章。
//
// 评审输入是工单需求 + 实际 diff + 关键命令输出原文；按两轴给结论——需求是否满足、质量是否达标。
// 两轴都达成才算通过；任一轴不达成即判不通过。结论连同证据原文写进运行记录（run_events/artifacts）。
//
// 评审不通过时，把评审的原始输出整体回灌给干活的 agent，在原线程上续跑重试（走 #110 continueTurn，
// 复用原线程、上下文不丢），促成 PR 出现第二个提交。重试上限与升级归 #115，本层只负责「单次回灌+续跑」。
//
// 会话开关与会话标识由调度侧适配器实现（driver.OpenThread 另开线程、continueTurn 续跑原线程），
// 本包只定义接口与判定逻辑，保持 verify 包纯粹。判定形状参考 LoopForge internal/engine/（只读形状，
// Apache-2.0 §4）。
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

// ReviewVerdictFileRel 是评审角色写回双轴结论的文件（相对工作区根）。放 .museloop 控制目录，随工作区丢弃。
const ReviewVerdictFileRel = ".museloop/review.json"

const (
	// RunEventReview 是评审结论落 run_events 的事件类型（两轴结论、评审线程、耗时均可回查）。
	RunEventReview = "review"
	// RunEventReviewRetry 是「评审不通过→回灌原文→原线程续跑重试」落 run_events 的事件类型。
	RunEventReviewRetry = "review_retry"
	// ArtifactReview 是评审证据落 artifacts 的 kind（证据原文，非摘要）。
	ArtifactReview = "review"
	// ArtifactReviewFeedback 是「回灌给干活 agent 的原文」落 artifacts 的 kind，供核对回灌内容。
	ArtifactReviewFeedback = "review_feedback"
)

// maxReviewDiffBytes 截断过大的 diff，避免把整仓改动塞进评审提示词；被截断时明确标注，绝不静默。
const maxReviewDiffBytes = 256 * 1024

// ReviewVerdict 是评审按两轴给出的结论原文（评审角色写入 .museloop/review.json）。
// 两轴必须都显式给出：需求是否满足（RequirementsMet）+ 质量是否达标（QualityOK）。
type ReviewVerdict struct {
	RequirementsMet    bool   `json:"requirements_met"`
	RequirementsReason string `json:"requirements_reason"`
	QualityOK          bool   `json:"quality_ok"`
	QualityReason      string `json:"quality_reason"`
}

// Pass 两轴都达成才算通过；任一轴不达成即不通过。
func (v ReviewVerdict) Pass() bool { return v.RequirementsMet && v.QualityOK }

// ParseReviewVerdict 解析评审写的双轴结论文件。
// 要求两个布尔轴字段都存在且是 bool（缺字段视为非法，避免「漏了一轴也当通过」）。
func ParseReviewVerdict(raw []byte) (ReviewVerdict, error) {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return ReviewVerdict{}, fmt.Errorf("不是合法 JSON：%w", err)
	}
	for _, key := range []string{"requirements_met", "quality_ok"} {
		if _, ok := probe[key]; !ok {
			return ReviewVerdict{}, fmt.Errorf("缺少轴字段 %q（两轴都必须显式给出）", key)
		}
	}
	var v ReviewVerdict
	if err := json.Unmarshal(raw, &v); err != nil {
		return ReviewVerdict{}, fmt.Errorf("轴字段结构不对：%w", err)
	}
	return v, nil
}

// ReviewSessionResult 是一次独立评审会话的产出。
type ReviewSessionResult struct {
	RunID     string // 评审回合作运行行的 ID
	TurnSeq   int    // 该回合的序号
	ThreadID  string // 评审会话的线程标识（必须与干活线程不同）
	RawOutput string // 评审 agent 的完整原始文字输出（回灌与证据都用它，绝不摘要）
}

// ReviewSession 在一个「独立会话」里跑一次评审回合，返回会话线程标识与原始输出。
// 调度侧用 driver.OpenThread 另开线程实现它（线程标识必须与干活线程不同）。
type ReviewSession interface {
	RunReviewSession(ctx context.Context, prompt string) (ReviewSessionResult, error)
}

// ReviewRetryResult 是「回灌原文后在原线程续跑一回合」的结果。
type ReviewRetryResult struct {
	RunID    string
	TurnSeq  int
	ThreadID string // 应为干活的原线程标识
}

// ReviewRetrier 把评审原文回灌给干活的 agent，并在其原线程上续跑一个修正回合。
// 调度侧用 #110 的 continueTurn 实现它（复用原线程、上下文不丢），绝不新开线程。
type ReviewRetrier interface {
	RetryAfterReview(ctx context.Context, prompt string) (ReviewRetryResult, error)
}

// Review 是第二层独立评审实现。
type Review struct {
	// Role 是评审角色名（如 reviewer），用于日志与证据标注，体现「由另一个角色评审」。
	Role string
	// RolePrompt 是评审角色的提示词（来自 roles 配置）；为空时用内置默认评审提示词。
	RolePrompt string
	// Session 在独立会话里跑评审（必填）。
	Session ReviewSession
	// Retrier 不为空时，评审不通过会把原文回灌给原 agent 并续跑重试；为空则只记不通过、不回灌。
	Retrier ReviewRetrier
	// Evidence 落证据与事件（可空：落库失败不影响判定，只记日志）。
	Evidence Recorder
}

var _ Validator = (*Review)(nil)

// Layer 实现 Validator。
func (*Review) Layer() Layer { return LayerReview }

// Verify 执行第二层独立评审：拼提示词 → 在独立会话跑评审回合 → 读双轴结论 → 落证据与事件。
// 不通过时（Retrier 非空）把评审原文整体回灌给干活 agent，在原线程续跑重试，促成第二个提交。
//
// 判定语义：
//   - 评审会话跑不起来（独立会话失败）：按软失败处理（Blocking=false），记录原因，不阻断流程；
//   - 两轴都达成：pass；
//   - 任一轴不达成：fail，且 Blocking=true（独立评审是硬闸，不通过不能让票当作已完成）。
func (rv *Review) Verify(ctx context.Context, in Input) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if rv.Session == nil {
		return Result{}, fmt.Errorf("独立评审缺少 Session 实现")
	}
	// 工作区在重试时复用：先清掉上一轮留下的结论文件，否则本轮没写结论也会读到旧结论盖章放行。
	// 同 Sortie internal/orchestrator/self_review.go:544（每轮评审前清判定文件）。
	clearStaleVerdict(in.WorkspacePath, in.IssueID)
	start := time.Now()
	prompt := BuildReviewPrompt(in, rv.RolePrompt)
	sess, sessErr := rv.Session.RunReviewSession(ctx, prompt)
	duration := time.Since(start)

	if sessErr != nil {
		return rv.finishSoftFail(ctx, in, sess, sessErr, duration)
	}

	rawVerdict, verdict, perr := rv.readVerdict(in.WorkspacePath, sess.RawOutput)
	if perr != nil {
		// 评审会话跑完了但没给出可解析的两轴结论：按软失败处理并留档，不当作通过。
		res := rv.baseResult(in, sess, duration)
		res.Verdict = VerdictSoftFail
		res.Message = "评审结论无法解析（按软失败处理）：" + perr.Error()
		res.Blocking = false
		artifactID := rv.record(ctx, in, sess, res, rawVerdict)
		rv.attachEvidence(&res, artifactID)
		rv.appendReviewEvent(ctx, in, res, artifactID, nil)
		return res, nil
	}

	res := rv.baseResult(in, sess, duration)
	if verdict.Pass() {
		res.Verdict = VerdictPass
		res.Message = reviewSummaryMessage(verdict)
		res.Blocking = true
		artifactID := rv.record(ctx, in, sess, res, rawVerdict)
		rv.attachEvidence(&res, artifactID)
		rv.appendReviewEvent(ctx, in, res, artifactID, &verdict)
		return res, nil
	}

	// 评审不通过：先落「不通过」的证据与事件，再把原文回灌、原线程续跑重试。
	res.Verdict = VerdictFail
	res.Message = reviewSummaryMessage(verdict)
	res.Blocking = true
	artifactID := rv.record(ctx, in, sess, res, rawVerdict)
	rv.attachEvidence(&res, artifactID)
	rv.appendReviewEvent(ctx, in, res, artifactID, &verdict)
	rv.feedBackAndRetry(ctx, in, sess, verdict, res.RunID)
	return res, nil
}

// baseResult 组装评审结果骨架（判定者=评审会话线程，运行=评审回合作）。
func (rv *Review) baseResult(in Input, sess ReviewSessionResult, d time.Duration) Result {
	return Result{
		Layer:    LayerReview,
		Judge:    sess.ThreadID,
		Duration: d,
		TurnSeq:  sess.TurnSeq,
		RunID:    sess.RunID,
	}
}

// finishSoftFail 在评审会话起不来时收敛为软失败结果（记录事件与原因，不阻断）。
// 会话失败时调度侧可能已建好运行行并捕获了部分原文：仍挂在该运行行上留证据，
// 否则这次失败的评审在运行历史里查不到归属。
func (rv *Review) finishSoftFail(ctx context.Context, in Input, sess ReviewSessionResult, sessErr error, d time.Duration) (Result, error) {
	res := rv.baseResult(in, sess, d)
	res.Verdict = VerdictSoftFail
	res.Message = "独立评审会话执行失败，按软失败处理：" + sessErr.Error()
	res.Blocking = false
	artifactID := rv.record(ctx, in, sess, res, nil)
	rv.attachEvidence(&res, artifactID)
	rv.appendReviewEvent(ctx, in, res, artifactID, nil)
	return res, nil
}

// clearStaleVerdict 删掉上一轮评审的结论文件；删不掉只记日志（读结论时会因解析失败按软失败留档）。
func clearStaleVerdict(wsPath, issueID string) {
	if strings.TrimSpace(wsPath) == "" {
		return
	}
	path := filepath.Join(wsPath, ReviewVerdictFileRel)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		log.Printf("工单 %s：清理上一轮评审结论文件失败（可能读到旧结论）：%v", issueID, err)
	}
}

// readVerdict 先读评审写的结论文件；读不到时退化为从原始输出里抽取 JSON 对象再解析。
// 返回原文字节、解析结果与错误。
func (rv *Review) readVerdict(wsPath, rawOutput string) ([]byte, ReviewVerdict, error) {
	raw, rerr := os.ReadFile(filepath.Join(wsPath, ReviewVerdictFileRel))
	if rerr == nil {
		v, perr := ParseReviewVerdict(raw)
		return raw, v, perr
	}
	if obj, ok := extractJSONObject(rawOutput); ok {
		v, perr := ParseReviewVerdict([]byte(obj))
		return []byte(obj), v, perr
	}
	return nil, ReviewVerdict{}, fmt.Errorf("未读到评审结论文件 %s：%w", ReviewVerdictFileRel, rerr)
}

// extractJSONObject 从可能夹带散文 / markdown 围栏的输出里取出最外层 JSON 对象。
func extractJSONObject(s string) (string, bool) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", false
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		switch {
		case escaped:
			escaped = false
		case c == '\\':
			escaped = true
		case c == '"':
			inString = !inString
		case inString:
			// 字符串内忽略括号
		case c == '{':
			depth++
		case c == '}':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return "", false
}

// record 落一条评审证据快照：stdout=评审输入原文（diff+命令），stderr=评审原文输出与双轴结论原文。
// 落库失败只记日志，不因审计写失败中断验证。
func (rv *Review) record(ctx context.Context, in Input, sess ReviewSessionResult, res Result, rawVerdict []byte) int64 {
	if rv.Evidence == nil {
		return 0
	}
	exit := 0
	if res.Verdict == VerdictFail {
		exit = 1
	}
	stdout := formatEvidence(in.Diff, in.Commands)
	var b strings.Builder
	b.WriteString("== REVIEW ROLE ==\n")
	b.WriteString(rv.roleLabel())
	b.WriteString("\n== REVIEWER THREAD ==\n")
	b.WriteString(sess.ThreadID)
	b.WriteString("\n== WORK THREAD ==\n")
	b.WriteString(in.ThreadID)
	b.WriteString("\n== REVIEW RAW OUTPUT ==\n")
	b.WriteString(sess.RawOutput)
	if !strings.HasSuffix(sess.RawOutput, "\n") {
		b.WriteString("\n")
	}
	b.WriteString("== VERDICT FILE RAW ==\n")
	b.Write(rawVerdict)
	if len(rawVerdict) > 0 && !strings.HasSuffix(string(rawVerdict), "\n") {
		b.WriteString("\n")
	}
	b.WriteString("== PARSED ==\nverdict=")
	b.WriteString(res.Verdict.String())
	b.WriteString("\n")
	id, err := rv.Evidence.RecordArtifact(ctx, ArtifactInput{
		RunID: sess.RunID, IssueID: in.IssueID, Kind: ArtifactReview, Command: ArtifactReview,
		ExitCode: exit, Stdout: stdout, Stderr: b.String(),
	})
	if err != nil {
		log.Printf("工单 %s：落独立评审证据失败：%v", in.IssueID, err)
		return 0
	}
	return id
}

// attachEvidence 把证据产物引用挂到结果上。
func (rv *Review) attachEvidence(res *Result, artifactID int64) {
	if artifactID != 0 {
		res.Evidence = []ArtifactRef{{Kind: ArtifactReview, ID: artifactID, RunID: res.RunID, Command: ArtifactReview}}
	}
}

// appendReviewEvent 把评审线程、干活线程、两轴结论、耗时写进运行历史（run_events）。写失败只记日志。
// verdict 非空时两轴各自单独入字段，运行历史里能直接查出「需求达成」「质量达标」两个判断。
func (rv *Review) appendReviewEvent(ctx context.Context, in Input, res Result, artifactID int64, verdict *ReviewVerdict) {
	if rv.Evidence == nil {
		return
	}
	data := map[string]any{
		"role":        rv.roleLabel(),
		"judge":       res.Judge,
		"work_thread": in.ThreadID,
		"independent": res.Judge != "" && res.Judge != in.ThreadID,
		"verdict":     res.Verdict.String(),
		"duration_ms": res.Duration.Milliseconds(),
		"turn":        res.TurnSeq,
		"run_id":      res.RunID,
		"message":     res.Message,
	}
	if verdict != nil {
		data["requirements_met"] = verdict.RequirementsMet
		data["requirements_reason"] = verdict.RequirementsReason
		data["quality_ok"] = verdict.QualityOK
		data["quality_reason"] = verdict.QualityReason
	}
	if artifactID != 0 {
		data["artifact_id"] = artifactID
	}
	msg := fmt.Sprintf("独立评审完成：%s（评审线程 %s / 干活线程 %s，耗时 %dms）",
		res.Verdict, res.Judge, in.ThreadID, res.Duration.Milliseconds())
	if err := rv.Evidence.AppendRunEvent(ctx, res.RunID, in.IssueID, RunEventReview, msg, data); err != nil {
		log.Printf("工单 %s：落独立评审事件失败：%v", in.IssueID, err)
	}
}

// feedBackAndRetry 把评审原文整体回灌给干活 agent，在原线程续跑一个修正回合，并留档回灌内容与结果。
// 回灌失败只记事件与日志，不影响已判定的 fail 结论（评审已判不通过是事实）。
func (rv *Review) feedBackAndRetry(ctx context.Context, in Input, sess ReviewSessionResult, verdict ReviewVerdict, reviewRunID string) {
	if rv.Retrier == nil {
		return
	}
	feedback := BuildReviewFeedbackPrompt(in, rv.roleLabel(), sess.RawOutput, verdict)
	retry, rerr := rv.Retrier.RetryAfterReview(ctx, feedback)
	if rerr != nil {
		rv.appendRetryEvent(ctx, in, reviewRunID, sess, ReviewRetryResult{}, feedback, rerr)
		return
	}
	rv.recordFeedback(ctx, in, reviewRunID, feedback, retry)
	rv.appendRetryEvent(ctx, in, reviewRunID, sess, retry, feedback, nil)
}

// recordFeedback 把「回灌给干活 agent 的原文」落一条证据，供事后核对回灌内容确实是评审原文。
func (rv *Review) recordFeedback(ctx context.Context, in Input, reviewRunID, feedback string, retry ReviewRetryResult) {
	if rv.Evidence == nil {
		return
	}
	var b strings.Builder
	b.WriteString("== FEEDBACK PROMPT SENT TO WORKING AGENT (原线程续跑) ==\n")
	b.WriteString(feedback)
	if !strings.HasSuffix(feedback, "\n") {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "== RETRY RUN ==\nrun_id=%s turn_seq=%d thread=%s（应与干活线程一致）\n", retry.RunID, retry.TurnSeq, retry.ThreadID)
	if _, err := rv.Evidence.RecordArtifact(ctx, ArtifactInput{
		RunID: reviewRunID, IssueID: in.IssueID, Kind: ArtifactReviewFeedback, Command: ArtifactReviewFeedback,
		ExitCode: 0, Stdout: b.String(), Stderr: "",
	}); err != nil {
		log.Printf("工单 %s：落评审回灌证据失败：%v", in.IssueID, err)
	}
}

// appendRetryEvent 把「评审不通过→回灌→原线程重试」写进运行历史，含回灌与重试回合定位信息。
func (rv *Review) appendRetryEvent(ctx context.Context, in Input, reviewRunID string, sess ReviewSessionResult, retry ReviewRetryResult, feedback string, retryErr error) {
	if rv.Evidence == nil {
		return
	}
	data := map[string]any{
		"review_run_id":   reviewRunID,
		"reviewer_thread": sess.ThreadID,
		"work_thread":     in.ThreadID,
		"retry_run_id":    retry.RunID,
		"retry_turn":      retry.TurnSeq,
		"retry_thread":    retry.ThreadID,
		"feedback_bytes":  len(feedback),
	}
	msg := fmt.Sprintf("独立评审不通过：已把评审原文回灌给干活 agent，在原线程 %s 续跑重试", in.ThreadID)
	if retryErr != nil {
		data["error"] = retryErr.Error()
		msg = "独立评审不通过：回灌续跑重试失败（不影响已判定的不通过）：" + retryErr.Error()
	}
	if err := rv.Evidence.AppendRunEvent(ctx, reviewRunID, in.IssueID, RunEventReviewRetry, msg, data); err != nil {
		log.Printf("工单 %s：落评审重试事件失败：%v", in.IssueID, err)
	}
}

// roleLabel 返回评审角色标识（用于证据与事件）；缺省标注为 reviewer。
func (rv *Review) roleLabel() string {
	if strings.TrimSpace(rv.Role) != "" {
		return rv.Role
	}
	return "reviewer"
}

// reviewSummaryMessage 把两轴结论拼成一句话（两轴都带明确判断）。
func reviewSummaryMessage(v ReviewVerdict) string {
	return fmt.Sprintf("需求达成=%t（%s）；质量达标=%t（%s）",
		v.RequirementsMet, strings.TrimSpace(v.RequirementsReason),
		v.QualityOK, strings.TrimSpace(v.QualityReason))
}

// BuildReviewPrompt 组装独立评审提示词：评审角色 + 任务 + 原始 diff + 原始命令输出 + 双轴判定要求。
func BuildReviewPrompt(in Input, rolePrompt string) string {
	var b strings.Builder
	b.WriteString("## 第二层独立评审\n\n")
	b.WriteString("你是一名独立的评审角色，与干活的 agent 不是同一个会话，也不是同一个上下文。")
	b.WriteString("你只做评审，不修改任何代码或文件；依据下面给出的工单需求、diff 原文与命令输出原文，")
	b.WriteString("按「需求是否满足」「质量是否达标」两轴给出结论，并把结论写入工作区里的 `")
	b.WriteString(ReviewVerdictFileRel)
	b.WriteString("` 文件。\n")
	if rp := strings.TrimSpace(rolePrompt); rp != "" {
		b.WriteString("\n### 评审角色要求\n\n")
		b.WriteString(rp)
		b.WriteString("\n")
	}

	b.WriteString("\n### 工单需求\n\n")
	if t := strings.TrimSpace(in.Title); t != "" {
		b.WriteString(t)
		b.WriteString("\n")
	}
	if body := strings.TrimSpace(in.Body); body != "" {
		b.WriteString(body)
		b.WriteString("\n")
	}
	b.WriteString("\n")

	b.WriteString("### 实际差异（diff 原文）\n\n")
	diff := in.Diff
	truncated := false
	if len(diff) > maxReviewDiffBytes {
		diff = diff[:maxReviewDiffBytes]
		truncated = true
	}
	if strings.TrimSpace(diff) == "" {
		b.WriteString("[无差异]\n\n")
	} else {
		if truncated {
			fmt.Fprintf(&b, "[diff 已截断到 %d 字节]\n\n", maxReviewDiffBytes)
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
	b.WriteString("两条轴分别独立判断，都要给出明确结论：\n")
	b.WriteString("- `requirements_met`：工单要求是否真的被满足（缺功能、做错、只写说明没真改都算不满足）。\n")
	b.WriteString("- `quality_ok`：改动质量是否达标（明显 bug、命令失败、破坏其它功能都算不达标）。\n\n")
	b.WriteString("把结论写成 JSON 文件 `")
	b.WriteString(ReviewVerdictFileRel)
	b.WriteString("`，两个布尔轴字段都必须出现，格式：\n\n")
	b.WriteString("```json\n{\n")
	b.WriteString("  \"requirements_met\": true,\n")
	b.WriteString("  \"requirements_reason\": \"一句话判断依据\",\n")
	b.WriteString("  \"quality_ok\": true,\n")
	b.WriteString("  \"quality_reason\": \"一句话判断依据\"\n")
	b.WriteString("}\n```\n\n")
	b.WriteString("两轴都为 true 才算通过；任一轴为 false 即判不通过。写完文件后用一两句话复述你的两轴结论，不要改动其它任何文件。\n")
	return b.String()
}

// BuildReviewFeedbackPrompt 组装「评审不通过→回灌给干活 agent」的提示词：把评审原文整体带上，
// 让 agent 在原线程上按评审意见整改并提交，促成第二个提交。
func BuildReviewFeedbackPrompt(in Input, roleLabel, rawReview string, v ReviewVerdict) string {
	var b strings.Builder
	b.WriteString("## 独立评审未通过，请按评审原文整改\n\n")
	b.WriteString("你之前为本工单提交的改动没有通过独立评审。下面把评审角色的原始输出整体转给你，")
	b.WriteString("请只针对评审指出的问题做必要修改，并提交改动（在原线程上续跑，上下文不丢）。\n\n")
	b.WriteString("### 工单需求\n\n")
	if t := strings.TrimSpace(in.Title); t != "" {
		b.WriteString(t)
		b.WriteString("\n")
	}
	if body := strings.TrimSpace(in.Body); body != "" {
		b.WriteString(body)
		b.WriteString("\n")
	}
	b.WriteString("\n### 双轴结论\n\n")
	fmt.Fprintf(&b, "需求达成=%t；质量达标=%t\n\n", v.RequirementsMet, v.QualityOK)
	b.WriteString("### 评审原文（完整转给你）\n\n")
	b.WriteString(rawReview)
	if !strings.HasSuffix(rawReview, "\n") {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "\n### 评审角色\n\n%s\n\n", roleLabel)
	b.WriteString("### 你的任务\n\n")
	b.WriteString("1. 按评审原文修复问题，改动最小、可验证，不要顺手重构无关代码。\n")
	b.WriteString("2. 提交改动：`git add -A && git -c user.name=museloop-agent -c user.email=agent@museloop.local commit -m \"museloop: 按评审意见整改\"`。\n")
	// 必须推回同一条分支：PR 跟着分支走，只提交不推送的话第二个提交只留在本地，PR 上看不到。
	b.WriteString("3. 把整改提交推到当前分支的远端（PR 就在这条分支上，不要另开分支、不要新建 PR）：\n")
	b.WriteString("   `git push origin HEAD`\n")
	b.WriteString("4. 推送后用一句话回复整改结果；推送失败就如实说明失败原因，不要谎称已推送。\n")
	return b.String()
}
