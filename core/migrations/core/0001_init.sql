-- +goose Up
CREATE TABLE outbox (
  id           TEXT PRIMARY KEY,            -- ev_
  type         TEXT NOT NULL,
  node         TEXT NOT NULL,
  resource     TEXT NOT NULL,
  seq          INTEGER NOT NULL,
  op           TEXT,
  at           INTEGER NOT NULL,
  data         TEXT NOT NULL CHECK (json_valid(data)),
  delivered_at INTEGER
) STRICT;
CREATE UNIQUE INDEX outbox_resource_seq ON outbox(resource, seq);
CREATE INDEX outbox_undelivered ON outbox(delivered_at) WHERE delivered_at IS NULL;


CREATE TABLE resource_seq (
  resource TEXT PRIMARY KEY,
  seq      INTEGER NOT NULL
) STRICT;


CREATE TABLE consumer_cursor (
  consumer   TEXT PRIMARY KEY,               -- "dashboard:<连接>" | "node:node_pc"
  last_event TEXT NOT NULL,
  updated_at INTEGER NOT NULL
) STRICT;


CREATE TABLE idempotency (
  principal  TEXT NOT NULL,
  key        TEXT NOT NULL,
  op_name    TEXT NOT NULL,
  op         TEXT NOT NULL,                  -- 第一次执行的 op_id
  result     TEXT CHECK (result IS NULL OR json_valid(result)),
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (principal, key)
) STRICT;


CREATE TABLE op_log (
  id          TEXT PRIMARY KEY,              -- op_
  parent      TEXT,
  name        TEXT NOT NULL,
  node        TEXT NOT NULL,
  entry       TEXT NOT NULL CHECK (entry IN ('mcp','cli','http','dashboard','node','internal')),
  principal   TEXT,
  client      TEXT,
  session     TEXT,
  agent       TEXT,                          -- 若由 Agent 发起：agt_ / thr_
  target      TEXT,
  started_at  INTEGER NOT NULL,
  ended_at    INTEGER,
  code        TEXT,                          -- NULL = 成功
  reason      TEXT,
  side_effect TEXT CHECK (side_effect IN ('none','possible','done')),
  work        TEXT
) STRICT;
CREATE INDEX op_log_parent  ON op_log(parent);
CREATE INDEX op_log_started ON op_log(started_at);
CREATE INDEX op_log_errors  ON op_log(code) WHERE code IS NOT NULL;


CREATE TABLE plugin (
  id             TEXT PRIMARY KEY,
  version        TEXT NOT NULL,
  kind           TEXT NOT NULL CHECK (kind IN ('builtin','external')),
  enabled        INTEGER NOT NULL CHECK (enabled IN (0,1)),
  state          TEXT NOT NULL CHECK (state IN
                   ('discovered','provisioning','ready','degraded','failed','draining','closed')),
  reason         TEXT,
  config_version INTEGER NOT NULL DEFAULT 1,
  updated_at     INTEGER NOT NULL
) STRICT;

CREATE TABLE capability (
  plugin     TEXT NOT NULL REFERENCES plugin(id),
  name       TEXT NOT NULL,
  ready      INTEGER NOT NULL CHECK (ready IN (0,1)),
  reason     TEXT,
  fix        TEXT CHECK (fix IS NULL OR json_valid(fix)),
  checked_at INTEGER NOT NULL,
  PRIMARY KEY (plugin, name)
) STRICT;


CREATE TABLE res_node (
  id           TEXT PRIMARY KEY,             -- node_
  label        TEXT NOT NULL,
  path_name    TEXT NOT NULL UNIQUE,         -- unimi://<path_name>/…；创建后不可改
  pubkey       TEXT NOT NULL,                -- "ed25519:…"
  profile      TEXT NOT NULL CHECK (profile IN ('agent','storage','relay','minimal')),
  can_act_for  TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(can_act_for)), -- [prn_…]
  trust        TEXT NOT NULL DEFAULT 'own' CHECK (trust IN ('own','family','commercial')),
  lifecycle    TEXT NOT NULL DEFAULT 'long_term' CHECK (lifecycle IN ('long_term','resident','ephemeral')),
  platform     TEXT NOT NULL CHECK (platform IN ('macos','linux','wsl','windows')),
  host_pair    TEXT,                         -- 同机双节点的另一半（Windows 节点 ⇄ WSL 节点）
  caps         TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(caps)), -- 沙箱实现、/mnt/c 挂载方式等
  sync_mode    TEXT NOT NULL DEFAULT 'idle' CHECK (sync_mode IN ('idle','linked')),
  clock_skew_ms INTEGER,                     -- 最近一次测得的偏差
  clock_checked_at INTEGER,
  is_self      INTEGER NOT NULL DEFAULT 0 CHECK (is_self IN (0,1)),
  state        TEXT NOT NULL CHECK (state IN ('trusted','revoked')),
  last_seen_at INTEGER,
  trusted_at   INTEGER NOT NULL
) STRICT;

CREATE TABLE res_node_endpoint (
  node       TEXT NOT NULL REFERENCES res_node(id),
  kind       TEXT NOT NULL CHECK (kind IN ('tailscale','cloudflare','lan','loopback')),
  addr       TEXT NOT NULL,
  priority   INTEGER NOT NULL,
  healthy    INTEGER CHECK (healthy IN (0,1)),
  rtt_ms     INTEGER,
  checked_at INTEGER,
  PRIMARY KEY (node, kind, addr)
) STRICT;


CREATE TABLE res_workspace (
  id                TEXT PRIMARY KEY,        -- ws_
  label             TEXT NOT NULL,
  path_name         TEXT NOT NULL,           -- unimi://<节点>/<path_name>；同一权威节点内唯一，不可改
  kind              TEXT NOT NULL CHECK (kind IN ('git','plain','hybrid')),
  lifetime          TEXT NOT NULL DEFAULT 'permanent' CHECK (lifetime IN ('permanent','temporary')),
  expires_at        INTEGER,                 -- temporary 必填
  attached_by       TEXT,                    -- 经 workspace.attach 加入时：apr_
  local_dirs        TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(local_dirs)), -- 节点派生目录，不进快照
  forward           TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(forward)),    -- 如 ["nas->cloud"]
  mirror            TEXT CHECK (mirror IS NULL OR json_valid(mirror)),       -- 允许补传的 GitHub 镜像 {remote, branch}
  authority_node    TEXT NOT NULL REFERENCES res_node(id),
  source_kind       TEXT NOT NULL,           -- source.access 的 Kind()
  source_path       TEXT NOT NULL,           -- 在权威节点上的路径
  next_snapshot_seq INTEGER NOT NULL DEFAULT 1,
  authority_epoch   INTEGER NOT NULL DEFAULT 1, -- 权威代数；authority.promote 时 +1
  authority_state   TEXT NOT NULL DEFAULT 'online' CHECK (authority_state IN ('online','suspect','lost','temporary','restoring')),
  temp_authority    TEXT REFERENCES res_node(id), -- 当前临时权威
  temp_gen          INTEGER NOT NULL DEFAULT 0, -- 临时权威的代数（T 后的数字）
  exclusive_thread  TEXT,                    -- 默认独占：当前占用的线程
  coordinator       TEXT,                    -- 并行时的协调者（thr_ / ses_）；有它才允许多个线程
  latest_snapshot   TEXT,
  live_revision     TEXT,                    -- 最近一次观察到的源头版本
  external_changes  INTEGER NOT NULL DEFAULT 0 CHECK (external_changes IN (0,1)),
  state             TEXT NOT NULL CHECK (state IN ('active','archived')),
  synced_at         INTEGER,                 -- 非权威节点上的副本：最后同步时间
  version           INTEGER NOT NULL DEFAULT 1,
  created_at        INTEGER NOT NULL,
  UNIQUE (authority_node, path_name)
) STRICT;


CREATE TABLE res_placement (
  workspace TEXT NOT NULL REFERENCES res_workspace(id),
  location  TEXT NOT NULL,                   -- "local" | "nas" | "cloud"
  plugin    TEXT NOT NULL,                   -- 提供该 snapshot.store 的插件
  node      TEXT,                            -- 该位置由哪个节点服务；云端为 NULL
  access    TEXT NOT NULL CHECK (access IN ('direct','restore')), -- node 为 NULL 时必须是 restore
  priority  INTEGER NOT NULL,
  policy    TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(policy)), -- 何时推送、保留几份
  PRIMARY KEY (workspace, location)
) STRICT;


CREATE TABLE res_snapshot (
  id          TEXT NOT NULL,                 -- S-0042
  workspace   TEXT NOT NULL REFERENCES res_workspace(id),
  git_commit  TEXT,                          -- "git:3fa9c2e"
  base        TEXT,                          -- 上一个快照
  reason      TEXT NOT NULL CHECK (reason IN ('manual','git','agent','prestart','checkout','attach','temporary')),
  temp_node   TEXT,                          -- 临时版本：产生它的节点
  temp_gen    INTEGER,                       -- 临时版本：第几代临时权威
  abandoned   INTEGER NOT NULL DEFAULT 0 CHECK (abandoned IN (0,1)), -- 被放弃的临时版本：保存，不删除
  keep_until  INTEGER,                       -- checkout / prestart 默认 14 天；被引用时延长
  size        INTEGER,
  created_op  TEXT NOT NULL,
  created_at  INTEGER NOT NULL,
  PRIMARY KEY (workspace, id)
) STRICT;

CREATE TABLE res_snapshot_location (
  workspace    TEXT NOT NULL,
  snapshot     TEXT NOT NULL,
  location     TEXT NOT NULL,
  state        TEXT NOT NULL CHECK (state IN
                 ('absent','queued','uploading','present','verified','failed','unreachable','forgotten')),
  native_id    TEXT,                         -- "restic:a1b2c3d4"
  bytes_done   INTEGER,
  bytes_total  INTEGER,                      -- 未知时 NULL：界面不显示百分比
  work         TEXT,                         -- 正在推送的 Work
  reason       TEXT,
  verified_at  INTEGER,
  updated_at   INTEGER NOT NULL,
  version      INTEGER NOT NULL DEFAULT 1,
  PRIMARY KEY (workspace, snapshot, location),
  FOREIGN KEY (workspace, snapshot) REFERENCES res_snapshot(workspace, id)
) STRICT;
CREATE INDEX snaploc_by_state ON res_snapshot_location(location, state);


CREATE TABLE res_candidate (
  id            TEXT PRIMARY KEY,            -- cand_
  workspace     TEXT NOT NULL REFERENCES res_workspace(id),
  base_snapshot TEXT NOT NULL,               -- 基于哪个快照改的
  origin_kind   TEXT NOT NULL CHECK (origin_kind IN ('agent','client','offline','external','temporary','coordinator')),
  origin_ref    TEXT,                        -- thr_ / ses_ / node_
  payload_kind  TEXT NOT NULL CHECK (payload_kind IN ('git_branch','patch','file_set','snapshot_chain')), -- snapshot_chain：一串临时版本
  payload_ref   TEXT NOT NULL,               -- 分支名 / 补丁文件路径 / 资源 ID
  summary       TEXT,
  state         TEXT NOT NULL CHECK (state IN
                  ('submitted','checking','clean','conflict','merged','rejected','superseded')),
  conflict      TEXT CHECK (conflict IS NULL OR json_valid(conflict)),
  decided_by    TEXT,
  decided_at    INTEGER,
  result_snapshot TEXT,                      -- 合入后产生的新快照
  created_op    TEXT NOT NULL,
  created_at    INTEGER NOT NULL,
  version       INTEGER NOT NULL DEFAULT 1
) STRICT;
CREATE INDEX candidate_open ON res_candidate(workspace, state);


CREATE TABLE authz_principal (
  id         TEXT PRIMARY KEY,               -- prn_
  label      TEXT NOT NULL,
  is_owner   INTEGER NOT NULL CHECK (is_owner IN (0,1)),
  created_at INTEGER NOT NULL
) STRICT;

CREATE TABLE authz_client (
  id         TEXT PRIMARY KEY,               -- cli_
  principal  TEXT NOT NULL REFERENCES authz_principal(id),
  label      TEXT NOT NULL,                  -- "ChatGPT" | "Gemini" | "unimi-cli@node_mac"
  auth_kind  TEXT NOT NULL CHECK (auth_kind IN ('oauth','api_key','local','node')),
  run_profile TEXT NOT NULL DEFAULT 'default', -- 决定可见工具（architecture/07-entry.md）
  created_at INTEGER NOT NULL,
  revoked_at INTEGER
) STRICT;

CREATE TABLE authz_token (
  hash       TEXT PRIMARY KEY,               -- 令牌的 SHA-256；明文从不入库
  client     TEXT NOT NULL REFERENCES authz_client(id),
  scopes     TEXT NOT NULL CHECK (json_valid(scopes)),
  -- [{"workspace":"ws_myapp","risk":["read","write"]}, {"node":"*","risk":["read"]}]
  expires_at INTEGER NOT NULL,
  revoked_at INTEGER
) STRICT;

CREATE TABLE authz_session (
  id         TEXT PRIMARY KEY,               -- ses_
  principal  TEXT NOT NULL,
  client     TEXT NOT NULL,
  workspace  TEXT,
  scopes     TEXT NOT NULL CHECK (json_valid(scopes)), -- 不超过令牌范围
  external_ref TEXT,                         -- 客户端自己的会话 ID，只作关联
  started_at INTEGER NOT NULL,
  ended_at   INTEGER
) STRICT;


CREATE TABLE authz_approval (
  id            TEXT PRIMARY KEY,            -- apr_
  kind          TEXT NOT NULL CHECK (kind IN ('operation','sandbox','attach','merge','runtime_request')),
  op_name       TEXT NOT NULL,               -- 批准后要执行的操作，如 "git.push"
  args          TEXT NOT NULL CHECK (json_valid(args)), -- 原样保存，批准的就是这些参数
  risk          TEXT NOT NULL,
  requested_by  TEXT NOT NULL,               -- thr_ / prn_
  on_behalf_of  TEXT NOT NULL,               -- 原始主体（prn_）
  requested_op  TEXT NOT NULL,
  route         TEXT NOT NULL CHECK (json_valid(route)), -- ["thr_parent","prn_owner"]：逐级上报路径
  current_step  INTEGER NOT NULL DEFAULT 0,
  reason        TEXT,                        -- 申请理由
  state         TEXT NOT NULL CHECK (state IN
                  ('reviewing','need_info','pending','approved','denied','expired','cancelled')),
                                             -- reviewing：审查链进行中；pending：等用户
  rounds        INTEGER NOT NULL DEFAULT 0,  -- need_info 补充次数
  checks        TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(checks)), -- 执行前必须通过的核查项
  decided_tier  TEXT CHECK (decided_tier IN ('rule','policy','fast','deep','user','standing')),
  decided_by    TEXT,
  decided_at    INTEGER,
  decision_note TEXT,
  executed_op   TEXT,                        -- 批准后 Unimi 代办的 op_id
  expires_at    INTEGER NOT NULL,
  created_at    INTEGER NOT NULL,
  version       INTEGER NOT NULL DEFAULT 1
) STRICT;
CREATE INDEX approval_pending ON authz_approval(state) WHERE state = 'pending';


CREATE TABLE authz_review (
  id          TEXT PRIMARY KEY,              -- rev_
  approval    TEXT NOT NULL REFERENCES authz_approval(id),
  round       INTEGER NOT NULL,
  step        INTEGER NOT NULL,              -- 在链中的位置
  reviewer    TEXT NOT NULL,                 -- "agent-review" | "jev" | …
  tier        TEXT NOT NULL CHECK (tier IN ('fast','deep')),
  decision    TEXT NOT NULL CHECK (decision IN
                ('allow','allow_with_check','need_info','deny','escalate','abstain')),
  probs       TEXT CHECK (probs IS NULL OR json_valid(probs)),
  missing     TEXT CHECK (missing IS NULL OR json_valid(missing)),
  checks      TEXT CHECK (checks IS NULL OR json_valid(checks)),
  reason      TEXT,
  model       TEXT,
  latency_ms  INTEGER,
  shadow      INTEGER NOT NULL DEFAULT 0 CHECK (shadow IN (0,1)), -- 影子模式：只记录不生效
  error       TEXT,                          -- 超时 / 出错时（decision 记为 abstain）
  created_at  INTEGER NOT NULL
) STRICT;
CREATE INDEX review_by_approval ON authz_review(approval, round, step);


CREATE TABLE authz_standing_rule (
  id          TEXT PRIMARY KEY,              -- rule_ + ULID
  workspace   TEXT,
  op_name     TEXT NOT NULL,                 -- "git.push"
  match       TEXT NOT NULL CHECK (json_valid(match)), -- 参数匹配，如 {"remote":"origin","branch":"feature/*"}
  created_by  TEXT NOT NULL,                 -- prn_
  from_approval TEXT,
  expires_at  INTEGER NOT NULL,
  revoked_at  INTEGER,
  created_at  INTEGER NOT NULL
) STRICT;


CREATE TABLE work (
  id             TEXT PRIMARY KEY,           -- w_
  op             TEXT NOT NULL,              -- 发起它的 op_id
  name           TEXT NOT NULL,              -- 操作名
  plugin         TEXT NOT NULL,
  provider_ref   TEXT,                       -- 绑定的提供者实例（不静默切换）
  config_version INTEGER NOT NULL,
  principal      TEXT,
  workspace      TEXT,
  state          TEXT NOT NULL CHECK (state IN
                   ('accepted','preparing','waiting_approval','running',
                    'cancel_requested','succeeded','failed','cancelled','unknown')),
  stage          TEXT,
  progress_done  INTEGER,
  progress_total INTEGER,
  approval       TEXT,
  code           TEXT,
  reason         TEXT,
  side_effect    TEXT CHECK (side_effect IN ('none','possible','done')),
  result         TEXT CHECK (result IS NULL OR json_valid(result)),
  created_at     INTEGER NOT NULL,
  updated_at     INTEGER NOT NULL,
  ended_at       INTEGER,
  version        INTEGER NOT NULL DEFAULT 1
) STRICT;
CREATE INDEX work_open ON work(state) WHERE ended_at IS NULL;
CREATE INDEX work_by_ws ON work(workspace, created_at);


CREATE TABLE work_attempt (
  id         TEXT PRIMARY KEY,               -- att_ + ULID
  work       TEXT NOT NULL REFERENCES work(id),
  ordinal    INTEGER NOT NULL,
  kind       TEXT NOT NULL,                  -- "restic.backup" | "rclone.copy" | "git.push" | "sandbox.start"
  intent     TEXT NOT NULL CHECK (json_valid(intent)),  -- 要做什么、对什么目标、外部可查询的标识
  state      TEXT NOT NULL CHECK (state IN ('intended','started','succeeded','failed','unknown')),
  result     TEXT CHECK (result IS NULL OR json_valid(result)),
  started_at INTEGER,
  ended_at   INTEGER,
  UNIQUE (work, ordinal)
) STRICT;


CREATE TABLE work_lease (
  id          TEXT PRIMARY KEY,              -- ls_
  resource    TEXT NOT NULL,                 -- "plugin:restic" | "ws_myapp" | "sbx_…"
  holder_kind TEXT NOT NULL CHECK (holder_kind IN ('work','thread','session','mount')),
  holder      TEXT NOT NULL,
  exclusive   INTEGER NOT NULL CHECK (exclusive IN (0,1)),
  expires_at  INTEGER NOT NULL,
  renewed_at  INTEGER NOT NULL
) STRICT;
CREATE INDEX lease_by_resource ON work_lease(resource);


CREATE TABLE audit (
  id        TEXT PRIMARY KEY,                -- aud_ + ULID
  at        INTEGER NOT NULL,
  op        TEXT NOT NULL,
  principal TEXT,
  client    TEXT,
  session   TEXT,
  agent     TEXT,
  action    TEXT NOT NULL,                   -- 操作名
  resource  TEXT,
  risk      TEXT NOT NULL,
  decision  TEXT NOT NULL CHECK (decision IN ('allowed','denied','approved','executed')),
  approval  TEXT,
  code      TEXT,
  details   TEXT CHECK (details IS NULL OR json_valid(details)) -- 脱敏后
) STRICT;
CREATE INDEX audit_at ON audit(at);
CREATE INDEX audit_resource ON audit(resource, at);


CREATE TABLE sync_peer (
  peer          TEXT PRIMARY KEY REFERENCES res_node(id),
  mode          TEXT NOT NULL CHECK (mode IN ('idle','linked')),
  link_reasons  TEXT NOT NULL DEFAULT '[]' CHECK (json_valid(link_reasons)), -- ["exec:w_…","thread:thr_…"]
  last_summary_at INTEGER,
  last_seen_at  INTEGER,
  stale         INTEGER NOT NULL DEFAULT 0 CHECK (stale IN (0,1))
) STRICT;
