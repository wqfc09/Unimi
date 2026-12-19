CREATE TABLE p_agent_runtime_instance (
  id             TEXT PRIMARY KEY,           -- rti_ + 名称，如 rti_claude_main
  driver         TEXT NOT NULL CHECK (driver IN ('claude','codex','opencode','pi')),
  node           TEXT NOT NULL,
  label          TEXT NOT NULL,
  credential_ref TEXT,                       -- secret:// 引用；多数情况为 NULL（走 Magpie）
  caps           TEXT CHECK (caps IS NULL OR json_valid(caps)), -- 最近一次 Info().Caps
  caps_version   TEXT,                       -- 探测时的 SDK 版本
  bridge         TEXT,                       -- "runtime-t3@0.3.1+t3code:<commit>"
  enabled        INTEGER NOT NULL CHECK (enabled IN (0,1)),
  status         TEXT,                       -- Probe 结果
  probed_at      INTEGER
) STRICT;

CREATE TABLE p_agent_identity (
  id          TEXT PRIMARY KEY,              -- agt_
  label       TEXT NOT NULL,
  instance    TEXT NOT NULL REFERENCES p_agent_runtime_instance(id),
  workspace   TEXT,
  model       TEXT NOT NULL DEFAULT 'default',
  mode        TEXT NOT NULL,                 -- 必须在实例能力的 NativeModes 内
  parent      TEXT,                          -- 父 Agent
  resident    INTEGER NOT NULL DEFAULT 0 CHECK (resident IN (0,1)), -- 常驻 Agent
  node        TEXT,                          -- 常驻身份的当前宿主；同一身份只有一个
  wake        TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(wake)), -- [{"cron":"30 8 * * *","prompt":"汇总进展"}]
  exec_nodes  TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(exec_nodes)), -- exec.run 可直接使用的节点
  home_volume TEXT,                          -- 私有 Home 卷（按身份 + 节点）
  created_at  INTEGER NOT NULL
) STRICT;

CREATE TABLE p_agent_thread (
  id           TEXT PRIMARY KEY,             -- thr_
  identity     TEXT NOT NULL REFERENCES p_agent_identity(id),
  instance     TEXT NOT NULL,
  native_id    TEXT,                         -- "claude:sess_xyz"
  node         TEXT NOT NULL,
  workspace    TEXT,
  checkout     TEXT,                         -- p_filesystem_checkout.id
  sandbox      TEXT,                         -- p_sandbox_sandbox.id
  forked_from  TEXT,                         -- thr_
  forked_at_turn TEXT,
  handoff_note TEXT,                         -- 无原生 fork 时带入的 SBAR
  state        TEXT NOT NULL CHECK (state IN ('starting','idle','running','waiting','completing','packed','ended','broken')),
  background_pending INTEGER NOT NULL DEFAULT 0 CHECK (background_pending IN (0,1)),
  completed_at INTEGER,                      -- complete 完成时间
  complete_kind TEXT CHECK (complete_kind IN ('agent','machine','forced')), -- agent：Agent 自己完成；machine：Unimi 生成机器交接；forced：用户强制结束
  last_input_at INTEGER,                     -- 一次性节点 45 分钟规则的计时起点
  session_pack TEXT,                         -- spk_
  work         TEXT,                         -- 整个线程对应的 Work
  started_at   INTEGER NOT NULL,
  ended_at     INTEGER,
  version      INTEGER NOT NULL DEFAULT 1
) STRICT;

CREATE TABLE p_agent_turn (
  id            TEXT PRIMARY KEY,            -- trn_
  thread        TEXT NOT NULL REFERENCES p_agent_thread(id),
  ordinal       INTEGER NOT NULL,
  native_id     TEXT,
  input_ref     TEXT NOT NULL,               -- 输入消息（存在 item 表，ordinal=0）
  state         TEXT NOT NULL CHECK (state IN
                  ('queued','starting','running','interrupt_requested',
                   'completed','interrupted','cancelled','failed','unknown')),
  failure_kind  TEXT CHECK (failure_kind IN
                  ('usage_limit','auth','provider_error','process_exit','sandbox','internal')),
  failure_msg   TEXT,
  retry_at      INTEGER,                     -- usage_limit 的重置时间
  served_model  TEXT,                        -- 实际服务的模型（能报告时）
  tokens_in     INTEGER,
  tokens_out    INTEGER,
  started_at    INTEGER,
  ended_at      INTEGER,
  UNIQUE (thread, ordinal)
) STRICT;

CREATE TABLE p_agent_item (
  id         TEXT PRIMARY KEY,               -- itm_ + ULID
  turn       TEXT NOT NULL REFERENCES p_agent_turn(id),
  ordinal    INTEGER NOT NULL,
  kind       TEXT NOT NULL CHECK (kind IN
               ('user_message','assistant_message','reasoning','tool_call','command','file_change','plan')),
  status     TEXT CHECK (status IN ('running','done','failed','declined')),
  data       TEXT NOT NULL CHECK (json_valid(data)), -- 大输出截断，全文存 runs/ 目录并引用
  created_at INTEGER NOT NULL,
  UNIQUE (turn, ordinal)
) STRICT;

CREATE TABLE p_agent_request (
  id                TEXT PRIMARY KEY,        -- req_ + ULID
  thread            TEXT NOT NULL,
  turn              TEXT,
  kind              TEXT NOT NULL CHECK (kind IN ('approval','question')),
  native_request_id TEXT NOT NULL,
  title             TEXT NOT NULL,
  options           TEXT NOT NULL CHECK (json_valid(options)), -- [{id, label}]，id 为 SDK 原值
  state             TEXT NOT NULL CHECK (state IN ('open','resolved','not_resumable','expired')),
  approval          TEXT,                    -- 转为 authz_approval 时关联
  answer            TEXT CHECK (answer IS NULL OR json_valid(answer)),
  opened_at         INTEGER NOT NULL,
  resolved_at       INTEGER
) STRICT;
