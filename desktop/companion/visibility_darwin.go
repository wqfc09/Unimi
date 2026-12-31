package main

import (
	"github.com/ebitengine/purego/objc"
	"github.com/egoist/mygo"
)

// macOS 27 的自动策略可能隐藏菜单图标。直接通过 Objective-C 运行时调用，
// 交叉编译无需 Apple SDK；早期系统继续使用默认显示方式。
func init() {
	mygo.App.WhenReady(func() {
		sel := objc.RegisterName
		visible := sel("setPreferredImageVisibility:")
		if !objc.Send[bool](objc.ID(objc.GetClass("NSMenuItem")), sel("instancesRespondToSelector:"), visible) {
			return
		}
		center := objc.ID(objc.GetClass("NSNotificationCenter")).Send(sel("defaultCenter"))
		name := objc.ID(objc.GetClass("NSString")).Send(sel("stringWithUTF8String:"), "NSMenuDidBeginTrackingNotification")
		block := objc.NewBlock(func(_ objc.Block, notification objc.ID) {
			items := notification.Send(sel("object")).Send(sel("itemArray"))
			count := items.Send(sel("count"))
			for i := objc.ID(0); i < count; i++ {
				item := items.Send(sel("objectAtIndex:"), i)
				if item.Send(sel("image")) != 0 {
					item.Send(visible, 1)
				}
			}
		})
		defer block.Release()
		observer := center.Send(sel("addObserverForName:object:queue:usingBlock:"), name, objc.ID(0), objc.ID(0), block)
		mygo.App.OnWillQuit(func(*mygo.QuitEvent) { center.Send(sel("removeObserver:"), observer) })
	})
}
