package registry

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/manifest"
)

const pluginUpsert = `INSERT INTO plugin(id,version,kind,enabled,state,reason,updated_at) VALUES (?,?,?,1,?,?,?)
ON CONFLICT(id) DO UPDATE SET version=excluded.version,kind=excluded.kind,enabled=1,state=excluded.state,reason=excluded.reason,updated_at=excluded.updated_at`

func (r *Registry) saveState(ctx context.Context, m manifest.Manifest, state, reason string) error {
	_, err := r.state.DB().ExecContext(ctx, pluginUpsert, m.ID, m.Version, m.Kind, state, reason, time.Now().UTC().UnixMilli())
	return err
}

func (r *Registry) savePrepared(ctx context.Context, m manifest.Manifest, state string, caps []host.Capability) error {
	return r.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		at := time.Now().UTC().UnixMilli()
		if _, err := tx.ExecContext(ctx, pluginUpsert, m.ID, m.Version, m.Kind, state, "", at); err != nil {
			return err
		}
		for _, cap := range caps {
			var fix any
			if cap.Fix != nil {
				data, err := json.Marshal(cap.Fix)
				if err != nil {
					return err
				}
				fix = string(data)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO capability(plugin,name,ready,reason,fix,checked_at) VALUES (?,?,?,?,?,?)
ON CONFLICT(plugin,name) DO UPDATE SET ready=excluded.ready,reason=excluded.reason,fix=excluded.fix,checked_at=excluded.checked_at`, m.ID, cap.Name, cap.Ready, cap.Reason, fix, at); err != nil {
				return err
			}
		}
		return nil
	})
}
