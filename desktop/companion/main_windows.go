package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/egoist/mygo"
)

func readWSL(ctx context.Context, helper string, args []string) (status, string) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, helper, args...)
	// 无控制台启动助手，WSL 输出只通过管道读取。
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.Output()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return status{}, "WSL 查询超时"
	case errors.Is(err, os.ErrNotExist):
		return status{}, "未找到同目录的 WSL 助手"
	case err != nil:
		return status{}, "WSL 或 Unimi 后端不可用"
	}
	return decodeWSL(out)
}

func main() {
	distro := flag.String("distro", "", "WSL 发行版")
	home := flag.String("home", "", "WSL 内的 Unimi Home 绝对路径")
	unimi := flag.String("unimi", "", "WSL 内的 unimi 程序绝对路径")
	user := flag.String("user", "", "WSL 用户，省略时使用发行版默认用户")
	flag.Parse()
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	helper := filepath.Join(filepath.Dir(exe), "unimi-wsl-helper.exe")
	args := []string{"status", "--distro", *distro, "--home", *home, "--unimi", *unimi}
	if *user != "" {
		args = append(args, "--user", *user)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var workers sync.WaitGroup
	mygo.App.SetName("Unimi")
	mygo.App.WhenReady(func() {
		tray, err := mygo.NewTray(mygo.TrayOptions{ID: "unimi-wsl", Icon: iconData("tray"), IconIsTemplate: true, ToolTip: "Unimi · WSL"})
		if err != nil {
			log.Fatal(err)
		}
		mygo.App.OnWillQuit(func(*mygo.QuitEvent) { cancel(); tray.Destroy() })
		configured := *distro != "" && *home != "" && *unimi != "" && flag.NArg() == 0
		refresh := make(chan struct{}, 1)
		show := func(s status, message string) {
			items := rows(s, message)
			items = append(items, mygo.Separator(),
				&mygo.MenuItem{Label: "刷新", Disabled: !configured, Icon: icons["refresh"], Click: func(*mygo.MenuItem, *mygo.Window) {
					select {
					case refresh <- struct{}{}:
					default:
					}
				}},
				&mygo.MenuItem{Label: "退出 Unimi 托盘", Icon: icons["power"], Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }},
			)
			tray.SetMenu(mygo.NewMenu(items))
		}
		if !configured {
			show(status{}, "启动参数应为 -distro -home -unimi [-user]")
			return
		}
		show(status{}, "正在查询 WSL…")
		workers.Go(func() {
			ticker := time.NewTicker(30 * time.Second)
			defer ticker.Stop()
			for {
				s, message := readWSL(ctx, helper, args)
				if ctx.Err() != nil {
					return
				}
				mygo.RunOnMain(func() {
					if ctx.Err() == nil {
						show(s, message)
					}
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
