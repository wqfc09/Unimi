// Package janitor implements the small, deterministic cleanup pass used by the
// local node. It intentionally knows only about Core tables and the two
// private directory roots owned by the app assembler.
package janitor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/wqfc09/unimi/core/contract/host"
	"github.com/wqfc09/unimi/core/contract/op"
)

const (
	checkoutPlainAge = 7 * 24 * time.Hour
	sessionAge       = 30 * 24 * time.Hour
	opLogAge         = 90 * 24 * time.Hour
	outboxAge        = 7 * 24 * time.Hour
)

// 幂等记录沿用 work manager 写入的 expires_at；这里不重复定义重放窗口。

type Clock func() time.Time

// Config binds the cleanup pass to one Core database and one node Home.
type Config struct {
	DB   *sql.DB
	Home string
	Now  Clock
}

type Service struct {
	db   *sql.DB
	home string
	now  Clock
}

func New(cfg Config) (*Service, error) {
	if cfg.DB == nil {
		return nil, errors.New("janitor database is required")
	}
	home := filepath.Clean(cfg.Home)
	if home == "." || home == string(filepath.Separator) || !filepath.IsAbs(home) {
		return nil, fmt.Errorf("janitor home must be an absolute private directory")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Service{db: cfg.DB, home: home, now: cfg.Now}, nil
}

type Kind string

const (
	KindCheckout    Kind = "checkout"
	KindAgentHome   Kind = "agent_home"
	KindIdempotency Kind = "idempotency"
	KindOpLog       Kind = "op_log"
	KindOutbox      Kind = "outbox"
)

type Item struct {
	Kind       Kind      `json:"kind"`
	ID         string    `json:"id"`
	Path       string    `json:"path,omitempty"`
	EligibleAt time.Time `json:"eligible_at"`
	Reason     string    `json:"reason"`

	principal string
	key       string
	node      string
	identity  string
	resource  string
	seq       int64
}

type Preview struct {
	At          time.Time    `json:"at"`
	Items       []Item       `json:"items"`
	Counts      map[Kind]int `json:"counts"`
	Limitations []string     `json:"limitations,omitempty"`
}

type Failure struct {
	Item  Item   `json:"item"`
	Error string `json:"error"`
}

type Result struct {
	At       time.Time    `json:"at"`
	Preview  Preview      `json:"preview"`
	Deleted  []Item       `json:"deleted"`
	Failures []Failure    `json:"failures,omitempty"`
	Counts   map[Kind]int `json:"counts"`
}

// RunItem 是 janitor.run 接受的清单引用；预览中的时间与原因不属于执行输入。
type RunItem struct {
	Kind Kind   `json:"kind"`
	ID   string `json:"id"`
}

// RunInput limits janitor.run to the items returned by a prior preview. When
// omitted, the operation runs the complete current preview.
type RunInput struct {
	Items []RunItem `json:"items,omitempty"`
}

// Definitions 返回清理预览和后台执行两个 Core 操作。
func (s *Service) Definitions() []op.Def {
	preview := op.Def{
		Name:        "janitor.preview",
		Summary:     "预览本机可清理的工作副本、会话与活动记录",
		Risk:        op.RiskRead,
		Mode:        op.ModeSync,
		Idempotency: op.IdemNatural,
		Visibility:  op.VisSearch,
		Output:      Preview{},
		Handler: func(ctx context.Context, _ any, _ host.WorkHandle) (any, error) {
			return s.Preview(ctx)
		},
	}
	run := op.Def{
		Name:        "janitor.run",
		Summary:     "执行本机清理预览中的删除动作",
		Risk:        op.RiskDestructive,
		Mode:        op.ModeWork,
		Idempotency: op.IdemNatural,
		Visibility:  op.VisSearch,
		Input:       RunInput{},
		Output:      Result{},
		Handler: func(ctx context.Context, args any, _ host.WorkHandle) (any, error) {
			input, ok := args.(RunInput)
			if !ok {
				return nil, fmt.Errorf("janitor.run arguments must be janitor.RunInput")
			}
			selected := make([]Item, len(input.Items))
			for i, item := range input.Items {
				selected[i] = Item{Kind: item.Kind, ID: item.ID}
			}
			return s.Run(ctx, selected)
		},
	}
	return []op.Def{preview, run}
}

func (s *Service) Preview(ctx context.Context) (Preview, error) {
	now := s.now().UTC()
	items := make([]Item, 0)
	limitations := make([]string, 0)
	seenLimitations := map[string]struct{}{}
	addLimitation := func(text string) {
		if text == "" {
			return
		}
		if _, ok := seenLimitations[text]; ok {
			return
		}
		seenLimitations[text] = struct{}{}
		limitations = append(limitations, text)
	}
	add := func(item Item) { items = append(items, item) }

	hasThreads, err := s.hasTable(ctx, "p_agent_thread")
	if err != nil {
		return Preview{}, err
	}
	threadColumns := map[string]bool{}
	if hasThreads {
		threadColumns, err = s.tableColumns(ctx, "p_agent_thread")
		if err != nil {
			return Preview{}, err
		}
	}
	threadGuard := hasThreads && threadColumns["checkout"] && threadColumns["ended_at"]
	if hasThreads && !threadGuard {
		addLimitation("p_agent_thread 缺少 checkout/ended_at，工作副本清理跳过以避免删除仍在使用的目录")
	}

	hasWorkspace, err := s.hasTable(ctx, "res_workspace")
	if err != nil {
		return Preview{}, err
	}
	workspaceColumns := map[string]bool{}
	if hasWorkspace {
		workspaceColumns, err = s.tableColumns(ctx, "res_workspace")
		if err != nil {
			return Preview{}, err
		}
	}
	workspaceKind := hasWorkspace && workspaceColumns["id"] && workspaceColumns["kind"]
	if hasWorkspace && !workspaceKind {
		addLimitation("res_workspace 缺少 kind，工作副本按 plain 的 7 天期限处理")
	}

	hasCheckouts, err := s.hasTable(ctx, "p_filesystem_checkout")
	if err != nil {
		return Preview{}, err
	}
	if hasCheckouts {
		if err := s.collectCheckouts(ctx, now, hasThreads, threadGuard, workspaceKind, add, addLimitation); err != nil {
			return Preview{}, err
		}
	} else {
		addLimitation("缺少 p_filesystem_checkout 表，跳过工作副本清理")
	}
	if hasThreads {
		if err := s.collectAgentHomes(ctx, now, threadColumns, add, addLimitation); err != nil {
			return Preview{}, err
		}
	} else {
		addLimitation("缺少 p_agent_thread 表，跳过 Agent 会话目录清理")
	}
	if err := s.collectIdempotency(ctx, now, add, addLimitation); err != nil {
		return Preview{}, err
	}
	if err := s.collectOpLog(ctx, now, add, addLimitation); err != nil {
		return Preview{}, err
	}
	if err := s.collectOutbox(ctx, now, add, addLimitation); err != nil {
		return Preview{}, err
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Kind != items[j].Kind {
			return items[i].Kind < items[j].Kind
		}
		return items[i].ID < items[j].ID
	})
	sort.Strings(limitations)
	counts := map[Kind]int{}
	for _, item := range items {
		counts[item.Kind]++
	}
	return Preview{At: now, Items: items, Counts: counts, Limitations: limitations}, nil
}

func (s *Service) Run(ctx context.Context, selected ...[]Item) (Result, error) {
	preview, err := s.Preview(ctx)
	if err != nil {
		return Result{}, err
	}
	if len(selected) > 0 && len(selected[0]) > 0 {
		preview = selectItems(preview, selected[0])
	}
	result := Result{At: preview.At, Preview: preview, Counts: map[Kind]int{}}
	for _, item := range preview.Items {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		removed, err := s.remove(ctx, item, preview.At)
		if err != nil {
			result.Failures = append(result.Failures, Failure{Item: item, Error: err.Error()})
			continue
		}
		// 并发执行时目标可能已被另一轮清理；RowsAffected=0 视为幂等空操作。
		if !removed {
			continue
		}
		result.Deleted = append(result.Deleted, item)
		result.Counts[item.Kind]++
	}
	return result, nil
}

func selectItems(preview Preview, selected []Item) Preview {
	if selected == nil {
		return preview
	}
	requested := make(map[string]struct{}, len(selected))
	for _, item := range selected {
		if item.Kind == "" || item.ID == "" {
			continue
		}
		requested[string(item.Kind)+"\x00"+item.ID] = struct{}{}
	}
	items := make([]Item, 0, len(selected))
	for _, item := range preview.Items {
		if _, ok := requested[string(item.Kind)+"\x00"+item.ID]; ok {
			items = append(items, item)
		}
	}
	counts := map[Kind]int{}
	for _, item := range items {
		counts[item.Kind]++
	}
	preview.Items = items
	preview.Counts = counts
	return preview
}

func (s *Service) collectCheckouts(ctx context.Context, now time.Time, hasThreads, threadGuard, workspaceKind bool, add func(Item), addLimitation func(string)) error {
	columns, err := s.tableColumns(ctx, "p_filesystem_checkout")
	if err != nil {
		return err
	}
	if !columns["id"] || !columns["path"] || !columns["released_at"] {
		addLimitation("p_filesystem_checkout 缺少 id/path/released_at，跳过工作副本清理")
		return nil
	}
	if workspaceKind && !columns["workspace"] {
		workspaceKind = false
		addLimitation("p_filesystem_checkout 缺少 workspace，工作副本按 plain 的 7 天期限处理")
	}
	query := `SELECT c.id,coalesce(c.path,''),coalesce(c.released_at,0),'plain' FROM p_filesystem_checkout c`
	if workspaceKind {
		query = `SELECT c.id,coalesce(c.path,''),coalesce(c.released_at,0),coalesce(w.kind,'plain') FROM p_filesystem_checkout c LEFT JOIN res_workspace w ON w.id=c.workspace`
	}
	query += ` WHERE c.released_at IS NOT NULL AND c.path IS NOT NULL AND c.path<>''`
	if hasThreads && !threadGuard {
		return nil
	}
	if threadGuard {
		query += ` AND NOT EXISTS (SELECT 1 FROM p_agent_thread t WHERE t.checkout=c.id AND t.ended_at IS NULL)`
	}
	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		if isMissingTable(err) {
			addLimitation("工作副本表结构不可用，跳过清理")
			return nil
		}
		return err
	}
	defer rows.Close()
	cutoff := now.Add(-checkoutPlainAge)
	root := filepath.Join(s.home, "checkouts")
	if workspaceKind {
		// 当前 schema 没有独立的 git-pushed 标记；released_at 是完成/推送的最小兼容代理。
		addLimitation("git 工作副本以 released_at 作为已推送完成的兼容判定")
	}
	for rows.Next() {
		var id, path, kind string
		var released int64
		if err := rows.Scan(&id, &path, &released, &kind); err != nil {
			return err
		}
		if !safeChild(root, path) || !pathExists(path) {
			continue
		}
		releasedAt := time.UnixMilli(released).UTC()
		if strings.EqualFold(kind, "git") {
			add(Item{Kind: KindCheckout, ID: id, Path: path, EligibleAt: releasedAt, Reason: "git_checkout_released"})
			continue
		}
		if releasedAt.After(cutoff) {
			continue
		}
		add(Item{Kind: KindCheckout, ID: id, Path: path, EligibleAt: releasedAt, Reason: "plain_checkout_released_7d"})
	}
	return rows.Err()
}

func (s *Service) collectAgentHomes(ctx context.Context, now time.Time, columns map[string]bool, add func(Item), addLimitation func(string)) error {
	for _, name := range []string{"id", "node", "identity", "completed_at"} {
		if !columns[name] {
			addLimitation("p_agent_thread 缺少 id/node/identity/completed_at，跳过 Agent 会话目录清理")
			return nil
		}
	}
	cutoff := now.Add(-sessionAge)
	rows, err := s.db.QueryContext(ctx, `SELECT id,node,identity,completed_at FROM p_agent_thread WHERE completed_at IS NOT NULL AND completed_at<=?`, cutoff.UnixMilli())
	if err != nil {
		if isMissingTable(err) {
			return nil
		}
		return err
	}
	defer rows.Close()
	root := filepath.Join(s.home, "agent-homes")
	for rows.Next() {
		var id, node, identity string
		var completed int64
		if err := rows.Scan(&id, &node, &identity, &completed); err != nil {
			return err
		}
		path := filepath.Join(root, node, identity, id)
		if !safeChild(root, path) || !pathExists(path) {
			continue
		}
		add(Item{Kind: KindAgentHome, ID: id, Path: path, EligibleAt: time.UnixMilli(completed).UTC(), Reason: "complete_30d", node: node, identity: identity})
	}
	return rows.Err()
}

func (s *Service) collectIdempotency(ctx context.Context, now time.Time, add func(Item), addLimitation func(string)) error {
	has, err := s.hasTable(ctx, "idempotency")
	if err != nil {
		return err
	}
	if !has {
		addLimitation("缺少 idempotency 表，跳过幂等记录清理")
		return nil
	}
	columns, err := s.tableColumns(ctx, "idempotency")
	if err != nil {
		return err
	}
	for _, name := range []string{"principal", "key", "expires_at"} {
		if !columns[name] {
			addLimitation("idempotency 缺少 principal/key/expires_at，跳过幂等记录清理")
			return nil
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT principal,key,expires_at FROM idempotency WHERE expires_at<=?`, now.UnixMilli())
	if err != nil {
		if isMissingTable(err) {
			return nil
		}
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var principal, key string
		var expires int64
		if err := rows.Scan(&principal, &key, &expires); err != nil {
			return err
		}
		add(Item{Kind: KindIdempotency, ID: principal + ":" + key, EligibleAt: time.UnixMilli(expires).UTC(), Reason: "expires_at_elapsed", principal: principal, key: key})
	}
	return rows.Err()
}

func (s *Service) collectOpLog(ctx context.Context, now time.Time, add func(Item), addLimitation func(string)) error {
	has, err := s.hasTable(ctx, "op_log")
	if err != nil {
		return err
	}
	if !has {
		addLimitation("缺少 op_log 表，跳过操作日志清理")
		return nil
	}
	columns, err := s.tableColumns(ctx, "op_log")
	if err != nil {
		return err
	}
	if !columns["id"] || !columns["ended_at"] {
		addLimitation("op_log 缺少 id/ended_at，跳过操作日志清理")
		return nil
	}
	cutoff := now.Add(-opLogAge).UnixMilli()
	query := `SELECT id,ended_at FROM op_log WHERE ended_at IS NOT NULL AND ended_at<=?`
	if columns["parent"] {
		query += ` AND NOT EXISTS (SELECT 1 FROM op_log child WHERE child.parent=op_log.id AND child.ended_at IS NULL)`
	} else {
		addLimitation("op_log 缺少 parent，无法核对子操作；按结束时间清理")
	}
	rows, err := s.db.QueryContext(ctx, query, cutoff)
	if err != nil {
		if isMissingTable(err) {
			return nil
		}
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var ended int64
		if err := rows.Scan(&id, &ended); err != nil {
			return err
		}
		add(Item{Kind: KindOpLog, ID: id, EligibleAt: time.UnixMilli(ended).UTC(), Reason: "ended_90d"})
	}
	return rows.Err()
}

func (s *Service) collectOutbox(ctx context.Context, now time.Time, add func(Item), addLimitation func(string)) error {
	hasOutbox, err := s.hasTable(ctx, "outbox")
	if err != nil {
		return err
	}
	if !hasOutbox {
		addLimitation("缺少 outbox 表，跳过事件出箱清理")
		return nil
	}
	hasCursor, err := s.hasTable(ctx, "consumer_cursor")
	if err != nil {
		return err
	}
	if !hasCursor {
		addLimitation("缺少 consumer_cursor 表，跳过事件出箱清理")
		return nil
	}
	outboxColumns, err := s.tableColumns(ctx, "outbox")
	if err != nil {
		return err
	}
	cursorColumns, err := s.tableColumns(ctx, "consumer_cursor")
	if err != nil {
		return err
	}
	for _, name := range []string{"id", "at", "delivered_at"} {
		if !outboxColumns[name] {
			addLimitation("outbox 缺少 id/at/delivered_at，跳过事件出箱清理")
			return nil
		}
	}
	for _, name := range []string{"source_node", "resource_id", "applied_seq"} {
		if !cursorColumns[name] {
			addLimitation("consumer_cursor 缺少" + name + "，跳过事件出箱清理")
			return nil
		}
	}

	cutoff := now.Add(-outboxAge).UnixMilli()
	rows, err := s.db.QueryContext(ctx, `SELECT id,node,resource,seq,at
		FROM outbox WHERE delivered_at IS NOT NULL AND at<=?`, cutoff)
	if err != nil {
		if isMissingTable(err) {
			return nil
		}
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, node, resource string
		var seq, at int64
		if err := rows.Scan(&id, &node, &resource, &seq, &at); err != nil {
			return err
		}
		var consumers int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM consumer_cursor
			WHERE source_node=? AND resource_id=?`, node, resource).Scan(&consumers); err != nil {
			return err
		}
		if consumers == 0 {
			continue
		}
		var passed int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM consumer_cursor
			WHERE source_node=? AND resource_id=? AND applied_seq>=?`, node, resource, seq).Scan(&passed); err != nil {
			return err
		}
		if passed == consumers {
			remotePassed, err := s.remoteCursorsCover(ctx, now, node, resource, seq)
			if err != nil {
				return err
			}
			if remotePassed {
				add(Item{Kind: KindOutbox, ID: id, EligibleAt: time.UnixMilli(at).UTC(), Reason: "all_cursors_passed_7d", node: node, resource: resource, seq: seq})
			}
		}
	}
	return rows.Err()

}

func (s *Service) remove(ctx context.Context, item Item, at time.Time) (bool, error) {
	switch item.Kind {
	case KindCheckout:
		if !safeChild(filepath.Join(s.home, "checkouts"), item.Path) {
			return false, fmt.Errorf("unsafe checkout path %q", item.Path)
		}
		eligible, err := s.checkoutStillEligible(ctx, item)
		if err != nil || !eligible {
			return false, err
		}
		if !pathExists(item.Path) {
			return false, nil
		}
		if err := os.RemoveAll(item.Path); err != nil {
			return false, err
		}
		return true, nil
	case KindAgentHome:
		if !safeChild(filepath.Join(s.home, "agent-homes"), item.Path) {
			return false, fmt.Errorf("unsafe agent home path %q", item.Path)
		}
		eligible, err := s.agentHomeStillEligible(ctx, item)
		if err != nil || !eligible {
			return false, err
		}
		if !pathExists(item.Path) {
			return false, nil
		}
		if err := os.RemoveAll(item.Path); err != nil {
			return false, err
		}
		return true, nil
	case KindIdempotency:
		result, err := s.db.ExecContext(ctx, `DELETE FROM idempotency WHERE principal=? AND key=? AND expires_at<=?`, item.principal, item.key, at.UnixMilli())
		return rowsAffected(result, err)
	case KindOpLog:
		query := `DELETE FROM op_log WHERE id=? AND ended_at IS NOT NULL AND ended_at<=?`
		columns, err := s.tableColumns(ctx, "op_log")
		if err != nil {
			return false, err
		}
		if columns["parent"] {
			query += ` AND NOT EXISTS (SELECT 1 FROM op_log child WHERE child.parent=op_log.id AND child.ended_at IS NULL)`
		}
		result, err := s.db.ExecContext(ctx, query, item.ID, at.Add(-opLogAge).UnixMilli())
		return rowsAffected(result, err)
	case KindOutbox:
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		// Recheck remote delivery while the immediate transaction owns the
		// write lock. Sender claims and ACK cursor updates therefore cannot
		// race this delete between a preview check and DELETE.
		remotePassed, err := s.remoteCursorsCoverQuery(ctx, at, item.node, item.resource, item.seq, tx)
		if err != nil || !remotePassed {
			return false, err
		}
		result, err := tx.ExecContext(ctx, `DELETE FROM outbox WHERE id=? AND delivered_at IS NOT NULL AND at<=?`, item.ID, at.Add(-outboxAge).UnixMilli())
		removed, err := rowsAffected(result, err)
		if err != nil || !removed {
			return removed, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sync_remote_sent WHERE source_node=? AND resource_id=? AND seq=?`, item.node, item.resource, item.seq); err != nil {
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown janitor item kind %q", item.Kind)
	}
}

// remoteCursorsCover is the remote-delivery half of the outbox retention
// gate. A configured peer without a durable applied cursor keeps the event;
// unknown/failed ACKs therefore cannot be mistaken for local delivery.
func (s *Service) remoteCursorsCover(ctx context.Context, now time.Time, sourceNode, resource string, seq int64) (bool, error) {
	return s.remoteCursorsCoverQuery(ctx, now, sourceNode, resource, seq, s.db)
}

type rowQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// remoteCursorsCoverQuery evaluates all remote retention gates against the
// supplied connection. remove() passes its write transaction so sender claims
// cannot appear after the check and still be deleted by the same run.
func (s *Service) remoteCursorsCoverQuery(ctx context.Context, now time.Time, sourceNode, resource string, seq int64, q rowQueryer) (bool, error) {
	hasPeers, err := s.hasTable(ctx, "sync_peer")
	if err != nil {
		return false, err
	}
	hasCursors, err := s.hasTable(ctx, "sync_remote_cursor")
	if err != nil {
		return false, err
	}
	hasSent, err := s.hasTable(ctx, "sync_remote_sent")
	if err != nil {
		return false, err
	}
	hasDelegation, err := s.hasTable(ctx, "authz_sync_delegation")
	if err != nil {
		return false, err
	}
	if !hasPeers || !hasCursors || !hasSent || !hasDelegation {
		return false, nil
	}
	nowMillis := now.UTC().UnixMilli()
	var peers int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sync_peer p JOIN res_node n ON n.id=p.peer AND n.state='trusted'
		WHERE EXISTS (SELECT 1 FROM sync_remote_sent sent WHERE sent.peer=p.peer AND sent.source_node=? AND sent.resource_id=? AND sent.seq=?)
		   OR EXISTS (SELECT 1 FROM sync_peer_resource manifest WHERE manifest.peer=p.peer AND manifest.resource_id=? AND manifest.enabled=1)
		   OR EXISTS (SELECT 1 FROM authz_sync_delegation grant_row WHERE grant_row.delegate_node=p.peer AND grant_row.operation='sync.pull' AND grant_row.resource=? AND grant_row.expires_at>?)`, sourceNode, resource, seq, resource, resource, nowMillis).Scan(&peers); err != nil {
		return false, err
	}
	if peers == 0 {
		return true, nil
	}
	var missing int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sync_peer p JOIN res_node n ON n.id=p.peer AND n.state='trusted'
		WHERE (EXISTS (SELECT 1 FROM sync_remote_sent sent WHERE sent.peer=p.peer AND sent.source_node=? AND sent.resource_id=? AND sent.seq=?)
		   OR EXISTS (SELECT 1 FROM sync_peer_resource manifest WHERE manifest.peer=p.peer AND manifest.resource_id=? AND manifest.enabled=1)
		   OR EXISTS (SELECT 1 FROM authz_sync_delegation grant_row WHERE grant_row.delegate_node=p.peer AND grant_row.operation='sync.pull' AND grant_row.resource=? AND grant_row.expires_at>?))
		  AND (NOT EXISTS (SELECT 1 FROM sync_remote_sent sent WHERE sent.peer=p.peer AND sent.source_node=? AND sent.resource_id=? AND sent.seq=?)
		   OR NOT EXISTS (SELECT 1 FROM sync_remote_cursor c WHERE c.peer=p.peer AND c.source_node=? AND c.resource_id=? AND c.applied_seq>=?))`, sourceNode, resource, seq, resource, resource, nowMillis, sourceNode, resource, seq, sourceNode, resource, seq).Scan(&missing); err != nil {
		return false, err
	}
	return missing == 0, nil
}

// checkoutStillEligible rechecks the durable receipt immediately before
// deleting a directory. Preview and run are separate calls, so a checkout can
// have been released again or attached to a live thread in between them.
func (s *Service) checkoutStillEligible(ctx context.Context, item Item) (bool, error) {
	var released sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT released_at FROM p_filesystem_checkout WHERE id=? AND path=?`, item.ID, item.Path).Scan(&released)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && isMissingTable(err)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !released.Valid || released.Int64 != item.EligibleAt.UnixMilli() {
		return false, nil
	}
	hasThreads, err := s.hasTable(ctx, "p_agent_thread")
	if err != nil || !hasThreads {
		return err == nil, err
	}
	columns, err := s.tableColumns(ctx, "p_agent_thread")
	if err != nil {
		return false, err
	}
	if !columns["checkout"] || !columns["ended_at"] {
		return false, nil
	}
	var active int
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM p_agent_thread WHERE checkout=? AND ended_at IS NULL`, item.ID).Scan(&active)
	return active == 0, err
}

// agentHomeStillEligible applies the same recheck to SDK session directories.
// The private node/identity fields come from the preview row and let us detect
// a completed_at update without trusting the path alone.
func (s *Service) agentHomeStillEligible(ctx context.Context, item Item) (bool, error) {
	if item.node == "" || item.identity == "" {
		return true, nil
	}
	var completed sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT completed_at FROM p_agent_thread WHERE id=? AND node=? AND identity=?`, item.ID, item.node, item.identity).Scan(&completed)
	if errors.Is(err, sql.ErrNoRows) || (err != nil && isMissingTable(err)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return completed.Valid && completed.Int64 == item.EligibleAt.UnixMilli(), nil
}

func rowsAffected(result sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

func (s *Service) hasTable(ctx context.Context, name string) (bool, error) {
	var found string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Service) tableColumns(ctx context.Context, name string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `PRAGMA table_info(`+quoteIdentifier(name)+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	columns := map[string]bool{}
	for rows.Next() {
		var cid, notNull, pk int
		var column, columnType string
		var defaultValue sql.NullString
		if err := rows.Scan(&cid, &column, &columnType, &notNull, &defaultValue, &pk); err != nil {
			return nil, err
		}
		columns[column] = true
	}
	return columns, rows.Err()
}

func quoteIdentifier(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func safeChild(root, path string) bool {
	root, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return false
	}
	path, err = filepath.Abs(filepath.Clean(path))
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func isMissingTable(err error) bool {
	return err != nil && strings.Contains(strings.ToLower(err.Error()), "no such table")
}
