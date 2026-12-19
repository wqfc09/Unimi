package app

import (
	"context"
	"database/sql"

	"github.com/wqfc09/unimi/core/contract/event"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/core/store"
)

// checkoutStore exposes only the host.Store surface needed by the files
// checkout registrar while preserving Core's transaction and outbox binding.
type checkoutStore struct{ state *store.Store }

func (s checkoutStore) DB() *sql.DB { return s.state.DB() }

func (s checkoutStore) Tx(ctx context.Context, fn func(host.Tx) error) error {
	return s.state.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		return fn(checkoutTx{tx: tx, state: s.state, ctx: ctx})
	})
}

type checkoutTx struct {
	tx    *sql.Tx
	state *store.Store
	ctx   context.Context
}

func (t checkoutTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, query, args...)
}
func (t checkoutTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, query, args...)
}
func (t checkoutTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, query, args...)
}
func (t checkoutTx) Emit(ctx context.Context, e event.Event) error {
	return t.state.Emit(ctx, e)
}

var _ host.Store = checkoutStore{}
var _ host.Tx = checkoutTx{}
