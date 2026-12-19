package work

import (
	"context"
	"database/sql"
	"sync"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
	"github.com/wqfc09/unimi/core/core/store"
)

// Lease 是带明确到期时间的资源占用，不会自动续期。
type Lease struct {
	manager   *Manager
	id        string
	ttl       time.Duration
	lost      chan struct{}
	once      sync.Once
	mu        sync.Mutex
	operation sync.Mutex
	timer     *time.Timer
	released  bool
	expires   time.Time
}

var _ host.Lease = (*Lease)(nil)

// Lease 原子取得共享或独占租约；活跃独占租约拒绝其他持有者。
func (m *Manager) Lease(ctx context.Context, resource, holderKind, holder string, ttl time.Duration, exclusive bool) (*Lease, error) {
	return m.lease(ctx, resource, holderKind, holder, ttl, exclusive, "", "")
}

// LeaseWithAuthority 创建带签发者与上级操作引用的资源权利。
// 旧的 Lease 入口保留给内部调用方；新的宿主入口应使用本方法。
func (m *Manager) LeaseWithAuthority(ctx context.Context, resource, holderKind, holder string, ttl time.Duration, exclusive bool, issuer, parent string) (*Lease, error) {
	return m.lease(ctx, resource, holderKind, holder, ttl, exclusive, issuer, parent)
}

func (m *Manager) lease(ctx context.Context, resource, holderKind, holder string, ttl time.Duration, exclusive bool, issuer, parent string) (*Lease, error) {
	if resource == "" || holder == "" || ttl < time.Millisecond {
		return nil, errs.New(errs.InvalidInput, "invalid_lease", "租约需要资源、持有者与至少一毫秒期限")
	}
	switch holderKind {
	case "work", "thread", "session", "mount":
	default:
		return nil, errs.New(errs.InvalidInput, "invalid_lease_holder", "租约持有者类别无效")
	}
	id := string(ids.NewLease())
	var expires time.Time
	err := m.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := time.Now().UTC()
		expires = time.UnixMilli(now.Add(ttl).UnixMilli())
		var conflicts int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM work_lease WHERE resource=? AND expires_at>? AND (exclusive=1 OR ?=1)`, resource, now.UnixMilli(), exclusive).Scan(&conflicts); err != nil {
			return err
		}
		if conflicts > 0 {
			return errs.New(errs.Conflict, "resource_leased", "资源已经被租约占用")
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO work_lease(id,resource,holder_kind,holder,exclusive,expires_at,renewed_at,issuer,parent) VALUES(?,?,?,?,?,?,?,?,?)`, id, resource, holderKind, holder, exclusive, expires.UnixMilli(), now.UnixMilli(), nullable(issuer), nullable(parent))
		return err
	})
	if err != nil {
		return nil, err
	}
	lease := &Lease{manager: m, id: id, ttl: ttl, lost: make(chan struct{}), expires: expires}
	lease.timer = time.AfterFunc(time.Until(expires), lease.expire)
	return lease, nil
}

func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (l *Lease) expire() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.released && !time.Now().Before(l.expires) {
		l.once.Do(func() { close(l.lost) })
	}
}

// ID 返回租约标识。
func (l *Lease) ID() string { return l.id }

// Lost 在租约本地期限到期或续期失败时关闭，宿主必须停止受保护的工作。
func (l *Lease) Lost() <-chan struct{} { return l.lost }

// Renew 仅续期仍有效的租约；过期或被撤销返回 conflict 并发出 Lost。
func (l *Lease) Renew(ctx context.Context) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	var expires time.Time
	locked := false
	err := l.manager.store.WithTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		// 连接池与数据库写锁的等待发生在取得本地到期锁之前。
		l.mu.Lock()
		locked = true
		if l.released {
			return errs.New(errs.Conflict, "lease_released", "租约已释放")
		}
		select {
		case <-l.lost:
			return errs.New(errs.Conflict, "lease_lost", "租约已经丢失")
		default:
		}
		now := time.Now().UTC()
		expires = time.UnixMilli(now.Add(l.ttl).UnixMilli())
		res, err := tx.ExecContext(ctx, `UPDATE work_lease SET expires_at=?,renewed_at=? WHERE id=? AND expires_at>?`, expires.UnixMilli(), now.UnixMilli(), l.id, now.UnixMilli())
		return store.CheckVersion(res, err)
	})
	if !locked {
		l.mu.Lock()
	}
	defer l.mu.Unlock()
	// 本地截止时间与数据库提交一起确定；已经发出的 Lost 永不撤销。
	if err != nil || !time.Now().Before(expires) {
		l.timer.Stop()
		l.once.Do(func() { close(l.lost) })
		if err != nil {
			return err
		}
		return errs.New(errs.Conflict, "lease_lost", "租约续期提交时已经到期")
	}
	l.expires = expires
	l.timer.Reset(time.Until(expires))
	return nil
}

// Release 幂等释放租约；调用方应在实际工作停止后执行。
func (l *Lease) Release(ctx context.Context) error {
	l.operation.Lock()
	defer l.operation.Unlock()
	l.mu.Lock()
	released := l.released
	l.mu.Unlock()
	if released {
		return nil
	}
	if _, err := l.manager.store.DB().ExecContext(ctx, `DELETE FROM work_lease WHERE id=?`, l.id); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.released = true
	l.timer.Stop()
	return nil
}
