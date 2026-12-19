package config

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
)

// StoredIdentity 只读解析已有Home的节点身份，供Store创建前确定事件来源。
// 尚无配置表或版本时返回found=false；不能把数据库错误当作新Home。
func StoredIdentity(ctx context.Context, path string) (id string, found bool, retErr error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	} else if err != nil {
		return "", false, err
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", false, err
	}
	uri := &url.URL{Scheme: "file", Path: filepath.ToSlash(absolute)}
	query := uri.Query()
	query.Set("mode", "ro")
	uri.RawQuery = query.Encode()
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		return "", false, err
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	var present int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='store_config_revision'`).Scan(&present); err != nil {
		return "", false, err
	}
	if present == 0 {
		return "", false, nil
	}
	err = db.QueryRowContext(ctx, `SELECT node_id FROM store_config_revision ORDER BY version DESC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return id, true, nil
}
