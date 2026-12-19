-- +goose Up
-- 动作数组按 read、write、exec 固定顺序保存，[] 表示显式拒绝。
CREATE TABLE authz_node_delegation (
  delegate_node TEXT NOT NULL REFERENCES res_node(id),
  principal TEXT NOT NULL REFERENCES authz_principal(id),
  allow TEXT NOT NULL CHECK (allow IN ('[]','["read"]','["write"]','["exec"]','["read","write"]','["read","exec"]','["write","exec"]','["read","write","exec"]')),
  updated_at INTEGER NOT NULL,
  updated_by TEXT NOT NULL REFERENCES authz_principal(id),
  PRIMARY KEY (delegate_node, principal)
) STRICT;

-- 保存可信入口确认的来源节点；本机调用保留 NULL。
ALTER TABLE op_log ADD COLUMN via_node TEXT;
ALTER TABLE audit ADD COLUMN via_node TEXT;

CREATE TABLE authz_workspace_delegation (
  delegate_node TEXT NOT NULL REFERENCES res_node(id),
  principal TEXT NOT NULL REFERENCES authz_principal(id),
  workspace TEXT NOT NULL REFERENCES res_workspace(id),
  allow TEXT NOT NULL CHECK (allow IN ('[]','["read"]','["write"]','["exec"]','["read","write"]','["read","exec"]','["write","exec"]','["read","write","exec"]')),
  updated_at INTEGER NOT NULL,
  updated_by TEXT NOT NULL REFERENCES authz_principal(id),
  PRIMARY KEY (delegate_node, principal, workspace)
) STRICT;
