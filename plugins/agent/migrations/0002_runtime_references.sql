-- 实例、桥接内部 ID 与 SDK 原生 ID 是三个独立坐标。
ALTER TABLE p_agent_thread ADD COLUMN runtime_instance TEXT;
ALTER TABLE p_agent_thread ADD COLUMN runtime_id TEXT;
ALTER TABLE p_agent_thread ADD COLUMN runtime_cursor TEXT NOT NULL DEFAULT '';
ALTER TABLE p_agent_turn ADD COLUMN runtime_id TEXT;
ALTER TABLE p_agent_item ADD COLUMN native_id TEXT;
CREATE UNIQUE INDEX p_agent_thread_runtime ON p_agent_thread(instance,runtime_instance,runtime_id) WHERE runtime_id IS NOT NULL;
CREATE UNIQUE INDEX p_agent_turn_runtime ON p_agent_turn(thread,runtime_id) WHERE runtime_id IS NOT NULL;
CREATE UNIQUE INDEX p_agent_item_native ON p_agent_item(turn,native_id) WHERE native_id IS NOT NULL;
CREATE UNIQUE INDEX p_agent_request_native ON p_agent_request(thread,native_request_id);
