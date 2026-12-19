package app

import (
	"context"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/config"
	"github.com/wqfc09/unimi/core/core/resource"
	"github.com/wqfc09/unimi/plugins/storage-restic"
)

// assembleSnapshots 只连接已加载角色；仓库创建留在用户触发的快照任务中。
func assembleSnapshots(resources *resource.Manager, modules []host.Module, values config.Values) (*resource.Snapshots, []op.Def, error) {
	var refs []host.RoleRef
	for _, module := range modules {
		if store, ok := module.(*restic.Store); ok {
			refs = append(refs, host.RoleRef{Provider: store.Manifest().ID, Impl: store})
		}
	}
	snapshots, err := resource.NewSnapshots(resources, refs)
	if err != nil {
		return nil, nil, err
	}
	parameters, err := parsePluginParameters(values.Plugin)
	if err != nil {
		return nil, nil, err
	}
	definitions := snapshots.Definitions()
	for i := range definitions {
		if definitions[i].Name != "snapshot.create" {
			continue
		}
		create := definitions[i].Handler
		definitions[i].Handler = func(ctx context.Context, args any, w host.WorkHandle) (any, error) {
			input := args.(resource.SnapshotCreateInput)
			if parameters.restic != nil {
				if _, configured := parameters.restic.Repositories[input.Workspace]; configured {
					if err := snapshots.ConfigurePlacement(ctx, input.Workspace, parameters.restic.PluginID, 0); err != nil {
						return nil, err
					}
				}
			}
			return create(ctx, args, w)
		}
	}
	return snapshots, definitions, nil
}
