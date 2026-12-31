// Package ledger 为单个受管工作区记录版本、分支和活动。
// 可信宿主提供私有目录及专用 SQLite 连接，负责认证和授予访问范围。
// 不把数据库、快照或其他任务的目录挂进运行者视图。
package ledger

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/wqfc09/unimi/unimifs/view"
)

type Store struct {
	db                   *sql.DB
	root                 string
	spec                 view.Spec
	id, owner, sourceRef string
}

// Binding 由可信调用端从运行上下文取得。目录巡检不推断调用编号。
type Binding struct {
	Principal, Session, Executor string
	Work, Attempt, Call, Receipt string
}

type Branch struct {
	ID, Base, Head string
	Generation     int64
}
type Checkout struct {
	Branch
	Directory, Method string
}

var ErrChanged = errors.New("基线、提案或分支已变化，需要重新核对")
var ErrDenied = errors.New("当前主体无权访问")

const schema = `
CREATE TABLE workspace(id TEXT PRIMARY KEY,owner TEXT NOT NULL,spec TEXT NOT NULL,source_ref TEXT NOT NULL);
CREATE TABLE revision(id TEXT PRIMARY KEY,parent TEXT NOT NULL,digest TEXT NOT NULL,git_commit TEXT NOT NULL);
CREATE TABLE branch(id TEXT PRIMARY KEY,owner TEXT NOT NULL,session TEXT NOT NULL,executor TEXT NOT NULL,base TEXT NOT NULL,head TEXT NOT NULL,generation INTEGER NOT NULL,root_id TEXT NOT NULL);
CREATE TABLE proposal(id TEXT PRIMARY KEY,branch TEXT NOT NULL,source TEXT NOT NULL,target TEXT NOT NULL,merged TEXT);
CREATE TABLE activity(seq INTEGER PRIMARY KEY,body TEXT NOT NULL);
CREATE TABLE received(origin TEXT NOT NULL,seq INTEGER NOT NULL,body TEXT NOT NULL,PRIMARY KEY(origin,seq));`

func token() string {
	var buf [16]byte
	rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}
func validID(id string) bool {
	_, err := hex.DecodeString(id)
	return err == nil && len(id) == 32
}
func (s *Store) object(id string) string { return filepath.Join(s.root, "versions", id) }
func (s *Store) work(id string) string   { return filepath.Join(s.root, "work", id) }
func privateRoot(root string) error {
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(root) || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return errors.New("宿主须提供私有工作区绝对目录")
	}
	return nil
}
func (b Binding) check() error {
	if b.Principal == "" || b.Session == "" || b.Executor == "" || (b.Work == "") != (b.Attempt == "") || (b.Call == "") != (b.Receipt == "") {
		return errors.New("任务身份或回执不完整")
	}
	return nil
}

// Init 只在新建的私有库中调用，源目录保持原样。
func Init(ctx context.Context, db *sql.DB, root, source string, spec view.Spec, b Binding) (*Store, error) {
	if err := privateRoot(root); err != nil {
		return nil, err
	}
	if err := b.check(); err != nil {
		return nil, err
	}
	sourceRef, err := rootID(source)
	if err != nil {
		return nil, err
	}
	spec.Data = slices.Clone(spec.Data)
	s := &Store{db: db, root: root, spec: spec, id: token(), owner: b.Principal, sourceRef: sourceRef}
	for _, d := range []string{"versions", "work"} {
		if err := os.Mkdir(filepath.Join(root, d), 0700); err != nil {
			return nil, err
		}
	}
	id := token()
	v, err := view.Freeze(ctx, source, s.object(id), spec)
	if err != nil {
		return nil, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO workspace VALUES (?,?,?,?)", s.id, s.owner, string(raw), sourceRef); err != nil {
		return nil, err
	}
	if err = record(ctx, tx, id, "", v); err != nil {
		return nil, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO branch VALUES ('main',?,?,?,?,?,1,'')", s.owner, b.Session, b.Executor, id, id); err != nil {
		return nil, err
	}
	if err = s.finish(ctx, tx, b, Event{Kind: "init", Branch: "main", Version: id, Digest: v.Digest}); err != nil {
		return nil, err
	}
	return s, nil
}

func Open(ctx context.Context, db *sql.DB, root string) (*Store, error) {
	if err := privateRoot(root); err != nil {
		return nil, err
	}
	s := &Store{db: db, root: root}
	var spec string
	if err := db.QueryRowContext(ctx, "SELECT id,owner,spec,source_ref FROM workspace").Scan(&s.id, &s.owner, &spec, &s.sourceRef); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(spec), &s.spec); err != nil {
		return nil, err
	}
	return s, nil
}

func record(ctx context.Context, tx *sql.Tx, id, parent string, v view.Version) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO revision VALUES(?,?,?,?)", id, parent, v.Digest, v.Commit)
	return err
}
func (s *Store) revision(ctx context.Context, id string) (v view.Version, err error) {
	if !validID(id) {
		return v, ErrChanged
	}
	err = s.db.QueryRowContext(ctx, "SELECT digest,git_commit FROM revision WHERE id=?", id).Scan(&v.Digest, &v.Commit)
	return
}
func (s *Store) branch(ctx context.Context, id string, b Binding) (Branch, string, error) {
	var br Branch
	var ref, principal, session, executor string
	if err := b.check(); err != nil {
		return br, "", err
	}
	err := s.db.QueryRowContext(ctx, "SELECT id,base,head,generation,root_id,owner,session,executor FROM branch WHERE id=?", id).Scan(&br.ID, &br.Base, &br.Head, &br.Generation, &ref, &principal, &session, &executor)
	if err != nil {
		return br, "", err
	}
	if principal != b.Principal || (id != "main" && (session != b.Session || executor != b.Executor)) {
		return Branch{}, "", ErrDenied
	}
	return br, ref, nil
}
func (s *Store) Head(ctx context.Context, b Binding, id string) (Branch, error) {
	br, _, err := s.branch(ctx, id, b)
	return br, err
}

func (s *Store) Fork(ctx context.Context, owner, worker Binding) (Checkout, error) {
	var result Checkout
	if err := worker.check(); err != nil {
		return result, err
	}
	main, err := s.Head(ctx, owner, "main")
	if err != nil {
		return result, err
	}
	v, err := s.revision(ctx, main.Head)
	if err != nil {
		return result, err
	}
	id := token()
	dir := s.work(id)
	method, err := view.Checkout(ctx, s.object(main.Head), dir, "task/"+id, s.spec, v)
	if err != nil {
		return result, err
	}
	defer s.discardUnrecorded(id, true)
	ref, err := rootID(dir)
	if err != nil {
		return result, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "INSERT INTO branch VALUES (?,?,?,?,?,?,1,?)", id, worker.Principal, worker.Session, worker.Executor, main.Head, main.Head, ref); err != nil {
		return result, err
	}
	if err = s.finish(ctx, tx, worker, Event{Kind: "fork", Branch: id, Version: main.Head, Digest: v.Digest}); err != nil {
		return result, err
	}
	return Checkout{Branch{id, main.Head, main.Head, 1}, dir, method}, nil
}

func (s *Store) Restore(ctx context.Context, owner Binding, version, dest string) error {
	if err := owner.check(); err != nil {
		return err
	}
	if owner.Principal != s.owner {
		return ErrDenied
	}
	if err := s.checkDest(dest); err != nil {
		return err
	}
	v, err := s.revision(ctx, version)
	if err != nil {
		return err
	}
	_, err = view.Checkout(ctx, s.object(version), dest, "restore/"+version, s.spec, v)
	return err
}

func changes(base, next map[string]string) []string {
	paths := []string{}
	for p, val := range base {
		if next[p] != val {
			paths = append(paths, p)
		}
	}
	for p := range next {
		if _, ok := base[p]; !ok {
			paths = append(paths, p)
		}
	}
	slices.Sort(paths)
	return paths
}
func cas(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrChanged
	}
	return err
}

// Checkpoint 每次完整核对，故无需依赖通知连续性。宿主须在封存前暂停写入者。
func (s *Store) Checkpoint(ctx context.Context, b Binding, want Branch) (Branch, error) {
	if !validID(want.ID) {
		return Branch{}, ErrDenied
	}
	br, ref, err := s.branch(ctx, want.ID, b)
	if err != nil {
		return Branch{}, err
	}
	if want != br {
		return br, ErrChanged
	}
	dir := s.work(br.ID)
	checkRoot := func() error {
		got, err := rootID(dir)
		if err != nil {
			return err
		}
		if got != ref {
			return errors.New("工作目录身份改变，暂停捕获")
		}
		return nil
	}
	if err = checkRoot(); err != nil {
		return br, err
	}
	prev, err := s.revision(ctx, br.Head)
	if err != nil {
		return br, err
	}
	if err = view.Verify(ctx, s.object(br.Head), s.spec, prev); err != nil {
		return br, err
	}
	base, err := view.Manifest(ctx, s.object(br.Head))
	if err != nil {
		return br, err
	}
	next, err := view.Manifest(ctx, dir)
	if err != nil {
		return br, err
	}
	if err = checkRoot(); err != nil {
		return br, err
	}
	if maps.Equal(base, next) {
		return br, nil
	}
	id := token()
	v, err := view.Seal(ctx, dir, s.object(id), s.spec)
	if err != nil {
		return br, err
	}
	defer s.discardUnrecorded(id, false)
	if err = checkRoot(); err != nil {
		return br, err
	}
	frozen, err := view.Manifest(ctx, s.object(id))
	if err != nil {
		return br, err
	}
	if !maps.Equal(next, frozen) {
		return br, ErrChanged
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return br, err
	}
	defer tx.Rollback()
	if err = cas(tx.ExecContext(ctx, "UPDATE branch SET head=?,generation=generation+1 WHERE id=? AND head=? AND generation=?", id, br.ID, br.Head, br.Generation)); err != nil {
		return br, err
	}
	if err = record(ctx, tx, id, br.Head, v); err != nil {
		return br, err
	}
	err = s.finish(ctx, tx, b, Event{Kind: "checkpoint", Branch: br.ID, Parent: br.Head, Version: id, Digest: v.Digest, Paths: changes(base, frozen)})
	if err != nil {
		return br, err
	}
	br.Head = id
	br.Generation++
	return br, nil
}

// Observe 在每个巡检周期重新读取当前分支，避免无事件或通知丢失后永久漏记。
func (s *Store) Observe(ctx context.Context, b Binding, id string, period time.Duration) error {
	if period <= 0 || b.Call != "" {
		return fmt.Errorf("巡检要求正周期且不绑定单次调用")
	}
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		br, err := s.Head(ctx, b, id)
		if err != nil {
			return err
		}
		if _, err = s.Checkpoint(ctx, b, br); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// 仅在事务结束且能确认该次私有目录未登记时删除。提交结果不明则保留对账。
func (s *Store) discardUnrecorded(id string, work bool) {
	query, path := "SELECT 1 FROM revision WHERE id=?", s.object(id)
	if work {
		query, path = "SELECT 1 FROM branch WHERE id=?", s.work(id)
	}
	var exists int
	if err := s.db.QueryRow(query, id).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		os.RemoveAll(path)
	}
}

// 逐级核对目标父目录的实际身份，避免通过别名写进原件。活动流不包含本机路径。
func (s *Store) checkDest(dest string) error {
	if !filepath.IsAbs(dest) {
		return errors.New("目标须为绝对路径")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(dest))
	if err != nil {
		return err
	}
	private, err := rootID(s.root)
	if err != nil {
		return err
	}
	for {
		ref, err := rootID(parent)
		if err != nil {
			return err
		}
		if ref == s.sourceRef || ref == private {
			return errors.New("目标不能位于原件或私有库内")
		}
		if filepath.Dir(parent) == parent {
			return nil
		}
		parent = filepath.Dir(parent)
	}
}
