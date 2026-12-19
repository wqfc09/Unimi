package resource

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
)

// Reconcile 只观察已保存计划，不重发 Push/Copy；所有计划位置通过才确认整体成功。
func (s *Snapshots) Reconcile(ctx context.Context, open []host.WorkRecord) ([]host.Observation, error) {
	observations := make([]host.Observation, 0, len(open))
	for _, record := range open {
		switch record.Name {
		case "snapshot.create", "snapshot.push", "snapshot.copy", "snapshot.verify":
		default:
			continue
		}
		observation := host.Observation{Work: record.ID, State: host.ObservationUnknown, Err: snapshotUnknown("snapshot_plan_unconfirmed")}
		plan, err := snapshotWorkPlan(record)
		if err != nil {
			observations = append(observations, observation)
			continue
		}
		placements, err := s.placements(ctx, plan.Workspace)
		if err != nil {
			observations = append(observations, observation)
			continue
		}
		allVerified := true
		seedVerified := plan.ExpectedSourceRevision == ""
		for _, target := range plan.Targets {
			isSeed := plan.ExpectedSourceRevision != "" && target == plan.Targets[0]
			if !isSeed && !seedVerified {
				break
			}
			matched := false
			for _, current := range placements {
				if current == target {
					matched = true
					break
				}
			}
			if !matched {
				allVerified = false
				continue
			}
			store := s.stores[target.Provider]
			info, err := observeStore(ctx, store, plan.Workspace, plan.Snapshot)
			if err != nil {
				allVerified = false
				if err := s.reconcileReason(ctx, plan, target, record, "snapshot_not_confirmed"); err != nil {
					return observations, err
				}
				continue
			}
			if isSeed {
				var nativeID sql.NullString
				var owner sql.NullString
				err := s.resources.state.DB().QueryRowContext(ctx, `SELECT l.native_id,l.work FROM res_snapshot_location l
					JOIN res_snapshot s ON s.workspace=l.workspace AND s.id=l.snapshot
					WHERE l.workspace=? AND l.snapshot=? AND l.location=? AND s.created_op=?`,
					plan.Workspace, plan.Snapshot, target.Location, record.Op).Scan(&nativeID, &owner)
				originalNative := originalSeedNative(record, plan, target)
				if originalNative == "" && owner.String == string(record.ID) {
					originalNative = nativeID.String
				}
				if err != nil || nativeID.String != info.NativeID || originalNative != info.NativeID {
					allVerified = false
					if err := s.reconcileReason(ctx, plan, target, record, "snapshot_receipt_unconfirmed"); err != nil {
						return observations, err
					}
					continue
				}
			}
			if !isSeed && plan.Operation != "snapshot.verify" {
				if err := s.locationState(ctx, plan.Workspace, plan.Snapshot, target.Location, "present", record.ID, &info, ""); err != nil {
					return observations, err
				}
			}
			_, revision, err := s.readVerifiedLocation(ctx, plan, target, info)
			if err != nil {
				allVerified = false
				if err := s.reconcileReason(ctx, plan, target, record, errs.Normalize(err).Reason); err != nil {
					return observations, err
				}
				continue
			}
			if err := s.confirmLocation(ctx, plan, target, info, record.ID, revision); err != nil {
				return observations, err
			}
			seedVerified = true
		}
		result, err := s.record(ctx, plan.Workspace, plan.Snapshot)
		if err != nil {
			return observations, err
		}
		observation.Data = result
		if allVerified {
			observation.State = host.ObservationSucceeded
			observation.Err = nil
			observation.Evidence = &host.Evidence{Kind: host.EvidenceResultRecord, Reference: "snapshot:" + plan.Workspace + "/" + plan.Snapshot + "@" + string(record.ID), ObservedAt: time.Now().UTC()}
		} else {
			observation.Err = snapshotUnknown("snapshot_locations_unconfirmed")
		}
		observations = append(observations, observation)
	}
	return observations, nil
}

func originalSeedNative(record host.WorkRecord, plan snapshotPlan, target snapshotPlacement) string {
	for _, attempt := range record.Attempts {
		if attempt.Kind != "snapshot.verify" {
			continue
		}
		var intent snapshotVerifyIntent
		if json.Unmarshal(attempt.Intent, &intent) == nil && intent.Workspace == plan.Workspace && intent.Snapshot == plan.Snapshot &&
			intent.Location == target.Location && intent.Provider == target.Provider {
			return intent.NativeID
		}
	}
	return ""
}

func snapshotWorkPlan(record host.WorkRecord) (snapshotPlan, error) {
	var plan snapshotPlan
	found := false
	for _, attempt := range record.Attempts {
		if attempt.Kind != "snapshot.plan" {
			continue
		}
		if found || json.Unmarshal(attempt.Intent, &plan) != nil {
			return snapshotPlan{}, errs.New(errs.Precondition, "invalid_snapshot_plan", "快照任务缺少唯一有效计划")
		}
		found = true
	}
	operationMatches := plan.Operation == record.Name || (record.Name == "snapshot.push" && (plan.Operation == "snapshot.copy" || plan.Operation == "snapshot.verify"))
	if !found || !operationMatches || plan.Workspace != record.Workspace || plan.Snapshot == "" || len(plan.Targets) == 0 {
		return snapshotPlan{}, errs.New(errs.Precondition, "invalid_snapshot_plan", "快照计划与原任务归属不一致")
	}
	return plan, nil
}

func (s *Snapshots) reconcileReason(ctx context.Context, plan snapshotPlan, target snapshotPlacement, record host.WorkRecord, reason string) error {
	// 缺失和不可达只留下待核对原因，保留原位置状态及任务归属。
	return s.resources.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE res_snapshot_location SET reason=?,updated_at=?,version=version+1 WHERE workspace=? AND snapshot=? AND location=? AND (work IS NULL OR work=?)`, reason, time.Now().UTC().UnixMilli(), plan.Workspace, plan.Snapshot, target.Location, record.ID); err != nil {
			return err
		}
		return s.snapshotEvent(ctx, event.SnapshotLocationChanged, plan.Workspace, record.ID, map[string]any{"snapshot": plan.Snapshot, "location": target.Location, "reason": reason})
	})
}

var _ host.Reconciler = (*Snapshots)(nil)
