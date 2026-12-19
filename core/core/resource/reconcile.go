package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
)

// Reconcile 只核对 Core 文件取件与候选提交；无法证明结果时返回可终结的失败观察，
// 保留受控副本供人工检查，避免新引入的 Work 永久停在 unknown。
func (m *Manager) Reconcile(ctx context.Context, open []host.WorkRecord) ([]host.Observation, error) {
	observations := make([]host.Observation, 0, len(open))
	for _, record := range open {
		var observation host.Observation
		switch record.Name {
		case "workspace.checkout":
			observation = m.reconcileCheckout(ctx, record)
		case "workspace.submit":
			observation = m.reconcileSubmit(ctx, record)
		default:
			continue
		}
		observations = append(observations, observation)
	}
	return observations, nil
}

type checkoutReconcileIntent struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Snapshot  string `json:"snapshot"`
	Requester string `json:"requester"`
	Method    string `json:"method"`
	Location  string `json:"location"`
	Freshness string `json:"freshness"`
	PathRef   string `json:"path_ref"`
}

func (m *Manager) reconcileCheckout(ctx context.Context, record host.WorkRecord) host.Observation {
	var intent checkoutReconcileIntent
	if !decodeAttemptIntent(record, "filesystem.checkout.restore", &intent) || intent.ID == "" {
		return reconcileFailure(record, errs.New(errs.InvalidInput, "checkout_intent_missing", "取件任务缺少可核对的取件编号"), "checkout:intent")
	}
	var workspace, snapshot, requester, method, location, path string
	var freshness string
	var released sql.NullInt64
	var baseVersion sql.NullInt64
	var createdAt int64
	err := m.state.DB().QueryRowContext(ctx, `SELECT workspace,snapshot,requester,method,coalesce(location,''),freshness,coalesce(path,''),base_resource_version,created_at,released_at FROM p_filesystem_checkout WHERE id=?`, intent.ID).Scan(&workspace, &snapshot, &requester, &method, &location, &freshness, &path, &baseVersion, &createdAt, &released)
	if errors.Is(err, sql.ErrNoRows) {
		return reconcileFailure(record, errs.New(errs.NotFound, "checkout_not_persisted", "取件登记不存在，无法确认恢复结果"), "checkout:"+intent.ID)
	}
	if err != nil {
		return reconcileFailure(record, errs.Wrap(err, errs.Unavailable, "checkout_reconcile_unavailable", "无法核对取件登记"), "checkout:"+intent.ID)
	}
	if intent.PathRef != "" && intent.PathRef != intent.ID {
		return reconcileFailure(record, errs.New(errs.Conflict, "checkout_record_mismatch", "取件任务意图的受控路径引用不一致"), "checkout:"+intent.ID)
	}
	if intent.Method != "" && intent.Method != "blocked" {
		return reconcileFailure(record, errs.New(errs.Conflict, "checkout_record_mismatch", "取件任务意图的方法不一致"), "checkout:"+intent.ID)
	}
	if workspace != intent.Workspace || snapshot != intent.Snapshot || requester != intent.Requester || location != intent.Location || freshness != intent.Freshness {
		return reconcileFailure(record, errs.New(errs.Conflict, "checkout_record_mismatch", "取件登记与原任务意图不一致"), "checkout:"+intent.ID)
	}
	validPath := checkoutPathMatches(path, m.checkoutRoot, intent.ID)
	if method == "restic_restore" && validPath && !released.Valid {
		data := map[string]any{"id": intent.ID, "workspace": workspace, "snapshot": snapshot, "requester": requester, "method": method, "location": location, "freshness": freshness, "path_ref": intent.ID, "created_at": createdAt}
		if baseVersion.Valid {
			data["base_resource_version"] = strconv.FormatInt(baseVersion.Int64, 10)
		}
		return reconcileSuccess(record, data, "checkout:"+intent.ID)
	}
	return reconcileFailure(record, errs.New(errs.Precondition, "checkout_restore_not_persisted", "取件恢复没有形成可确认的成功登记，副本保留待检查"), "checkout:"+intent.ID)
}

type submitReconcileIntent struct {
	Candidate    string `json:"candidate"`
	Workspace    string `json:"workspace,omitempty"`
	BaseSnapshot string `json:"base_snapshot,omitempty"`
	CheckoutID   string `json:"checkout_id,omitempty"`
	ReplicaID    string `json:"replica_id,omitempty"`
}

func (m *Manager) reconcileSubmit(ctx context.Context, record host.WorkRecord) host.Observation {
	var intent submitReconcileIntent
	if !decodeAttemptIntent(record, "candidate.submit", &intent) || intent.Candidate == "" {
		return reconcileFailure(record, errs.New(errs.InvalidInput, "candidate_intent_missing", "候选任务缺少可核对的候选编号"), "candidate:intent")
	}
	if err := validateCandidateID(intent.Candidate); err != nil {
		return reconcileFailure(record, err, "candidate:"+intent.Candidate)
	}
	if intent.ReplicaID != "" {
		return m.reconcileReplicaSubmit(ctx, record, intent)
	}
	var payloadArtifact, checkoutID, workspace, state, payloadKind, candidateReplica string
	if err := m.state.DB().QueryRowContext(ctx, `SELECT workspace,state,payload_kind,coalesce(checkout_id,''),coalesce(payload_artifact,''),coalesce(replica_id,'') FROM res_candidate WHERE id=?`, intent.Candidate).Scan(&workspace, &state, &payloadKind, &checkoutID, &payloadArtifact, &candidateReplica); err == nil {
		// Older persisted Work intents did not include ReplicaID. A Core
		// candidate row with patch/opaque-artifact semantics is enough to
		// route recovery to the Replica-specific checks below.
		if intent.ReplicaID == "" && candidateReplica != "" && payloadKind == "patch" && checkoutID == "" {
			intent.ReplicaID = candidateReplica
			return m.reconcileReplicaSubmit(ctx, record, intent)
		}
		if workspace != record.Workspace || checkoutID == "" || !candidateArtifactMatches(payloadArtifact, m.candidateRoot, intent.Candidate) {
			return reconcileFailure(record, errs.New(errs.Conflict, "candidate_record_mismatch", "候选登记与原任务载荷不一致"), "candidate:"+intent.Candidate)
		}
		if summary, summaryErr := m.candidateSummary(ctx, record.Workspace, intent.Candidate); summaryErr == nil {
			return reconcileSuccess(record, summary, "candidate:"+intent.Candidate)
		}
	} else if errs.Normalize(err) != nil && errs.Normalize(err).Code != errs.NotFound {
		return reconcileFailure(record, err, "candidate:"+intent.Candidate)
	}
	artifact := filepath.Join(m.candidateRoot, intent.Candidate)
	if _, err := os.Lstat(artifact); err == nil {
		return reconcileFailure(record, errs.New(errs.Unavailable, "candidate_not_persisted", "候选未登记但私有载荷仍保留，需人工决定"), "candidate:"+intent.Candidate)
	} else if !errors.Is(err, os.ErrNotExist) {
		return reconcileFailure(record, errs.Wrap(err, errs.Unavailable, "candidate_reconcile_unavailable", "无法核对候选载荷"), "candidate:"+intent.Candidate)
	}
	return reconcileFailure(record, errs.New(errs.Precondition, "candidate_not_persisted", "候选登记与私有载荷均不存在"), "candidate:"+intent.Candidate)
}

// reconcileReplicaSubmit handles the direct workspace.submit(replica_id) path.
// A Replica candidate stores an opaque ChangeSet ref, so the checkout-path
// reconciliation rules above do not apply. Core only reports success after it
// can prove the candidate row, its artifact ownership, and the candidate_ref
// binding on the retained Replica all agree.
func (m *Manager) reconcileReplicaSubmit(ctx context.Context, record host.WorkRecord, intent submitReconcileIntent) host.Observation {
	if err := validateReplicaID(intent.ReplicaID); err != nil {
		return reconcileFailure(record, err, "replica:"+intent.ReplicaID)
	}
	if intent.Workspace != "" && intent.Workspace != record.Workspace {
		return reconcileFailure(record, errs.New(errs.Conflict, "replica_candidate_record_mismatch", "Replica 候选任务与工作区不一致"), "replica:"+intent.ReplicaID)
	}
	var workspace, state, payloadKind, payloadRef, candidateReplica, checkoutID, candidateSnapshot string
	err := m.state.DB().QueryRowContext(ctx, `SELECT workspace,state,payload_kind,coalesce(payload_ref,''),coalesce(replica_id,''),coalesce(checkout_id,''),base_snapshot FROM res_candidate WHERE id=?`, intent.Candidate).
		Scan(&workspace, &state, &payloadKind, &payloadRef, &candidateReplica, &checkoutID, &candidateSnapshot)
	if err == nil {
		if workspace != record.Workspace || candidateReplica != intent.ReplicaID || payloadKind != "patch" || checkoutID != "" || payloadRef == "" || !validOpaqueArtifactRef(payloadRef) || (intent.BaseSnapshot != "" && candidateSnapshot != intent.BaseSnapshot) {
			return reconcileFailure(record, errs.New(errs.Conflict, "replica_candidate_record_mismatch", "Replica 候选登记与原任务载荷不一致"), "replica:"+intent.ReplicaID)
		}
		var artifactReplica, artifactKind string
		var artifactReleased sql.NullInt64
		if artifactErr := m.state.DB().QueryRowContext(ctx, `SELECT replica,kind,released_at FROM res_replica_artifact WHERE ref=?`, payloadRef).Scan(&artifactReplica, &artifactKind, &artifactReleased); artifactErr != nil {
			if errors.Is(artifactErr, sql.ErrNoRows) {
				return reconcileFailure(record, errs.New(errs.UnknownOutcome, "replica_candidate_artifact_unknown", "Replica 候选的 ChangeSet 登记缺失，结果无法确认"), "replica:"+intent.ReplicaID)
			}
			return reconcileFailure(record, errs.Wrap(artifactErr, errs.Unavailable, "replica_candidate_reconcile_unavailable", "无法核对 Replica 候选 ChangeSet"), "replica:"+intent.ReplicaID)
		}
		if artifactReplica != intent.ReplicaID || artifactKind != "change_set" || artifactReleased.Valid {
			return reconcileFailure(record, errs.New(errs.Conflict, "replica_candidate_record_mismatch", "Replica 候选 ChangeSet 归属或生命周期不一致"), "replica:"+intent.ReplicaID)
		}
		var replicaState, candidateRef, replicaWorkspace string
		if replicaErr := m.state.DB().QueryRowContext(ctx, `SELECT workspace,state,coalesce(candidate_ref,'') FROM res_replica WHERE id=?`, intent.ReplicaID).Scan(&replicaWorkspace, &replicaState, &candidateRef); replicaErr != nil {
			if errors.Is(replicaErr, sql.ErrNoRows) {
				return reconcileFailure(record, errs.New(errs.UnknownOutcome, "replica_candidate_binding_unknown", "Replica 登记缺失，候选引用结果无法确认"), "replica:"+intent.ReplicaID)
			}
			return reconcileFailure(record, errs.Wrap(replicaErr, errs.Unavailable, "replica_candidate_reconcile_unavailable", "无法核对 Replica 候选绑定"), "replica:"+intent.ReplicaID)
		}
		if replicaWorkspace != record.Workspace {
			return reconcileFailure(record, errs.New(errs.Conflict, "replica_candidate_record_mismatch", "Replica 登记属于另一个工作区"), "replica:"+intent.ReplicaID)
		}
		if state == "submitted" || state == "checking" || state == "clean" || state == "conflict" {
			if candidateRef != intent.Candidate || (replicaState != "retained" && replicaState != "released") {
				return reconcileFailure(record, errs.New(errs.UnknownOutcome, "replica_candidate_binding_unknown", "Replica 候选登记存在，但保留绑定尚未确认"), "replica:"+intent.ReplicaID)
			}
		}
		if summary, summaryErr := m.candidateSummary(ctx, record.Workspace, intent.Candidate); summaryErr == nil {
			return reconcileSuccess(record, summary, "replica:"+intent.ReplicaID)
		} else {
			return reconcileFailure(record, summaryErr, "replica:"+intent.ReplicaID)
		}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return reconcileFailure(record, errs.Wrap(err, errs.Unavailable, "replica_candidate_reconcile_unavailable", "无法核对 Replica 候选登记"), "replica:"+intent.ReplicaID)
	}
	var replicaWorkspace, candidateRef string
	if replicaErr := m.state.DB().QueryRowContext(ctx, `SELECT workspace,coalesce(candidate_ref,'') FROM res_replica WHERE id=?`, intent.ReplicaID).Scan(&replicaWorkspace, &candidateRef); replicaErr != nil {
		if errors.Is(replicaErr, sql.ErrNoRows) {
			return reconcileFailure(record, errs.New(errs.NotFound, "replica_candidate_not_persisted", "Replica 候选与 Replica 登记均不存在"), "replica:"+intent.ReplicaID)
		}
		return reconcileFailure(record, errs.Wrap(replicaErr, errs.Unavailable, "replica_candidate_reconcile_unavailable", "无法核对 Replica 提交登记"), "replica:"+intent.ReplicaID)
	}
	if replicaWorkspace != record.Workspace {
		return reconcileFailure(record, errs.New(errs.Conflict, "replica_candidate_record_mismatch", "Replica 登记属于另一个工作区"), "replica:"+intent.ReplicaID)
	}
	if candidateRef != "" {
		return reconcileFailure(record, errs.New(errs.UnknownOutcome, "replica_candidate_record_missing", "Replica 已绑定候选，但候选登记缺失，结果无法确认"), "replica:"+intent.ReplicaID)
	}
	return reconcileFailure(record, errs.New(errs.Unavailable, "replica_candidate_not_persisted", "Replica 提交未登记候选，保留 Replica 与 ChangeSet 供后续对账"), "replica:"+intent.ReplicaID)
}

func candidateArtifactMatches(path, root, candidate string) bool {
	expected := filepath.Join(root, candidate)
	if filepath.Clean(path) != expected {
		return false
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 || rootInfo.Mode().Perm()&0077 != 0 {
		return false
	}
	rootReal, err := filepath.EvalSymlinks(root)
	if err != nil || filepath.Clean(rootReal) != filepath.Clean(root) {
		return false
	}
	pathInfo, err := os.Lstat(path)
	if err != nil || !pathInfo.IsDir() || pathInfo.Mode()&os.ModeSymlink != 0 {
		return false
	}
	pathReal, err := filepath.EvalSymlinks(path)
	return err == nil && filepath.Clean(pathReal) == filepath.Join(filepath.Clean(rootReal), candidate)
}

func decodeAttemptIntent(record host.WorkRecord, kind string, target any) bool {
	for i := len(record.Attempts) - 1; i >= 0; i-- {
		attempt := record.Attempts[i]
		if attempt.Kind == kind && len(attempt.Intent) > 0 {
			return json.Unmarshal(attempt.Intent, target) == nil
		}
	}
	return false
}

func reconcileSuccess(record host.WorkRecord, data any, reference string) host.Observation {
	return host.Observation{Work: record.ID, State: host.ObservationSucceeded, Data: data, Evidence: &host.Evidence{Kind: host.EvidenceResultRecord, Reference: reference, ObservedAt: time.Now().UTC()}}
}

func reconcileFailure(record host.WorkRecord, failure error, reference string) host.Observation {
	standard := errs.Normalize(failure)
	if standard == nil {
		standard = errs.New(errs.Unavailable, "reconcile_failed", "任务结果无法核对")
	}
	return host.Observation{Work: record.ID, State: host.ObservationFailed, Err: standard, Evidence: &host.Evidence{Kind: host.EvidenceResultRecord, Reference: reference, ObservedAt: time.Now().UTC()}}
}

func checkoutPathMatches(path, root, id string) bool {
	if id == "" || filepath.Base(id) != id || !strings.HasPrefix(id, "co_") {
		return false
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || !rootInfo.IsDir() || rootInfo.Mode()&os.ModeSymlink != 0 || rootInfo.Mode().Perm() != 0700 {
		return false
	}
	cleanRoot := filepath.Clean(root)
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return false
	}
	if filepath.Clean(realRoot) != cleanRoot {
		return false
	}
	if filepath.Clean(path) != filepath.Join(cleanRoot, id) {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return false
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	return filepath.Clean(realPath) == filepath.Join(filepath.Clean(realRoot), id)
}
