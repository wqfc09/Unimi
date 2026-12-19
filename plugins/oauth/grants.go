package oauth

import (
	"context"
	"database/sql"
	"strings"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
)

// GrantSummary is the user-visible projection of an active OAuth grant.
type GrantSummary struct {
	ID          string `json:"id"`
	ClientLabel string `json:"client_label"`
	CreatedAt   int64  `json:"created_at"`
	ExpiresAt   int64  `json:"expires_at"`
}

// ListGrants returns active grants belonging to subject, newest first.
func (s *PersistentServer) ListGrants(ctx context.Context, subject string) ([]GrantSummary, error) {
	if strings.TrimSpace(subject) == "" {
		return nil, errs.New(errs.InvalidInput, "oauth_subject_required", "需要已认证用户身份")
	}
	rows, err := s.store.DB().QueryContext(ctx, `SELECT g.id,coalesce(nullif(c.label,''),c.id),g.created_at,g.expires_at FROM p_oauth_grant g JOIN p_oauth_client c ON c.id=g.client_id WHERE g.subject=? AND g.revoked_at IS NULL AND g.expires_at>? AND c.active=1 ORDER BY g.created_at DESC,g.id`, subject, s.cfg.Now().Unix())
	if err != nil {
		return nil, persistentStorageError(err)
	}
	defer rows.Close()
	grants := make([]GrantSummary, 0)
	for rows.Next() {
		var grant GrantSummary
		if err := rows.Scan(&grant.ID, &grant.ClientLabel, &grant.CreatedAt, &grant.ExpiresAt); err != nil {
			return nil, persistentStorageError(err)
		}
		grants = append(grants, grant)
	}
	if err := rows.Err(); err != nil {
		return nil, persistentStorageError(err)
	}
	return grants, nil
}

// RevokeGrant revokes one of subject's grants. Missing and foreign IDs share
// the same response so callers cannot use this method to enumerate other users.
func (s *PersistentServer) RevokeGrant(ctx context.Context, subject, id string) error {
	if strings.TrimSpace(subject) == "" || strings.TrimSpace(id) == "" {
		return errs.New(errs.InvalidInput, "oauth_grant_required", "授权身份和 ID 必填")
	}
	now := s.cfg.Now().Unix()
	err := s.store.Tx(ctx, func(tx host.Tx) error {
		var owner string
		err := tx.QueryRowContext(ctx, `SELECT subject FROM p_oauth_grant WHERE id=?`, id).Scan(&owner)
		if err != nil {
			if err == sql.ErrNoRows {
				return errs.New(errs.PermissionDenied, "oauth_grant_unavailable", "授权不存在或无权撤销")
			}
			return persistentStorageError(err)
		}
		if owner != subject {
			return errs.New(errs.PermissionDenied, "oauth_grant_unavailable", "授权不存在或无权撤销")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE p_oauth_grant SET revoked_at=coalesce(revoked_at,?) WHERE id=?`, now, id); err != nil {
			return persistentStorageError(err)
		}
		return nil
	})
	return err
}
