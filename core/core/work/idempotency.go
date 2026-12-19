package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/contract/op"
	"github.com/wqfc09/unimi/core/core/store"
)

// Idempotent 为已授权操作原子保留 Principal+key；24 小时内重用不同操作名返回 conflict。
// 同进程并发等待第一次返回；进程重启或另一管理器看到未保存结果的占位时返回同 op 的 unknown_outcome。
func (m *Manager) Idempotent(ctx context.Context, principal, value, name string, id ids.OpID, onReplay func(context.Context, ids.OpID) error, execute func() op.Result) op.Result {
	if principal == "" || value == "" || name == "" || id == "" || execute == nil {
		return op.Result{Op: id, Err: errs.New(errs.InvalidInput, "invalid_idempotency_key", "幂等操作需要身份、键、操作名与处理函数")}
	}
	k := key{principal, value}
	m.mu.Lock()
	active := m.keys[k]
	if active != nil {
		m.mu.Unlock()
		select {
		case <-active.done:
			return m.Idempotent(ctx, principal, value, name, id, onReplay, execute)
		case <-ctx.Done():
			m.mu.Lock()
			canonical := active.op
			m.mu.Unlock()
			if canonical == "" {
				return op.Result{Err: errs.New(errs.Timeout, "idempotency_lookup_cancelled", "幂等记录读取已取消，本次调用尚未执行")}
			}
			if onReplay != nil {
				if err := onReplay(ctx, canonical); err != nil {
					return op.Result{Op: id, Err: errs.Normalize(err)}
				}
			}
			return op.Result{Op: canonical, Err: unknown("idempotent_call_pending")}
		}
	}
	active = &flight{done: make(chan struct{})}
	m.keys[k] = active
	m.mu.Unlock()
	defer func() { m.mu.Lock(); delete(m.keys, k); close(active.done); m.mu.Unlock() }()
	var canonical ids.OpID
	var cached string
	var existing bool
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().UTC().UnixMilli()
		var opName string
		var expires int64
		err := tx.QueryRowContext(ctx, `SELECT op_name,op,coalesce(result,''),expires_at FROM idempotency WHERE principal=? AND key=?`, principal, value).Scan(&opName, &canonical, &cached, &expires)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil && expires > now {
			if opName != name {
				return errs.New(errs.Conflict, "idempotency_key_reused", "此幂等键已用于其他操作")
			}
			existing = true
			return nil
		}
		if err == nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM idempotency WHERE principal=? AND key=?`, principal, value); err != nil {
				return err
			}
		}
		canonical = id
		_, err = tx.ExecContext(ctx, `INSERT INTO idempotency(principal,key,op_name,op,expires_at) VALUES(?,?,?,?,?)`, principal, value, name, id, now+int64((24*time.Hour)/time.Millisecond))
		return err
	})
	if err != nil {
		return op.Result{Op: id, Err: errs.Normalize(err)}
	}
	m.mu.Lock()
	active.op = canonical
	m.mu.Unlock()
	if existing {
		if onReplay != nil {
			if err := onReplay(ctx, canonical); err != nil {
				return op.Result{Op: id, Err: errs.Normalize(err)}
			}
		}
		if cached == "" {
			return op.Result{Op: canonical, Err: unknown("idempotent_result_unknown")}
		}
		var result op.Result
		decoder := json.NewDecoder(strings.NewReader(cached))
		decoder.UseNumber()
		if err := decoder.Decode(&result); err != nil {
			return op.Result{Op: canonical, Err: errs.Normalize(err)}
		}
		return result
	}
	result := execute()
	result.Op = canonical
	raw, err := json.Marshal(result)
	if err == nil {
		finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		res, writeErr := m.store.DB().ExecContext(finish, `UPDATE idempotency SET result=? WHERE principal=? AND key=? AND op=?`, string(raw), principal, value, canonical)
		err = store.CheckVersion(res, writeErr)
	}
	if err != nil {
		failure := unknown("idempotent_result_not_recorded")
		failure.Cause = err
		return op.Result{Op: canonical, Err: failure}
	}
	return result
}
