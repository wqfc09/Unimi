package main

import (
	"context"
	"flag"
	"log"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
)

func main() {
	base := flag.String("base", "", "本机 AgentENV 安装目录")
	flag.Parse()
	if *base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			log.Fatal(err)
		}
		*base = filepath.Join(home, "Library", "Application Support", "Unimi", "AgentENV")
	}
	root, err := filepath.Abs(*base)
	if err != nil {
		log.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	mygo.App.SetName("Unimi")
	mygo.App.SetActivationPolicy(mygo.ActivationPolicyAccessory)
	mygo.App.WhenReady(func() {
		tray, err := mygo.NewTray(mygo.TrayOptions{Icon: iconData("tray"), IconIsTemplate: true, ToolTip: "Unimi"})
		if err != nil {
			log.Fatal(err)
		}
		mygo.App.OnWillQuit(func(*mygo.QuitEvent) { cancel(); tray.Destroy() })
		refresh := make(chan struct{}, 1)
		var revision atomic.Uint64
		requestRefresh := func() {
			revision.Add(1)
			select {
			case refresh <- struct{}{}:
			default:
			}
		}
		a := actions{pending: make(map[string]bool), errors: make(map[string]string)}
		var current status
		var currentMessage string
		show := func(s status, message string) {
			current, currentMessage = s, message
			items := a.menu(s, message, requestRefresh, mygo.App.Quit)
			tray.SetMenu(mygo.NewMenu(items))
		}
		a.open = func(target string, w workspace) {
			if ctx.Err() != nil || !current.visible(target, w) {
				return
			}
			v := &preview{target: target, workspace: w, message: "正在读取…"}
			a.preview = v
			show(current, currentMessage)
			workers.Go(func() {
				entries, msg := listRoot(ctx, root, target, w.Root)
				mygo.RunOnMain(func() {
					if ctx.Err() != nil || a.preview != v {
						return
					}
					v.entries, v.message = entries, msg
					if msg != "" {
						requestRefresh()
					}
					show(current, currentMessage)
				})
			})
		}
		a.start = func(node string) {
			if a.pending[node] || ctx.Err() != nil {
				return
			}
			a.pending[node] = true
			if a.preview != nil && a.preview.target == node {
				a.preview = nil
			}
			show(current, currentMessage)
			workers.Go(func() {
				msg := connect(ctx, root, node)
				mygo.RunOnMain(func() {
					if ctx.Err() != nil {
						return
					}
					a.errors[node] = msg
					requestRefresh()
				})
			})
		}
		show(status{}, "正在查询…")
		// 单个后台循环串行处理手动与定时刷新，菜单线程只负责渲染。
		workers.Go(func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				before := revision.Load()
				s, message := readStatus(ctx, root)
				if ctx.Err() != nil {
					return
				}
				mygo.RunOnMain(func() {
					if ctx.Err() != nil {
						return
					}
					// 手动检查可能在查询期间已得到拒绝，丢弃先前发出的查询。
					if before != revision.Load() {
						return
					}
					if v := a.preview; v != nil && !s.visible(v.target, v.workspace) {
						a.preview = nil
					}
					for node := range a.errors {
						delete(a.pending, node)
					}
					show(s, message)
					clear(a.errors)
				})
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				case <-refresh:
				}
			}
		})
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
	cancel()
	workers.Wait()
}
