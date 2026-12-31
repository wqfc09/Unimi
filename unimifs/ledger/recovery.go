package ledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/wqfc09/unimi/unimifs/view"
)

// Backup 从独立的 SQLite 一致副本列出全部已登记版本。不导出未保存的工作目录。
// 备份含用户内容和活动记录，只能交给已获授权的可信存储（例如加密 restic 仓库）。
func (s *Store) Backup(ctx context.Context, owner Binding, dest string) error {
	if owner.Principal != s.owner || owner.check() != nil {
		return ErrDenied
	}
	return s.copyStore(ctx, owner, dest, false)
}

// Recover 仅接受可信宿主已鉴别的备份。新库使用新的来源身份，不恢复线程访问权。
// 新旧节点可以有不同的本地用户编号；新所有者由目标宿主认证后传入。
func (s *Store) Recover(ctx context.Context, owner Binding, dest string) error {
	if owner.check() != nil {
		return ErrDenied
	}
	marker, err := os.ReadFile(filepath.Join(s.root, "recovery-point"))
	if err != nil {
		return err
	}
	if string(marker) != s.id {
		return errors.New("恢复点与活动来源不符")
	}
	return s.copyStore(ctx, owner, dest, true)
}

func (s *Store) copyStore(ctx context.Context, owner Binding, dest string, recovering bool) (retErr error) {
	if err := s.checkDest(dest); err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return err
	}
	dest = filepath.Join(parent, filepath.Base(dest))
	if err = os.Mkdir(dest, 0700); err != nil {
		return err
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, os.RemoveAll(dest))
		}
	}()
	dbfile := filepath.Join(dest, "ledger.db")
	if _, err = s.db.ExecContext(ctx, "VACUUM INTO ?", dbfile); err != nil {
		return err
	}
	if err = os.Chmod(dbfile, 0600); err != nil {
		return err
	}
	dsn := url.URL{Scheme: "file", Path: dbfile, RawQuery: "mode=rw"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	dst, err := Open(ctx, db, dest)
	if err != nil {
		return err
	}
	if dst.id != s.id {
		return ErrChanged
	}
	if err = os.Mkdir(filepath.Join(dest, "versions"), 0700); err != nil {
		return err
	}
	if err = s.copyRevisions(ctx, dst); err != nil {
		return err
	}
	if !recovering {
		return os.WriteFile(filepath.Join(dest, "recovery-point"), []byte(s.id), 0600)
	}
	if err = os.Mkdir(filepath.Join(dest, "work"), 0700); err != nil {
		return err
	}
	return dst.rebind(ctx, owner)
}

func (s *Store) copyRevisions(ctx context.Context, dest *Store) error {
	// 校验一致副本中的引用。只遍历已有版本会漏掉整条丢失的草稿记录。
	var missing bool
	err := dest.db.QueryRowContext(ctx, `
		WITH refs(id) AS (
			SELECT parent FROM revision WHERE parent != ''
			UNION SELECT base FROM branch
			UNION SELECT head FROM branch
			UNION SELECT source FROM proposal
			UNION SELECT target FROM proposal
			UNION SELECT merged FROM proposal WHERE merged IS NOT NULL
		)
		SELECT NOT EXISTS (SELECT 1 FROM branch WHERE id='main')
		    OR EXISTS (SELECT id FROM refs EXCEPT SELECT id FROM revision)
		    OR EXISTS (SELECT branch FROM proposal EXCEPT SELECT id FROM branch)`).Scan(&missing)
	if err != nil {
		return err
	}
	if missing {
		return errors.New("恢复点缺失分支或引用版本")
	}
	rows, err := dest.db.QueryContext(ctx, "SELECT id,digest,git_commit FROM revision")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var v view.Version
		if err = rows.Scan(&id, &v.Digest, &v.Commit); err != nil {
			return err
		}
		if !validID(id) {
			return ErrChanged
		}
		if _, err = view.Checkout(ctx, s.object(id), dest.object(id), "saved/"+id, dest.spec, v); err != nil {
			return fmt.Errorf("版本 %s 恢复校验: %w", id, err)
		}
	}
	return rows.Err()
}

func (s *Store) rebind(ctx context.Context, owner Binding) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	previous := s.id
	s.id = token()
	if _, err = tx.ExecContext(ctx, "INSERT INTO received SELECT ?,seq,body FROM activity", previous); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM activity"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE workspace SET id=?,owner=?", s.id, owner.Principal); err != nil {
		return err
	}
	// 历史草稿可按版本恢复，旧线程和未合入的评审不恢复写权限。
	if _, err = tx.ExecContext(ctx, "UPDATE branch SET owner='',root_id='' WHERE id!='main'"); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM proposal WHERE merged IS NULL"); err != nil {
		return err
	}
	if err = cas(tx.ExecContext(ctx, "UPDATE branch SET owner=?,session=?,executor=? WHERE id='main'", owner.Principal, owner.Session, owner.Executor)); err != nil {
		return err
	}
	var id, digest string
	if err = tx.QueryRowContext(ctx, "SELECT r.id,r.digest FROM revision r JOIN branch b ON b.head=r.id WHERE b.id='main'").Scan(&id, &digest); err != nil {
		return err
	}
	return s.finish(ctx, tx, owner, Event{Kind: "recover", Branch: "main", Version: id, Digest: digest, Evidence: previous})
}
