-- 反应状态机（#123，规格-数据表 · reactions）：一张票的一类反应一行，记状态、已触发次数与轮询节奏。
-- 七类各自独立轮询，因此节奏字段按行存，不共享一个全局 next_check_at。
--
-- state：pending（待处理，继续盯）/ fired（已触发续跑）/ exhausted（已用尽，次数到上限）/
--        escalated（已升级，交给人）。
-- attempts 是已触发的续跑次数；poll_failures 是连续探测失败次数，只用来算退避，与 attempts 分开，
-- 免得「探测了很多次但一次没触发」被误判成用尽。正常没命中按周期继续查，不退避。
-- next_check_at / last_checked_at / cooldown_until 用 Unix 纳秒（INTEGER），避免 RFC3339 变长小数位
-- 让字符串比较与时间先后不一致（与 012_writeback_outbox 同口径）；created_at / updated_at 用 RFC3339 文本便于排查。
-- fingerprint 是本次外部事实的指纹，fired_fingerprint 是上次真正触发时的指纹：两者相同即同一事实抖动，不重复触发。
-- enabled=0 表示按票关停这一类，该类不再对这张票探测（不影响其他票、其他类）。
CREATE TABLE IF NOT EXISTS reactions (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    issue_id         TEXT NOT NULL,
    kind             TEXT NOT NULL,
    state            TEXT NOT NULL DEFAULT 'pending',
    attempts         INTEGER NOT NULL DEFAULT 0,
    poll_failures    INTEGER NOT NULL DEFAULT 0,
    enabled          INTEGER NOT NULL DEFAULT 1,
    last_checked_at  INTEGER NOT NULL DEFAULT 0,
    next_check_at    INTEGER NOT NULL DEFAULT 0,
    cooldown_until   INTEGER NOT NULL DEFAULT 0,
    fingerprint      TEXT NOT NULL DEFAULT '',
    fired_fingerprint TEXT NOT NULL DEFAULT '',
    payload          TEXT NOT NULL DEFAULT '{}',
    detail           TEXT NOT NULL DEFAULT '',
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL,
    UNIQUE (issue_id, kind)
);
CREATE INDEX IF NOT EXISTS idx_reactions_state_next ON reactions (state, next_check_at);
CREATE INDEX IF NOT EXISTS idx_reactions_kind_state ON reactions (kind, state);
