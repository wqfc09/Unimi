// Package store 提供 SQLite 事务、迁移与持久化事件出箱。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/pressly/goose/v3"
	"github.com/wqfc09/unimi/core/contract/crypto"
	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/core/authz/nodekey"
	migrations "github.com/wqfc09/unimi/core/migrations/core"
	_ "modernc.org/sqlite"
)

// Store 属于一个节点；同一数据库仅由一个 Core 进程迁移、投递。
type Store struct {
	db       *sql.DB
	node     string
	signer   crypto.Signer
	delivery sync.Mutex
}

// Open 打开文件数据库，并在迁移前生成一致性备份。
func Open(ctx context.Context, path, node string) (_ *Store, retErr error) {
	if path == "" || node == "" {
		return nil, errs.New(errs.InvalidInput, "store_identity_required", "数据库路径和节点不能为空")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	if err := os.Chmod(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := u.Query()
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(ON)")
	q.Add("_pragma", "busy_timeout(5000)")
	// 在事务开始时取得写入资格，避免读快照升级写锁时立即报 BUSY。
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, db.Close())
		}
	}()
	if err := db.PingContext(ctx); err != nil {
		return nil, err
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, db, migrations.FS, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		return nil, fmt.Errorf("prepare Core migrations: %w", err)
	}
	pending, err := p.HasPending(ctx)
	if err != nil {
		return nil, fmt.Errorf("inspect Core migrations: %w", err)
	}
	if pending {
		if err := backup(ctx, db, filepath.Join(filepath.Dir(path), "backup")); err != nil {
			return nil, fmt.Errorf("backup before Core migration: %w", err)
		}
		if _, err := p.Up(ctx); err != nil {
			return nil, fmt.Errorf("migrate Core: %w", err)
		}
	}
	var ownPublic string
	err = db.QueryRowContext(ctx, `SELECT pubkey FROM res_node WHERE is_self=1 LIMIT 1`).Scan(&ownPublic)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect local node identity: %w", err)
	}
	key, err := nodekey.LoadOrCreate(filepath.Join(filepath.Dir(path), "node-key.pem"), ownPublic == "")
	if err != nil {
		return nil, fmt.Errorf("load local node key: %w", err)
	}
	if strings.HasPrefix(ownPublic, "ed25519:") && key.Public() != ownPublic {
		return nil, errs.New(errs.Precondition, "node_key_mismatch", "节点公钥与本机密钥不匹配，需要恢复原身份")
	}
	return &Store{db: db, node: node, signer: key}, nil
}

// DB 暴露查询入口；事务中的业务写入使用 WithTx 回调给出的 tx。
func (s *Store) DB() *sql.DB { return s.db }

// Signer 返回本机节点的受保护签名器；私钥不离开 nodekey 包。
func (s *Store) Signer() crypto.Signer { return s.signer }

// Close 关闭所有数据库连接。
func (s *Store) Close() error { return s.db.Close() }

type txKey struct{ store *Store }

// WithTx 将事务放入回调 ctx；Emit 自动加入该事务。嵌套调用共用外层事务。
func (s *Store) WithTx(ctx context.Context, fn func(context.Context, *sql.Tx) error) (retErr error) {
	if tx, ok := ctx.Value(txKey{s}).(*sql.Tx); ok {
		return fn(ctx, tx)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		err := tx.Rollback()
		if err != nil && !errors.Is(err, sql.ErrTxDone) {
			retErr = errors.Join(retErr, err)
		}
	}()
	if err := fn(context.WithValue(ctx, txKey{s}, tx), tx); err != nil {
		return err
	}
	return tx.Commit()
}

// CheckVersion 将乐观更新的零影响行数映射为 conflict；SQL 自身错误原样返回。
func CheckVersion(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errs.New(errs.Conflict, "version_conflict", "记录已被其他操作修改")
	}
	return nil
}
