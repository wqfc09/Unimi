package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// Event 仅携带活动元数据。接收端永远不据此宣称文件已到达或授予访问权。
type Event struct {
	Origin, Kind, Branch, Parent, Version, Digest string
	At                                            int64
	Actor                                         Binding
	Paths                                         []string
	Proposals                                     []string
	Evidence                                      string
}
type Entry struct {
	Seq   int64
	Event Event
}

func (s *Store) Origin() string { return s.id }
func (s *Store) finish(ctx context.Context, tx *sql.Tx, b Binding, e Event) error {
	e.Origin = s.id
	e.Actor = b
	e.At = time.Now().UTC().UnixMilli()
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO activity(body) VALUES (?)", string(raw)); err != nil {
		return err
	}
	return tx.Commit()
}

// Since 从目标已确认的游标之后读取下一批，发送失败可重新取同一批。
func (s *Store) Since(ctx context.Context, owner Binding, after int64) ([]Entry, error) {
	if owner.Principal != s.owner || owner.check() != nil {
		return nil, ErrDenied
	}
	rows, err := s.db.QueryContext(ctx, "SELECT seq,body FROM activity WHERE seq>? ORDER BY seq LIMIT 128", after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []Entry
	for rows.Next() {
		var row Entry
		var raw string
		if err = rows.Scan(&row.Seq, &raw); err != nil {
			return nil, err
		}
		if err = json.Unmarshal([]byte(raw), &row.Event); err != nil {
			return nil, err
		}
		entries = append(entries, row)
	}
	return entries, rows.Err()
}

// Receive 由接收端宿主授权并固定来源。拒绝缺号及同序号不同内容；事务提交后才确认。
func (s *Store) Receive(ctx context.Context, owner Binding, origin string, batch []Entry) (int64, error) {
	if owner.Principal != s.owner || owner.check() != nil || !validID(origin) || origin == s.id {
		return 0, ErrDenied
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var last int64
	if err = tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq),0) FROM received WHERE origin=?", origin).Scan(&last); err != nil {
		return 0, err
	}
	for _, it := range batch {
		e := it.Event
		if e.Origin != origin || it.Seq <= 0 || it.Seq > last+1 || e.Actor.check() != nil || !validID(e.Version) {
			return 0, errors.New("活动来源、身份、版本或顺序不符")
		}
		raw, err := json.Marshal(e)
		if err != nil {
			return 0, err
		}
		if it.Seq <= last {
			var known string
			if err = tx.QueryRowContext(ctx, "SELECT body FROM received WHERE origin=? AND seq=?", origin, it.Seq).Scan(&known); err != nil {
				return 0, err
			}
			if known != string(raw) {
				return 0, ErrChanged
			}
			continue
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO received VALUES(?,?,?)", origin, it.Seq, string(raw)); err != nil {
			return 0, err
		}
		last = it.Seq
	}
	if err = tx.Commit(); err != nil {
		return 0, err
	}
	return last, nil
}
