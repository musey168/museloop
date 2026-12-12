-- 待确认收件箱（#119，docs/规格-数据表.md · inbox）：人工门 / 最终人工验收 / 升级
-- 三类需要人介入的票统一在这里等人答复。入队条件在 store 层强制（只有 waiting_human 的票能入队），
-- 门禁没过的票不会出现在收件箱。本表永久保留（ADR 0016），已处理条目不删，留痕可回查。
-- kind：human_gate（人工门）/ verify_final（最终人工验收）/ escalation（升级为需要人）。
-- state：pending（待处理）/ approved（已批准）/ rejected（已驳回）/ rerun（已补充上下文重跑）。
-- evidence 是给人看的证据（JSON：run_id、PR、门禁输出摘要等）；options 是可选动作（JSON 数组）。
-- decision / note / decided_at 记录人的答复与去向，答复后不可改。
CREATE TABLE IF NOT EXISTS inbox (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    issue_id    TEXT NOT NULL,
    kind        TEXT NOT NULL,
    state       TEXT NOT NULL DEFAULT 'pending',
    prompt      TEXT NOT NULL,
    options     TEXT NOT NULL DEFAULT '[]',
    evidence    TEXT NOT NULL DEFAULT '{}',
    decision    TEXT NOT NULL DEFAULT '',
    note        TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    decided_at  TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_inbox_state_created ON inbox (state, created_at);
CREATE UNIQUE INDEX IF NOT EXISTS idx_inbox_pending_gate ON inbox (issue_id, kind) WHERE state = 'pending';
