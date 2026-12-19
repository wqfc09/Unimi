package collab

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/ids"
)

type NoteAddInput struct {
	Kind       string `json:"kind" enum:"finding,decision,gotcha,handoff"`
	Scope      string `json:"scope" enum:"personal,workspace,session,work"`
	ScopeRef   string `json:"scope_ref,omitempty"`
	Session    string `json:"session,omitempty"`
	Body       string `json:"body"`
	Supersedes string `json:"supersedes,omitempty"`
}

type NoteListInput struct {
	Scope    string `json:"scope" enum:"personal,workspace,session,work"`
	ScopeRef string `json:"scope_ref,omitempty"`
	Limit    int    `json:"limit,omitempty" default:"50" min:"1" max:"200"`
	Before   string `json:"before,omitempty"`
}

type Note struct {
	ID              string  `json:"id"`
	Kind            string  `json:"kind"`
	Scope           string  `json:"scope"`
	ScopeRef        *string `json:"scope_ref"`
	Session         *string `json:"session"`
	Body            string  `json:"body"`
	Supersedes      *string `json:"supersedes"`
	Machine         bool    `json:"machine"`
	PendingDelivery bool    `json:"pending_delivery"`
	ArchivedAt      *int64  `json:"archived_at"`
	CreatedBy       string  `json:"created_by"`
	CreatedAt       int64   `json:"created_at"`
}

type NoteOutput struct {
	Note Note `json:"note"`
}

type NoteListOutput struct {
	Notes      []Note `json:"notes"`
	HasMore    bool   `json:"has_more"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// MachineHandoffArgs 仅供已验证生命周期组件通过进程内方法提交事实。
type MachineHandoffArgs struct {
	Scope      string
	ScopeRef   string
	Session    string
	Body       string
	Supersedes string
}

// AppendMachineHandoff 没有对应公开操作；调用者仍须携带可信用户身份。
// 本方法只追加已给出的交接内容，不声称观测过 Agent 结束或崩溃。
func (m *Module) AppendMachineHandoff(ctx context.Context, in MachineHandoffArgs) (NoteOutput, error) {
	return m.appendNote(ctx, NoteAddInput{Kind: "handoff", Scope: in.Scope, ScopeRef: in.ScopeRef, Session: in.Session, Body: in.Body, Supersedes: in.Supersedes}, true)
}

func (m *Module) noteAdd(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	return m.appendNote(ctx, args.(NoteAddInput), false)
}

func (m *Module) appendNote(ctx context.Context, in NoteAddInput, machine bool) (NoteOutput, error) {
	principal, err := m.principal(ctx)
	if err != nil {
		return NoteOutput{}, err
	}
	if in.Kind != "finding" && in.Kind != "decision" && in.Kind != "gotcha" && in.Kind != "handoff" {
		return NoteOutput{}, errs.New(errs.InvalidInput, "invalid_note_kind", "记录类型必须是 finding、decision、gotcha 或 handoff")
	}
	if strings.TrimSpace(in.Body) == "" {
		return NoteOutput{}, errs.New(errs.InvalidInput, "note_body_required", "记录内容不能为空")
	}
	ref, err := m.noteAccess(ctx, principal, in.Scope, in.ScopeRef, in.Session)
	if err != nil {
		return NoteOutput{}, err
	}
	if in.Supersedes != "" {
		if err := requireID(in.Supersedes, ids.KindNote); err != nil {
			return NoteOutput{}, err
		}
		old, err := m.loadNote(ctx, in.Supersedes)
		if err != nil {
			return NoteOutput{}, err
		}
		if _, err := m.noteAccess(ctx, principal, old.Scope, value(old.ScopeRef), value(old.Session)); err != nil {
			return NoteOutput{}, err
		}
		if old.Scope == "personal" && old.CreatedBy != principal {
			return NoteOutput{}, errs.New(errs.PermissionDenied, "personal_note_owner_required", "不能链接他人的个人记录")
		}
	}
	if in.Scope == "session" {
		in.Session = ref
	}
	item := Note{ID: string(ids.NewNote()), Kind: in.Kind, Scope: in.Scope, ScopeRef: &ref, Body: in.Body, Machine: machine, CreatedBy: principal, CreatedAt: time.Now().UTC().UnixMilli()}
	if in.Session != "" {
		item.Session = &in.Session
	}
	if in.Supersedes != "" {
		item.Supersedes = &in.Supersedes
	}
	err = m.store.Tx(ctx, func(tx host.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO p_collab_note(id,kind,scope,scope_ref,session,body,supersedes,machine,created_by,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)`, item.ID, item.Kind, item.Scope, item.ScopeRef, item.Session, item.Body, item.Supersedes, item.Machine, item.CreatedBy, item.CreatedAt)
		if err != nil {
			return storageError(err)
		}
		return nil
	})
	return NoteOutput{Note: item}, err
}

func (m *Module) noteList(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
	principal, err := m.principal(ctx)
	if err != nil {
		return nil, err
	}
	in := args.(NoteListInput)
	ref, err := m.noteAccess(ctx, principal, in.Scope, in.ScopeRef, "")
	if err != nil {
		return nil, err
	}
	if in.Before != "" {
		if err := requireID(in.Before, ids.KindNote); err != nil {
			return nil, err
		}
	}
	rows, err := m.store.DB().QueryContext(ctx, `SELECT `+noteColumns+` FROM p_collab_note WHERE scope=? AND scope_ref=? AND archived_at IS NULL AND (scope!='personal' OR created_by=?) AND (?='' OR id<?) ORDER BY id DESC LIMIT ?`, in.Scope, ref, principal, in.Before, in.Before, in.Limit+1)
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	out := NoteListOutput{Notes: []Note{}}
	for rows.Next() {
		item, err := scanNote(rows)
		if err != nil {
			return nil, storageError(err)
		}
		out.Notes = append(out.Notes, item)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(err)
	}
	if len(out.Notes) > in.Limit {
		out.Notes = out.Notes[:in.Limit]
		out.HasMore = true
		out.NextCursor = out.Notes[len(out.Notes)-1].ID
	}
	return out, nil
}

const noteColumns = `id,kind,scope,scope_ref,session,body,supersedes,machine,pending_delivery,archived_at,created_by,created_at`

func (m *Module) loadNote(ctx context.Context, id string) (Note, error) {
	item, err := scanNote(m.store.DB().QueryRowContext(ctx, `SELECT `+noteColumns+` FROM p_collab_note WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return item, errs.New(errs.NotFound, "note_not_found", "被取代的记录不存在")
	}
	if err != nil {
		return item, storageError(err)
	}
	return item, nil
}

func scanNote(row interface{ Scan(...any) error }) (Note, error) {
	var item Note
	err := row.Scan(&item.ID, &item.Kind, &item.Scope, &item.ScopeRef, &item.Session, &item.Body, &item.Supersedes, &item.Machine, &item.PendingDelivery, &item.ArchivedAt, &item.CreatedBy, &item.CreatedAt)
	return item, err
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
