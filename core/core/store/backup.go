package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"modernc.org/sqlite"
)

// backup 使用 SQLite 在线备份 API，覆盖仍在 WAL 中的已提交数据。
func backup(ctx context.Context, db *sql.DB, dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	path := filepath.Join(dir, "unimi-"+time.Now().UTC().Format("20060102T150405.000000000")+".db")
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	err = conn.Raw(func(raw any) error {
		b, err := raw.(interface {
			NewBackup(string) (*sqlite.Backup, error)
		}).NewBackup(path)
		if err != nil {
			return err
		}
		for more := true; more; {
			if err := ctx.Err(); err != nil {
				return errors.Join(err, b.Finish())
			}
			more, err = b.Step(128)
			if err != nil {
				return errors.Join(err, b.Finish())
			}
		}
		return b.Finish()
	})
	err = errors.Join(err, conn.Close())
	if err != nil {
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return errors.Join(err, removeErr)
		}
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, "unimi-*.db"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	for len(files) > 3 {
		if err := os.Remove(files[0]); err != nil {
			return fmt.Errorf("prune migration backup: %w", err)
		}
		files = files[1:]
	}
	return nil
}
