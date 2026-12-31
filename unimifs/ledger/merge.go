package ledger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wqfc09/unimi/unimifs"
	"github.com/wqfc09/unimi/unimifs/view"
)

type Proposal struct{ ID, Source, Target string }

// Propose 只发布固定检查点，未封存的写入不跟随提案。
func (s *Store) Propose(ctx context.Context, b Binding, want Branch) (Proposal, error) {
	var pr Proposal
	if !validID(want.ID) {
		return pr, ErrDenied
	}
	br, err := s.Head(ctx, b, want.ID)
	if err != nil {
		return pr, err
	}
	if br != want {
		return pr, ErrChanged
	}
	v, err := s.revision(ctx, br.Head)
	if err != nil {
		return pr, err
	}
	base, err := s.revision(ctx, br.Base)
	if err != nil {
		return pr, err
	}
	if v.Digest == base.Digest {
		return pr, errors.New("相对基线没有内容变化")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return pr, err
	}
	defer tx.Rollback()
	pr = Proposal{token(), br.Head, br.Base}
	err = cas(tx.ExecContext(ctx, `INSERT INTO proposal(id,branch,source,target)
 SELECT ?,id,head,base FROM branch WHERE id=? AND head=? AND generation=?
 AND base=(SELECT head FROM branch WHERE id='main')`, pr.ID, br.ID, br.Head, br.Generation))
	if err != nil {
		return Proposal{}, err
	}
	if err = s.finish(ctx, tx, b, Event{Kind: "propose", Branch: br.ID, Parent: br.Base, Version: br.Head, Digest: v.Digest, Proposals: []string{pr.ID}}); err != nil {
		return Proposal{}, err
	}
	return pr, nil
}

type edit struct{ src, mode string }

// Integrate 只改私有库的主线指针，发布到外部源仍需宿主再次授权。
// review 在独立副本上执行可信验证，返回可定位的测试回执。
func (s *Store) Integrate(ctx context.Context, b Binding, requests []string, review func(context.Context, string) (string, error)) (string, error) {
	if len(requests) == 0 || review == nil {
		return "", errors.New("需要提案和测试回执")
	}
	main, err := s.Head(ctx, b, "main")
	if err != nil {
		return "", err
	}
	base, err := s.revision(ctx, main.Head)
	if err != nil {
		return "", err
	}
	if err = view.Verify(ctx, s.object(main.Head), s.spec, base); err != nil {
		return "", err
	}
	before, err := view.Manifest(ctx, s.object(main.Head))
	if err != nil {
		return "", err
	}
	edits := map[string]edit{}
	for _, id := range requests {
		var source string
		err = s.db.QueryRowContext(ctx, `SELECT p.source FROM proposal p JOIN branch b ON b.id=p.branch
    WHERE p.id=? AND p.target=? AND p.merged IS NULL AND p.source=b.head`, id, main.Head).Scan(&source)
		if err != nil {
			return "", fmt.Errorf("提案不再有效: %w", err)
		}
		v, err := s.revision(ctx, source)
		if err != nil {
			return "", err
		}
		dir := s.object(source)
		if err = view.Verify(ctx, dir, s.spec, v); err != nil {
			return "", err
		}
		m, err := view.Manifest(ctx, dir)
		if err != nil {
			return "", err
		}
		for _, p := range changes(before, m) {
			if prev, ok := edits[p]; ok && prev.mode != m[p] {
				return "", fmt.Errorf("提案冲突 %q: %w", p, ErrChanged)
			}
			edits[p] = edit{dir, m[p]}
		}
	}
	dir, err := os.MkdirTemp(s.root, "review-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	work := filepath.Join(dir, "candidate")
	id := token()
	if _, err = view.Checkout(ctx, s.object(main.Head), work, "candidate/"+id, s.spec, base); err != nil {
		return "", err
	}
	if err = apply(work, before, edits); err != nil {
		return "", err
	}
	v, err := view.Seal(ctx, work, s.object(id), s.spec)
	if err != nil {
		return "", err
	}
	defer s.discardUnrecorded(id, false)
	frozen := s.object(id)
	candidate, err := view.Manifest(ctx, frozen)
	if err != nil {
		return "", err
	}
	if len(changes(before, candidate)) != len(edits) {
		return "", ErrChanged
	}
	for p, e := range edits {
		if e.mode != candidate[p] {
			return "", ErrChanged
		}
	}
	verifyDir := filepath.Join(dir, "verify")
	if _, err = view.Checkout(ctx, frozen, verifyDir, "verify/"+id, s.spec, v); err != nil {
		return "", err
	}
	receipt, err := review(ctx, verifyDir)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(receipt) == "" {
		return "", errors.New("缺少合入测试证据")
	}
	if err = view.Verify(ctx, verifyDir, s.spec, v); err != nil {
		return "", err
	}
	if err = view.Verify(ctx, frozen, s.spec, v); err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	if err = cas(tx.ExecContext(ctx, "UPDATE branch SET head=?,generation=generation+1 WHERE id='main' AND head=? AND generation=?", id, main.Head, main.Generation)); err != nil {
		return "", err
	}
	for _, pr := range requests {
		if err = cas(tx.ExecContext(ctx, `UPDATE proposal SET merged=? WHERE id=? AND target=? AND merged IS NULL
   AND source=(SELECT head FROM branch WHERE id=proposal.branch)`, id, pr, main.Head)); err != nil {
			return "", err
		}
	}
	if err = record(ctx, tx, id, main.Head, v); err != nil {
		return "", err
	}
	err = s.finish(ctx, tx, b, Event{Kind: "integrate", Branch: "main", Version: id, Parent: main.Head, Digest: v.Digest, Proposals: requests, Paths: changes(before, candidate), Evidence: receipt})
	if err != nil {
		return "", err
	}
	return id, nil
}

func apply(work string, base map[string]string, edits map[string]edit) error {
	paths := make([]string, 0, len(edits))
	for p := range edits {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	// 删除先处理子项。目录发生冲突时不能递归移除另一方的新文件。
	for _, p := range slices.Backward(paths) {
		if base[p] != "" {
			if err := os.Remove(filepath.Join(work, p)); err != nil {
				return err
			}
		}
	}
	for _, p := range paths {
		e := edits[p]
		if e.mode == "" {
			continue
		}
		target := filepath.Join(work, p)
		if e.mode == "dir" {
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
			continue
		}
		if err := copyOne(e.src, p, target); err != nil {
			return err
		}
	}
	return nil
}
func copyOne(dir, p, target string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	f, info, err := unimifs.OpenSource(root, p)
	if err != nil {
		return err
	}
	defer f.Close()
	dest, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600|info.Mode().Perm()&0100)
	if err != nil {
		return err
	}
	_, err = io.Copy(dest, io.LimitReader(f, info.Size()+1))
	return errors.Join(err, dest.Close())
}
