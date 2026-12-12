-- 运行历史表 runs 增加回合序号 turn_seq（#110）：一次 agent 回合一行 runs，回合序号逐次递增，
-- 用来看这张票改了几轮。attempt 继续表示认领次数，不复用（见阶段二 design §3.1、§8-D1）。
-- run_events 的回合号写进 data.turn，不新增事件列。
ALTER TABLE runs ADD COLUMN turn_seq INTEGER NOT NULL DEFAULT 1;
