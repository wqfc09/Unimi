package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/wqfc09/unimi/unimifs/ledger"
	"github.com/wqfc09/unimi/unimifs/view"
	_ "modernc.org/sqlite"
)

const projectUsage = `unimifs project <动作> -root /私有库 [选项]
  init       -source /可信源目录 -kind plain|git|hybrid [-data 数据目录，可重复]
  fork       -session 根会话 -executor 执行者
  head       [-branch 分支，默认 main]
  checkpoint -branch 分支 [-expect 预期版本]
  watch      -branch 分支 [-interval 2s]
  propose    -branch 分支 [-expect 预期版本]
  integrate  -proposal 提案编号（可重复） -test /可信程序 [-- 参数...]
  events     [-after 已读序号]   每次最多 128 条本机活动
  receive    -origin 已授权来源ID    从标准输入接收一批 events 输出（最多 8 MiB）
  sync       -source /来源库 -target /目标库   仅同步活动，不使用 -root
  restore    -version 版本编号 -dest /新目录
  relay      -version 版本编号 -dest /新文件.bundle   仅 Git，含完整可达历史
  backup     -dest /新恢复点
  recover    -dest /新私有库
仅限可信单人宿主。分支操作须带创建时的 -session 和 -executor，可成对附加 -work 与 -attempt。
使用可信仓库和测试程序。封存时暂停写入，合入只推进本机私有库，测试在独立候选目录执行。`

type projectEvents struct {
	Origin  string
	Entries []ledger.Entry
}
type projectCursor struct {
	Origin, Target string
	Cursor         int64
}

type projectOptions struct {
	origin                                                       string
	input                                                        io.Reader
	root, source, target, dest, branch, expect, version, program string
	spec                                                         view.Spec
	proposals, arguments                                         []string
	actor                                                        ledger.Binding
	interval                                                     time.Duration
	after                                                        int64
}

func runProject(ctx context.Context, args []string, input io.Reader, out io.Writer) (retErr error) {
	if len(args) == 0 || args[0] == "-help" || args[0] == "--help" || args[0] == "-h" {
		_, err := fmt.Fprintln(out, projectUsage)
		return err
	}
	action := args[0]
	var p projectOptions
	f := flag.NewFlagSet("unimifs project "+action, flag.ContinueOnError)
	f.SetOutput(out)
	if action != "sync" {
		f.StringVar(&p.root, "root", "", "宿主私有库绝对路径")
	}
	f.StringVar(&p.actor.Session, "session", "", "根会话编号")
	f.StringVar(&p.actor.Executor, "executor", "", "实际执行者编号")
	f.StringVar(&p.actor.Work, "work", "", "任务编号")
	f.StringVar(&p.actor.Attempt, "attempt", "", "执行尝试编号")
	switch action {
	case "init":
		f.StringVar(&p.source, "source", "", "可信源目录绝对路径")
		f.StringVar(&p.spec.Kind, "kind", "", "plain、git 或 hybrid")
		f.Func("data", "hybrid 数据目录，可重复", func(v string) error { p.spec.Data = append(p.spec.Data, v); return nil })
	case "head", "checkpoint", "watch", "propose":
		f.StringVar(&p.branch, "branch", "main", "分支编号")
		if action == "watch" {
			f.DurationVar(&p.interval, "interval", 2*time.Second, "完整巡检周期")
		}
		if action == "checkpoint" || action == "propose" {
			f.StringVar(&p.expect, "expect", "", "预期分支版本")
		}
	case "fork":
	case "integrate":
		f.StringVar(&p.program, "test", "", "可信测试程序绝对路径")
		f.Func("proposal", "提案编号，可重复", func(v string) error { p.proposals = append(p.proposals, v); return nil })
	case "events":
		f.Int64Var(&p.after, "after", 0, "已读活动序号")
	case "receive":
		p.input = input
		f.StringVar(&p.origin, "origin", "", "可信宿主已授权的来源 ID")
	case "sync":
		f.StringVar(&p.source, "source", "", "来源私有库")
		f.StringVar(&p.target, "target", "", "目标私有库")
	case "restore", "backup", "recover", "relay":
		f.StringVar(&p.dest, "dest", "", "不存在的独立目标绝对路径")
		if action == "restore" || action == "relay" {
			f.StringVar(&p.version, "version", "", "恢复版本编号")
		}
	default:
		return fmt.Errorf("未知操作 %q，详见 unimifs project -help", action)
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if action == "integrate" {
		if !filepath.IsAbs(p.program) || len(p.proposals) == 0 {
			return errors.New("合入需要 -proposal 和 -test 绝对路径")
		}
		p.arguments = f.Args()
	} else if f.NArg() != 0 {
		return errors.New("存在多余参数，详见 unimifs project -help")
	}
	if action == "sync" {
		p.root = p.source
	}
	if action == "init" && p.spec.Kind == "" {
		return errors.New("必须指定 -kind")
	}
	if p.after < 0 {
		return errors.New("活动序号不能为负")
	}
	if p.branch == "main" && action != "head" {
		return errors.New("请用 -branch 指定任务分支")
	}
	worker := action == "fork" || p.branch != "" && p.branch != "main"
	p.actor.Principal = fmt.Sprintf("uid:%d", os.Geteuid())
	if !worker && p.actor.Session == "" && p.actor.Executor == "" {
		p.actor.Session = fmt.Sprintf("cli:%d", os.Getpid())
		p.actor.Executor = p.actor.Principal
	}
	if strings.TrimSpace(p.actor.Session) == "" || strings.TrimSpace(p.actor.Executor) == "" || (p.actor.Work == "") != (p.actor.Attempt == "") {
		return errors.New("请指定实际 -session 和 -executor，任务编号和执行尝试也须成对提供")
	}
	var err error
	p.root, err = projectPath(p.root)
	if err != nil {
		return err
	}
	if action == "init" {
		if !filepath.IsAbs(p.source) {
			return errors.New("需要 -source 绝对路径")
		}
		p.source, err = filepath.EvalSymlinks(p.source)
		if err != nil {
			return err
		}
		if projectOverlap(p.root, p.source) {
			return errors.New("源目录须为独立于私有库的绝对目录")
		}
		info, err := os.Stat(p.source)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("源必须为目录")
		}
		if err = os.Mkdir(p.root, 0700); err != nil {
			return err
		}
	}
	if action != "recover" && action != "events" && action != "head" && action != "restore" && action != "sync" {
		if err = mutableProject(p.root); err != nil {
			return err
		}
	}
	db, err := projectDB(p.root, action == "init")
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	var s *ledger.Store
	if action == "init" {
		s, err = ledger.Init(ctx, db, p.root, p.source, p.spec, p.actor)
	} else {
		s, err = ledger.Open(ctx, db, p.root)
	}
	if err != nil {
		return err
	}
	result, err := p.execute(ctx, s, action)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(result)
}

// 解析父目录中的符号链接，保留最后一段交给 Lstat 或排他创建。
func projectPath(path string) (string, error) {
	if !filepath.IsAbs(path) {
		return "", errors.New("需要绝对路径")
	}
	path = filepath.Clean(path)
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func projectOverlap(a, b string) bool {
	a = strings.ToLower(filepath.Clean(a))
	b = strings.ToLower(filepath.Clean(b))
	return a == "/" || b == "/" || strings.HasPrefix(a+"/", b+"/") || strings.HasPrefix(b+"/", a+"/")
}

func mutableProject(root string) error {
	_, err := os.Lstat(filepath.Join(root, "recovery-point"))
	if err == nil {
		return errors.New("恢复点只读，请先 recover 到独立私有库")
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func projectDB(root string, create bool) (*sql.DB, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("版本库必须是本机私有目录")
	}
	path := filepath.Join(root, "ledger.db")
	if create {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err = file.Close(); err != nil {
			return nil, err
		}
	} else {
		info, err := os.Lstat(path)
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			return nil, errors.New("账本需要普通文件")
		}
	}
	// 路径作为 URL 的 Path 编码，拒绝在打开已有库时自动创建新数据库。
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path)}
	q := u.Query()
	q.Set("mode", "rw")
	q.Set("_txlock", "immediate")
	q.Set("_pragma", "busy_timeout(5000)")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

func (p projectOptions) execute(ctx context.Context, s *ledger.Store, action string) (any, error) {
	b := p.actor
	switch action {
	case "init":
		main, err := s.Head(ctx, b, "main")
		return struct {
			Origin string
			ledger.Branch
		}{s.Origin(), main}, err
	case "fork":
		return s.Fork(ctx, b, b)
	case "head", "checkpoint", "propose":
		br, err := s.Head(ctx, b, p.branch)
		if err != nil {
			return nil, err
		}
		if p.expect != "" && p.expect != br.Head {
			return nil, ledger.ErrChanged
		}
		if action == "checkpoint" {
			return s.Checkpoint(ctx, b, br)
		}
		if action == "propose" {
			return s.Propose(ctx, b, br)
		}
		return br, nil
	case "watch":
		return nil, s.Observe(ctx, b, p.branch, p.interval)
	case "integrate":
		var evidence string
		version, err := s.Integrate(ctx, b, p.proposals, func(ctx context.Context, dir string) (string, error) {
			cmd := exec.CommandContext(ctx, p.program, p.arguments...)
			cmd.Dir = dir
			cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
			if err := cmd.Run(); err != nil {
				return "", fmt.Errorf("候选测试未通过: %w", err)
			}
			evidence = fmt.Sprintf("%q exit=0 %s", p.program, time.Now().UTC().Format(time.RFC3339Nano))
			return evidence, nil
		})
		return struct{ Version, Evidence string }{version, evidence}, err
	case "events":
		rows, err := s.Since(ctx, b, p.after)
		if rows == nil {
			rows = []ledger.Entry{}
		}
		return projectEvents{s.Origin(), rows}, err
	case "receive":
		return p.receive(ctx, s)
	case "sync":
		return p.sync(ctx, s)
	case "relay":
		return p.relay(ctx, s)
	case "restore", "backup", "recover":
		dest, err := projectPath(p.dest)
		if err != nil {
			return nil, err
		}
		if projectOverlap(p.root, dest) {
			return nil, errors.New("目标目录不能与私有库相互包含")
		}
		if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
			if err == nil {
				return nil, os.ErrExist
			}
			return nil, err
		}
		switch action {
		case "restore":
			err = s.Restore(ctx, b, p.version, dest)
		case "backup":
			err = s.Backup(ctx, b, dest)
		case "recover":
			err = s.Recover(ctx, b, dest)
		}
		return struct{ Directory string }{dest}, err
	}
	return nil, errors.New("未知项目操作")
}

func (p projectOptions) sync(ctx context.Context, src *ledger.Store) (_ any, retErr error) {
	target, err := projectPath(p.target)
	if err != nil {
		return nil, err
	}
	if projectOverlap(p.root, target) {
		return nil, errors.New("同步要求两个独立的私有库")
	}
	if err = mutableProject(target); err != nil {
		return nil, err
	}
	db, err := projectDB(target, false)
	if err != nil {
		return nil, err
	}
	defer func() { retErr = errors.Join(retErr, db.Close()) }()
	dst, err := ledger.Open(ctx, db, target)
	if err != nil {
		return nil, err
	}
	// 游标由接收端确定。重新带上最后一条确认过的记录，以便核对来源回滚或重复。
	origin := src.Origin()
	cursor, err := dst.Receive(ctx, p.actor, origin, nil)
	if err != nil {
		return nil, err
	}
	after := max(0, cursor-1)
	for {
		batch, err := src.Since(ctx, p.actor, after)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			if after < cursor {
				return nil, ledger.ErrChanged
			}
			break
		}
		next, err := dst.Receive(ctx, p.actor, origin, batch)
		if err != nil {
			return nil, err
		}
		if next != batch[len(batch)-1].Seq {
			return nil, ledger.ErrChanged
		}
		after, cursor = next, next
	}
	return projectCursor{origin, dst.Origin(), cursor}, nil
}

// 调用者通过可信管道交付一份 events 输出，不能用载荷中的来源代替宿主选择。
func (p projectOptions) receive(ctx context.Context, dst *ledger.Store) (projectCursor, error) {
	var result projectCursor
	if p.origin == "" {
		return result, errors.New("需要 -origin 指定已授权来源")
	}
	const maxBatch = 8 << 20
	data, err := io.ReadAll(io.LimitReader(p.input, maxBatch+1))
	if err != nil {
		return result, err
	}
	if len(data) > maxBatch {
		return result, errors.New("活动批次超过 8 MiB")
	}
	var batch projectEvents
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&batch); err != nil {
		return result, err
	}
	if decoder.Decode(new(any)) != io.EOF || batch.Origin != p.origin || batch.Entries == nil || len(batch.Entries) > 128 {
		return result, errors.New("需要指定来源的单批活动，最多 128 条")
	}
	for i := 1; i < len(batch.Entries); i++ {
		if batch.Entries[i].Seq != batch.Entries[i-1].Seq+1 {
			return result, errors.New("批次序号不连续")
		}
	}
	// Receive 在写入事务中逐条检查来源、重复内容和接收游标。
	cursor, err := dst.Receive(ctx, p.actor, p.origin, batch.Entries)
	return projectCursor{p.origin, dst.Origin(), cursor}, err
}
