package resource

import (
	"context"
	"time"

	"github.com/wqfc09/unimi/core/contract/base"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/contract/roles/snapshot"
)

type SnapshotCreateInput struct {
	Workspace string `json:"workspace"`
	Note      string `json:"note,omitempty"`
}
type SnapshotLocationInput struct {
	Workspace string `json:"workspace"`
	Snapshot  string `json:"snapshot"`
	Location  string `json:"location"`
}
type SnapshotCopyInput struct {
	Workspace string `json:"workspace"`
	Snapshot  string `json:"snapshot"`
	From      string `json:"from"`
	To        string `json:"to"`
}

type snapshotPlan struct {
	Operation              string              `json:"operation"`
	Workspace              string              `json:"workspace"`
	Snapshot               string              `json:"snapshot"`
	Note                   string              `json:"note,omitempty"`
	Targets                []snapshotPlacement `json:"targets"`
	Source                 *snapshotPlacement  `json:"source,omitempty"`
	ExpectedSourceRevision string              `json:"expected_source_revision,omitempty"`
}

type snapshotVerifyIntent struct {
	Workspace string `json:"workspace"`
	Snapshot  string `json:"snapshot"`
	Location  string `json:"location"`
	Provider  string `json:"provider"`
	NativeID  string `json:"native_id"`
}

// Definitions 提供本机阶段的快照创建、查询、推送、复制、验证与恢复。
func (s *Snapshots) Definitions() []op.Def {
	create := op.Def{Name: "snapshot.create", Summary: "从本机实时文件生成一次快照并复制到已登记位置", Risk: op.RiskWrite, Mode: op.ModeWork, Idempotency: op.IdemKeyed, Visibility: op.VisSearch, Input: SnapshotCreateInput{}, Output: SnapshotRecord{}, Resource: func(args any) []string { return []string{args.(SnapshotCreateInput).Workspace} }, Handler: func(ctx context.Context, args any, w base.WorkHandle) (any, error) {
		return s.Create(ctx, args.(SnapshotCreateInput), w)
	}}
	list := op.Def{Name: "snapshot.list", Summary: "查询工作区快照登记与各位置状态", Risk: op.RiskRead, Mode: op.ModeSync, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: WorkspaceInput{}, Output: []SnapshotRecord{}, Resource: func(args any) []string { return []string{args.(WorkspaceInput).Workspace} }, Handler: func(ctx context.Context, args any, _ base.WorkHandle) (any, error) {
		return s.List(ctx, args.(WorkspaceInput).Workspace)
	}}
	push := op.Def{Name: "snapshot.push", Summary: "从已有位置向指定位置补传同一版本", Risk: op.RiskWrite, Mode: op.ModeWork, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: SnapshotLocationInput{}, Output: SnapshotRecord{}, Resource: func(args any) []string { return []string{args.(SnapshotLocationInput).Workspace} }, Handler: func(ctx context.Context, args any, w base.WorkHandle) (any, error) {
		return s.Push(ctx, args.(SnapshotLocationInput), w)
	}}
	verify := op.Def{Name: "snapshot.verify", Summary: "核对指定位置的快照索引并验证内容", Risk: op.RiskRead, Mode: op.ModeWork, Idempotency: op.IdemNatural, Visibility: op.VisSearch, Input: SnapshotLocationInput{}, Output: SnapshotRecord{}, Resource: push.Resource, Handler: func(ctx context.Context, args any, w base.WorkHandle) (any, error) {
		return s.Verify(ctx, args.(SnapshotLocationInput), w)
	}}
	copy := op.Def{Name: "snapshot.copy", Summary: "在两个已登记本机位置间复制同一快照", Risk: op.RiskWrite, Mode: op.ModeWork, Idempotency: op.IdemNatural, Visibility: op.VisInternal, Input: SnapshotCopyInput{}, Output: SnapshotRecord{}, Resource: func(args any) []string { return []string{args.(SnapshotCopyInput).Workspace} }, Handler: func(ctx context.Context, args any, w base.WorkHandle) (any, error) {
		return s.Copy(ctx, args.(SnapshotCopyInput), w)
	}}
	restore := op.Def{Name: "snapshot.restore", Summary: "将已登记快照恢复到工作区内的空目录", Risk: op.RiskWrite, Mode: op.ModeWork, Idempotency: op.IdemKeyed, Visibility: op.VisSearch, Input: SnapshotRestoreInput{}, Output: SnapshotRecord{}, Resource: func(args any) []string { return []string{args.(SnapshotRestoreInput).Workspace} }, Handler: func(ctx context.Context, args any, w base.WorkHandle) (any, error) {
		result, err := s.Restore(ctx, args.(SnapshotRestoreInput), w)
		if err != nil {
			return nil, err
		}
		return result, nil
	}}
	return []op.Def{create, list, push, verify, copy, restore}
}

// Create 仅在权威事务分配一次编号；其他位置复制首次 Push 的不可变结果。
func (s *Snapshots) Create(ctx context.Context, in SnapshotCreateInput, w host.WorkHandle) (SnapshotRecord, error) {
	if w == nil {
		return SnapshotRecord{}, snapshotWorkRequired()
	}
	workspace, err := s.localWorkspace(ctx, in.Workspace)
	if err != nil {
		return SnapshotRecord{}, err
	}
	resolved, err := s.resources.Resolve(ctx, workspace.SourcePath, in.Workspace)
	if err != nil {
		return SnapshotRecord{}, err
	}
	placements, err := s.placements(ctx, in.Workspace)
	if err != nil {
		return SnapshotRecord{}, err
	}
	placements = orderedSeed(placements)
	if len(placements) == 0 || placements[0].Access != "direct" {
		return SnapshotRecord{}, errs.New(errs.Precondition, "local_seed_required", "创建快照需要至少一个已配置的本机 direct 位置")
	}
	seed := placements[0]
	if _, ok := s.stores[seed.Provider].(snapshot.ImmutableRestorer); !ok {
		return SnapshotRecord{}, errs.New(errs.Precondition, "snapshot_source_revision_unavailable", "本机快照位置无法按固定原生编号核验源版本")
	}
	revision, err := sourceTreeRevision(ctx, resolved.NativePath)
	if err != nil {
		return SnapshotRecord{}, err
	}
	id, err := s.allocate(ctx, in.Workspace, w, placements)
	if err != nil {
		return SnapshotRecord{}, err
	}
	plan := snapshotPlan{Operation: "snapshot.create", Workspace: in.Workspace, Snapshot: id, Note: in.Note, Targets: placements, ExpectedSourceRevision: revision}
	a, err := w.Intent("snapshot.plan", plan)
	if err != nil {
		return SnapshotRecord{}, err
	}
	err = s.writeLocation(ctx, plan, seed, nil, resolved.NativePath, w)
	if err == nil {
		for _, target := range placements[1:] {
			if copyErr := s.writeLocation(ctx, plan, target, &seed, "", w); copyErr != nil && (err == nil || errs.Normalize(copyErr).Code == errs.UnknownOutcome) {
				err = copyErr
			}
		}
	} else {
		for _, target := range placements[1:] {
			if stateErr := s.locationState(ctx, plan.Workspace, plan.Snapshot, target.Location, "failed", w.ID(), nil, "snapshot_source_unconfirmed"); stateErr != nil {
				err = snapshotPersistenceError(stateErr)
			}
		}
	}
	return s.finishPlan(ctx, plan, w, a, err)
}

// Push 为已存在的编号选择一个已保存来源，绝不重新备份变化中的工作目录。
func (s *Snapshots) Push(ctx context.Context, in SnapshotLocationInput, w host.WorkHandle) (SnapshotRecord, error) {
	if w == nil {
		return SnapshotRecord{}, snapshotWorkRequired()
	}
	if _, err := s.localWorkspace(ctx, in.Workspace); err != nil {
		return SnapshotRecord{}, err
	}
	if _, err := s.record(ctx, in.Workspace, in.Snapshot); err != nil {
		return SnapshotRecord{}, err
	}
	placements, err := s.placements(ctx, in.Workspace)
	if err != nil {
		return SnapshotRecord{}, err
	}
	for _, p := range placements {
		if p.Location == in.Location {
			if _, err := observeStore(ctx, s.stores[p.Provider], in.Workspace, in.Snapshot); err == nil {
				return s.Verify(ctx, in, w)
			}
		}
	}
	for _, p := range placements {
		if p.Location == in.Location {
			continue
		}
		if _, err := observeStore(ctx, s.stores[p.Provider], in.Workspace, in.Snapshot); err == nil {
			return s.Copy(ctx, SnapshotCopyInput{Workspace: in.Workspace, Snapshot: in.Snapshot, From: p.Location, To: in.Location}, w)
		}
	}
	return SnapshotRecord{}, errs.New(errs.Precondition, "snapshot_source_unavailable", "没有其他位置能提供该已登记版本；请先核对原创建任务")
}

func (s *Snapshots) Copy(ctx context.Context, in SnapshotCopyInput, w host.WorkHandle) (SnapshotRecord, error) {
	if w == nil {
		return SnapshotRecord{}, snapshotWorkRequired()
	}
	if _, err := s.localWorkspace(ctx, in.Workspace); err != nil {
		return SnapshotRecord{}, err
	}
	if in.From == in.To {
		return SnapshotRecord{}, errs.New(errs.InvalidInput, "same_snapshot_location", "复制来源与目标必须不同")
	}
	if _, err := s.record(ctx, in.Workspace, in.Snapshot); err != nil {
		return SnapshotRecord{}, err
	}
	original, err := s.unboundCreation(ctx, in.Workspace, in.Snapshot)
	if err != nil {
		return SnapshotRecord{}, err
	}
	if original.plan.ExpectedSourceRevision != "" {
		return SnapshotRecord{}, errs.New(errs.Precondition, "snapshot_source_unconfirmed", "快照待原创建任务确认源版本")
	}
	placements, err := s.placements(ctx, in.Workspace)
	if err != nil {
		return SnapshotRecord{}, err
	}
	var src, dst *snapshotPlacement
	for _, p := range placements {
		p := p
		if p.Location == in.From {
			src = &p
		}
		if p.Location == in.To {
			dst = &p
		}
	}
	if src == nil || dst == nil {
		return SnapshotRecord{}, errs.New(errs.NotFound, "placement_not_found", "复制来源或目标未登记")
	}
	if _, err := observeStore(ctx, s.stores[src.Provider], in.Workspace, in.Snapshot); err != nil {
		return SnapshotRecord{}, err
	}
	plan := snapshotPlan{Operation: "snapshot.copy", Workspace: in.Workspace, Snapshot: in.Snapshot, Targets: []snapshotPlacement{*dst}, Source: src}
	a, err := w.Intent("snapshot.plan", plan)
	if err != nil {
		return SnapshotRecord{}, err
	}
	if err := s.claim(ctx, in.Workspace, in.Snapshot, dst.Location, w.ID()); err != nil {
		return s.finishPlan(ctx, plan, w, a, err)
	}
	err = s.writeLocation(ctx, plan, *dst, src, "", w)
	return s.finishPlan(ctx, plan, w, a, err)
}

func (s *Snapshots) Verify(ctx context.Context, in SnapshotLocationInput, w host.WorkHandle) (SnapshotRecord, error) {
	if w == nil {
		return SnapshotRecord{}, snapshotWorkRequired()
	}
	if _, err := s.localWorkspace(ctx, in.Workspace); err != nil {
		return SnapshotRecord{}, err
	}
	if _, err := s.record(ctx, in.Workspace, in.Snapshot); err != nil {
		return SnapshotRecord{}, err
	}
	placements, err := s.placements(ctx, in.Workspace)
	if err != nil {
		return SnapshotRecord{}, err
	}
	var target *snapshotPlacement
	for _, p := range placements {
		if p.Location == in.Location {
			p := p
			target = &p
			break
		}
	}
	if target == nil {
		return SnapshotRecord{}, errs.New(errs.NotFound, "placement_not_found", "指定快照位置未登记")
	}
	plan := snapshotPlan{Operation: "snapshot.verify", Workspace: in.Workspace, Snapshot: in.Snapshot, Targets: []snapshotPlacement{*target}}
	a, err := w.Intent("snapshot.plan", plan)
	if err != nil {
		return SnapshotRecord{}, err
	}
	if err := s.claim(ctx, in.Workspace, in.Snapshot, target.Location, w.ID()); err != nil {
		return s.finishPlan(ctx, plan, w, a, err)
	}
	err = s.verifyLocation(ctx, plan, *target, w)
	return s.finishPlan(ctx, plan, w, a, err)
}

func (s *Snapshots) writeLocation(ctx context.Context, plan snapshotPlan, target snapshotPlacement, source *snapshotPlacement, src string, w host.WorkHandle) error {
	if err := s.locationState(ctx, plan.Workspace, plan.Snapshot, target.Location, "uploading", w.ID(), nil, ""); err != nil {
		return snapshotPersistenceError(err)
	}
	store := s.stores[target.Provider]
	var info snapshot.SnapInfo
	var err error
	if source == nil {
		info, err = store.Push(ctx, plan.Workspace, src, snapshot.SnapMeta{Workspace: plan.Workspace, Snapshot: plan.Snapshot, Kind: "plain"}, w)
	} else {
		info, err = store.CopyFrom(ctx, plan.Workspace, plan.Snapshot, s.stores[source.Provider], w)
	}
	if err != nil {
		return s.locationFailure(ctx, plan, target, w, err)
	}
	observed, err := observeStore(ctx, store, plan.Workspace, plan.Snapshot)
	if err != nil || observed.NativeID != info.NativeID {
		return s.locationFailure(ctx, plan, target, w, snapshotUnknown("snapshot_receipt_unconfirmed"))
	}
	if source == nil {
		if err := s.locationState(ctx, plan.Workspace, plan.Snapshot, target.Location, "uploading", w.ID(), &observed, ""); err != nil {
			return snapshotPersistenceError(err)
		}
		return s.verifyObservedLocation(ctx, plan, target, observed, w)
	}
	if err := s.locationState(ctx, plan.Workspace, plan.Snapshot, target.Location, "present", w.ID(), &observed, ""); err != nil {
		return snapshotPersistenceError(err)
	}
	return s.verifyObservedLocation(ctx, plan, target, observed, w)
}

func (s *Snapshots) verifyLocation(ctx context.Context, plan snapshotPlan, target snapshotPlacement, w host.WorkHandle) error {
	info, err := observeStore(ctx, s.stores[target.Provider], plan.Workspace, plan.Snapshot)
	if err != nil {
		return s.locationFailure(ctx, plan, target, w, err)
	}
	return s.verifyObservedLocation(ctx, plan, target, info, w)
}

func (s *Snapshots) verifyObservedLocation(ctx context.Context, plan snapshotPlan, target snapshotPlacement, info snapshot.SnapInfo, w host.WorkHandle) error {
	a, err := w.Intent("snapshot.verify", snapshotVerifyIntent{Workspace: plan.Workspace, Snapshot: plan.Snapshot, Location: target.Location, Provider: target.Provider, NativeID: info.NativeID})
	if err != nil {
		return s.locationFailure(ctx, plan, target, w, err)
	}
	result, revision, err := s.readVerifiedLocation(ctx, plan, target, info)
	if outcomeErr := w.Outcome(a, result, err); outcomeErr != nil {
		return snapshotPersistenceError(outcomeErr)
	}
	if err != nil {
		return s.locationFailure(ctx, plan, target, w, err)
	}
	if err := s.confirmLocation(ctx, plan, target, info, w.ID(), revision); err != nil {
		return snapshotPersistenceError(err)
	}
	return nil
}

func (s *Snapshots) locationFailure(ctx context.Context, plan snapshotPlan, target snapshotPlacement, w host.WorkHandle, callErr error) error {
	state := "failed"
	standard := errs.Normalize(callErr)
	switch standard.Code {
	case errs.UnknownOutcome:
		state = "uploading"
	case errs.Unavailable:
		state = "unreachable"
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.locationState(finish, plan.Workspace, plan.Snapshot, target.Location, state, w.ID(), nil, standard.Reason); err != nil {
		return snapshotPersistenceError(err)
	}
	return callErr
}

func (s *Snapshots) finishPlan(ctx context.Context, plan snapshotPlan, w host.WorkHandle, a host.AttemptID, callErr error) (SnapshotRecord, error) {
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	record, err := s.record(finish, plan.Workspace, plan.Snapshot)
	if err != nil {
		callErr = snapshotPersistenceError(err)
	}
	if callErr != nil && plan.Operation == "snapshot.create" {
		standard := *errs.Normalize(callErr)
		if standard.Code != errs.UnknownOutcome {
			for _, location := range record.Locations {
				if location.NativeID != nil {
					standard.SideEffect = errs.SideEffectDone
					break
				}
			}
		}
		callErr = &standard
	}
	if err := w.Outcome(a, record, callErr); err != nil {
		return record, snapshotPersistenceError(err)
	}
	return record, callErr
}

func observeStore(ctx context.Context, store snapshot.Store, ws, id string) (snapshot.SnapInfo, error) {
	list, err := store.List(ctx, ws)
	if err != nil {
		return snapshot.SnapInfo{}, err
	}
	var found *snapshot.SnapInfo
	for _, info := range list {
		if info.Snapshot != id {
			continue
		}
		if found != nil {
			return snapshot.SnapInfo{}, errs.New(errs.Conflict, "ambiguous_snapshot_result", "位置返回同一版本的多条索引")
		}
		copy := info
		found = &copy
	}
	if found == nil {
		return snapshot.SnapInfo{}, errs.New(errs.NotFound, "snapshot_not_observed", "仓库当前未观察到该快照")
	}
	if found.NativeID == "" || found.Size < 0 || found.CreatedAt.IsZero() {
		return snapshot.SnapInfo{}, errs.New(errs.Precondition, "snapshot_receipt_incomplete", "快照索引缺少原生编号、大小或创建时间")
	}
	return *found, nil
}

func snapshotWorkRequired() error {
	return errs.New(errs.Precondition, "work_required", "快照长任务需要宿主 WorkHandle")
}
func snapshotUnknown(reason string) *errs.Error {
	e := errs.New(errs.UnknownOutcome, reason, "快照任务结果尚未核实，须查询原任务并对账")
	e.SideEffect = errs.SideEffectPossible
	return e
}
func snapshotPersistenceError(cause error) *errs.Error {
	e := snapshotUnknown("snapshot_state_not_persisted")
	e.Cause = cause
	return e
}
