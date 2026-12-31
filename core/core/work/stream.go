package work

import (
	"context"
	"database/sql"
	"io"
	"unicode/utf8"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// OutputSize 为同一任务内各条命令划分独立的接回游标。
func (m *Manager) OutputSize(ctx context.Context, id ids.WorkID) (int, error) {
	var size int
	err := m.store.DB().QueryRowContext(ctx, `SELECT coalesce((SELECT length(output) FROM work_stream WHERE work=?),0)`, id).Scan(&size)
	return size, err
}

type streamWriter struct {
	ctx     context.Context
	manager *Manager
	id      ids.WorkID
}

// Output 将已限量的远端输出留在原任务下，客户端退出不影响写入。
func (m *Manager) Output(ctx context.Context, id ids.WorkID) io.Writer {
	return streamWriter{ctx, m, id}
}
func (s streamWriter) Write(p []byte) (int, error) {
	_, err := s.manager.store.DB().ExecContext(s.ctx, `INSERT INTO work_stream(work,output) VALUES(?,?) ON CONFLICT(work) DO UPDATE SET output=CAST(output || excluded.output AS BLOB)`, s.id, p)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

type OutputPage struct {
	Text   string `json:"text"`
	Cursor int64  `json:"cursor"`
	More   bool   `json:"more"`
	State  string `json:"state"`
}

// Attach 从同一次数据库读取取得状态与字节页。运行中截断的 UTF-8 尾部留给下次。
func (m *Manager) Attach(ctx context.Context, id ids.WorkID, cursor int64) (OutputPage, error) {
	const limit = 16 << 10
	var page OutputPage
	var size int64
	var data []byte
	err := m.store.DB().QueryRowContext(ctx, `SELECT w.state,coalesce(length(s.output),0),substr(s.output,?,?) FROM work w LEFT JOIN work_stream s ON s.work=w.id WHERE w.id=?`, cursor+1, limit, id).Scan(&page.State, &size, &data)
	if err == sql.ErrNoRows {
		return page, errs.New(errs.NotFound, "work_missing", "找不到任务")
	}
	if err != nil {
		return page, err
	}
	if cursor < 0 || cursor > size {
		return page, errs.New(errs.InvalidInput, "invalid_work_cursor", "输出游标超出范围")
	}
	page.More = cursor+int64(len(data)) < size
	if page.More || (!terminal(State(page.State)) && State(page.State) != Unknown) {
		for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
			if utf8.RuneStart(data[i]) {
				if !utf8.FullRune(data[i:]) {
					data = data[:i]
				}
				break
			}
		}
	}
	page.Text = string(data)
	page.Cursor = cursor + int64(len(data))
	return page, nil
}
