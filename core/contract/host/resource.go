package host

// NodeData 只包含身份与节点状态，不包含端点或代表用户列表。
type NodeData struct {
	Label     string `json:"label"`
	PathName  string `json:"path_name"`
	PublicKey string `json:"pubkey"`
	Profile   string `json:"profile"`
	Platform  string `json:"platform"`
	IsSelf    bool   `json:"is_self"`
	State     string `json:"state"`
	Lifecycle string `json:"lifecycle"`
}

// WorkspaceData 不包含源目录、转发配置或其他后端配置。
type WorkspaceData struct {
	Label          string   `json:"label"`
	PathName       string   `json:"path_name"`
	Kind           string   `json:"kind"`
	SourceKind     string   `json:"source_kind"`
	State          string   `json:"state"`
	AuthorityState string   `json:"authority_state"`
	LocalDirs      []string `json:"local_dirs"`
	LatestSnapshot *string  `json:"latest_snapshot"`
	LiveRevision   *string  `json:"live_revision"`
	CreatedAt      int64    `json:"created_at"`
}

// SnapshotData 保留复合归属与版本状态，不包含后端原生引用。
type SnapshotData struct {
	Workspace      string  `json:"workspace"`
	Base           *string `json:"base"`
	Reason         string  `json:"reason"`
	Abandoned      bool    `json:"abandoned"`
	CreatedAt      int64   `json:"created_at"`
	SourceRevision *string `json:"source_revision,omitempty"`
}

// CandidateData 不包含载荷路径、补丁内容、冲突内容或自由文本摘要。
type CandidateData struct {
	Workspace           string  `json:"workspace"`
	BaseSnapshot        string  `json:"base_snapshot"`
	BaseResourceVersion *string `json:"base_resource_version,omitempty"`
	CheckoutID          *string `json:"checkout_id,omitempty"`
	OriginKind          string  `json:"origin_kind"`
	PayloadKind         string  `json:"payload_kind"`
	State               string  `json:"state"`
	ResultSnapshot      *string `json:"result_snapshot"`
	CreatedAt           int64   `json:"created_at"`
}
