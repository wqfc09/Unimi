// 由 schemagen 生成，请勿手改。

export interface core_core_authz_DelegationListInput {
  "delegate_node"?: string;
  "principal"?: string;
}

export interface core_core_authz_DelegationSetInput {
  "delegate_node": string;
  "principal": string;
  "workspace"?: string;
  "allow": string[];
}

export interface core_core_authz_DelegationTargetInput {
  "delegate_node": string;
  "principal": string;
  "workspace"?: string;
}

export interface core_core_authz_SessionEndInput {
  "session": string;
}

export interface core_core_authz_SessionStartInput {
  "workspace"?: string;
  "external_ref"?: string;
}

export interface core_core_authz_SyncDelegationListInput {
  "delegate_node"?: string;
}

export interface core_core_authz_SyncDelegationResetInput {
  "delegate_node": string;
}

export interface core_core_authz_SyncDelegationSetInput {
  "delegate_node": string;
  "operations": string[];
  "resources": string[];
  "expires_at": number;
}

export interface core_core_config_TestInput {
  "path"?: string;
}

export interface core_core_dispatch_SearchInput {
  "query"?: string;
}

export interface core_core_janitor_RunInput {
  "items"?: {
  "kind": string;
  "id": string;
}[];
}

export interface core_core_obs_TraceInput {
  "workspace"?: string;
  "op": string;
}

export interface core_core_resource_CandidateRejectInput {
  "workspace": string;
  "candidate": string;
  "note": string;
}

export interface core_core_resource_NodeInput {
  "node": string;
}

export interface core_core_resource_NodeUpdateInput {
  "node": string;
  "label"?: string | null;
  "lifecycle"?: "long_term" | "resident" | "ephemeral" | null;
  "trust"?: "own" | "family" | "commercial" | null;
}

export interface core_core_resource_PathInput {
  "path": string;
  "workspace"?: string;
}

export interface core_core_resource_RegisterInput {
  "workspace": string;
  "label": string;
  "kind": "git" | "plain" | "hybrid";
  "node": string;
  "path": string;
  "path_name"?: string;
}

export interface core_core_resource_SnapshotCopyInput {
  "workspace": string;
  "snapshot": string;
  "from": string;
  "to": string;
}

export interface core_core_resource_SnapshotCreateInput {
  "workspace": string;
  "note"?: string;
}

export interface core_core_resource_SnapshotLocationInput {
  "workspace": string;
  "snapshot": string;
  "location": string;
}

export interface core_core_resource_SnapshotRestoreInput {
  "workspace": string;
  "snapshot": string;
  "dst": string;
}

export interface core_core_resource_SubmitInput {
  "workspace": string;
  "checkout_id"?: string;
  "replica_id"?: string;
  "summary"?: string;
}

export interface core_core_resource_WorkspaceInput {
  "workspace": string;
}

export interface core_core_sync_PeerModeSetInput {
  "peer": string;
  "mode": "idle" | "linked";
}

export interface core_core_sync_PeerResourceDeleteInput {
  "peer": string;
  "resource_id": string;
}

export interface core_core_sync_PeerResourceListInput {
  "peer"?: string;
}

export interface core_core_sync_PeerResourceSetInput {
  "peer": string;
  "resource_id": string;
  "enabled": boolean;
}

export interface core_core_sync_PullInput {
  "resource_ids": string[];
  "since": Record<string, string>;
}

export interface core_core_sync_ResyncInput {
  "resource_id": string;
}

export interface core_core_sync_SummaryInput {
  "resource_ids": string[];
}

export interface core_core_work_WaitInput {
  "work": string;
  "timeout"?: number;
}

export interface core_core_work_WorkInput {
  "work": string;
}

export interface plugins_agent_CompleteInput {
  "thread": string;
  "plan"?: string;
  "handoff"?: string;
}

export interface plugins_agent_ComputeSelectionInput {
  "mode": "auto" | "explicit" | "agent";
  "requested_node"?: string;
  "instance_node": string;
  "storage_node": string;
  "candidate_nodes": string[];
  "authorized_nodes": string[];
  "runtime_ready": boolean;
  "sandbox_ready": boolean;
}

export interface plugins_agent_IdentityInput {
  "label": string;
  "instance": string;
  "workspace": string;
  "mode": string;
  "model"?: string;
  "resident"?: boolean;
}

export interface plugins_agent_InstanceInput {
  "instance": string;
  "deep"?: boolean;
}

export interface plugins_agent_ItemListInput {
  "thread": string;
  "limit"?: number;
  "cursor"?: string;
  "verbose"?: boolean;
}

export interface plugins_agent_RespondInput {
  "request": string;
  "option_id": string;
  "text"?: string;
  "fields"?: Record<string, string>;
}

export interface plugins_agent_ThreadInput {
  "thread": string;
}

export interface plugins_agent_ThreadListInput {
  "workspace": string;
  "identity"?: string;
}

export interface plugins_agent_ThreadStartInput {
  "identity": string;
  "task": string;
  "snapshot"?: string;
  "session"?: string;
  "compute_mode"?: string;
  "compute_node"?: string;
  "source_node"?: string;
  "target_node"?: string;
  "revision"?: string;
  "node"?: string;
}

export interface plugins_agent_TurnInput {
  "thread": string;
  "message": string;
}

export interface plugins_browser_PlaywrightInput {
  "id": string;
  "url": string;
  "steps"?: {
  "action": "click" | "fill" | "press" | "wait";
  "selector": string;
  "value"?: string;
}[];
  "selector": string;
  "extract": "text" | "count";
}

export interface plugins_collaboration_collab_AckInput {
  "message": string;
}

export interface plugins_collaboration_collab_ListInput {
  "limit"?: number;
  "before"?: string;
  "include_processed"?: boolean;
}

export interface plugins_collaboration_collab_NoteAddInput {
  "kind": "finding" | "decision" | "gotcha" | "handoff";
  "scope": "personal" | "workspace" | "session" | "work";
  "scope_ref"?: string;
  "session"?: string;
  "body": string;
  "supersedes"?: string;
}

export interface plugins_collaboration_collab_NoteListInput {
  "scope": "personal" | "workspace" | "session" | "work";
  "scope_ref"?: string;
  "limit"?: number;
  "before"?: string;
}

export interface plugins_collaboration_collab_PlanGetInput {
  "plan": string;
}

export interface plugins_collaboration_collab_PlanUpdateInput {
  "plan"?: string;
  "workspace": string;
  "session": string;
  "goal": string;
  "state": "active" | "done" | "abandoned";
  "expected_version": number;
  "steps": {
  "ordinal": number;
  "title": string;
  "state": string;
  "claimed_by"?: string | null;
  "lease"?: string | null;
  "evidence"?: string | null;
}[];
}

export interface plugins_collaboration_collab_SendInput {
  "to"?: string;
  "body": Record<string, unknown>;
}

export interface plugins_computer_use_ClickInput {
  "app_id": string;
  "identifier": string;
}

export interface plugins_computer_use_InspectInput {
  "app_id": string;
  "identifier"?: string;
}

export interface plugins_computer_use_TypeInput {
  "app_id": string;
  "identifier": string;
  "text": string;
}

export interface plugins_computer_use_agent_CUAReferenceInput {
  "id": string;
}

export interface plugins_computer_use_agent_CUAResetInput {
  "id": string;
  "session": string;
}

export interface plugins_computer_use_agent_CUARunInput {
  "image_mode"?: "auto" | "original" | "jpeg" | "base64" | "link";
  "id": string;
  "session": string;
  "code": string;
  "description": string;
}

export interface plugins_development_ContextInput {

}

export interface plugins_development_DecisionInput {
  "id": string;
  "decision": string;
}

export interface plugins_development_ProposeInput {
  "path": string;
  "revision": string;
  "content": string;
  "summary": string;
}

export interface plugins_development_ReadInput {
  "path": string;
}

export interface plugins_execution_exec_AttachInput {
  "work": string;
  "cursor"?: number;
  "raw"?: boolean;
}

export interface plugins_execution_exec_InputInput {
  "work": string;
  "data": string;
  "eof"?: boolean;
}

export interface plugins_execution_exec_RunInput {
  "node"?: string;
  "workspace"?: string;
  "cwd"?: string;
  "argv"?: string[];
  "script"?: string;
  "view"?: string;
  "env"?: Record<string, string>;
  "timeout_ms"?: number;
  "pty"?: boolean;
}

export interface plugins_filesystem_files_EditInput {
  "workspace": string;
  "path": string;
  "old": string;
  "new": string;
  "revision": string;
}

export interface plugins_filesystem_files_ExcerptInput {
  "workspace": string;
  "path": string;
  "query"?: string;
  "offset"?: number;
  "limit"?: number;
}

export interface plugins_filesystem_files_ListInput {
  "workspace"?: string;
  "path": string;
  "recursive"?: boolean;
}

export interface plugins_filesystem_files_ReadBatchInput {
  "files": {
  "path": string;
  "range"?: {
  "start": number;
  "end"?: number | null;
} | null;
}[];
  "per_file_max_bytes"?: number;
  "total_max_bytes"?: number;
  "mode"?: "text";
}

export interface plugins_filesystem_files_ReadInput {
  "workspace"?: string;
  "path": string;
  "range"?: {
  "start": number;
  "end"?: number | null;
} | null;
  "encoding"?: "utf-8" | "UTF-8";
  "line_offset"?: number;
  "line_limit"?: number;
}

export interface plugins_filesystem_files_SearchInput {
  "path": string;
  "query": string;
  "glob"?: string;
}

export interface plugins_filesystem_files_StatInput {
  "workspace"?: string;
  "path": string;
}

export interface plugins_filesystem_files_TransferReadInput {
  "workspace"?: string;
  "path": string;
  "offset": number;
  "revision": string;
}

export interface plugins_filesystem_files_TransferWriteInput {
  "workspace"?: string;
  "path": string;
  "if_revision": string;
  "session": string;
  "offset": number;
  "size": number;
  "data": string;
}

export interface plugins_filesystem_files_WorkspaceCheckoutInput {
  "workspace": string;
  "snapshot": string;
}

export interface plugins_filesystem_files_WriteInput {
  "workspace"?: string;
  "path": string;
  "content": string;
  "if_revision": string;
}

export interface plugins_filesystem_files_agent_EditInput {
  "id": string;
  "path": string;
  "old": string;
  "new": string;
  "revision": string;
}

export interface plugins_filesystem_files_agent_GitInput {
  "id": string;
}

export interface plugins_filesystem_files_agent_ListInput {
  "id": string;
  "path": string;
}

export interface plugins_filesystem_files_agent_ReadInput {
  "offset"?: number;
  "limit"?: number;
  "query"?: string;
  "id": string;
  "path": string;
}

export interface plugins_filesystem_files_agent_WriteInput {
  "id": string;
  "path": string;
  "content": string;
  "revision": string;
}

export interface plugins_runtime_agent_env_cloud_AdminCancelInput {
  "id": string;
  "work": string;
}

export interface plugins_runtime_agent_env_cloud_ContextInput {

}

export interface plugins_runtime_agent_env_cloud_DescribeInput {
  "id": string;
  "tool": string;
}

export interface plugins_runtime_agent_env_cloud_InspectInput {
  "id": string;
}

export interface plugins_runtime_agent_env_cloud_InvokeInput {
  "id": string;
  "tool": string;
  "args": Record<string, unknown>;
}

export interface plugins_runtime_agent_env_cloud_SearchInput {
  "id": string;
  "category"?: string;
  "query"?: string;
}

export interface plugins_runtime_agent_env_cloud_SetInput {
  "id": string;
  "enabled": boolean;
}

export interface plugins_runtime_agent_env_cloud_SkillInput {
  "id": string;
  "skill": string;
}

export interface plugins_runtime_agent_env_cloud_StatusInput {

}

export interface plugins_testing_echo_Input {
  "message": string;
  "child"?: boolean;
}

export interface plugins_transport_ssh_SFTPInput {
  "offset"?: number;
  "id": string;
  "path": string;
}

export interface plugins_transport_ssh_SSHInput {
  "id": string;
  "command": string;
}

export interface plugins_unimi_tools_AttachInput {
  "id": string;
  "work": string;
  "cursor"?: number;
}

export interface plugins_unimi_tools_BatchInput {
  "id": string;
  "steps": {
  "tool": string;
  "args": Record<string, unknown>;
}[];
}

export interface plugins_unimi_tools_ListInput {
  "id": string;
}

export interface plugins_unimi_tools_RunInput {
  "id": string;
  "command": string;
}

export interface plugins_unimi_tools_WaitInput {
  "id": string;
  "work": string;
  "timeout"?: number;
}

export interface plugins_unimi_tools_WorkInput {
  "id": string;
  "work": string;
}
