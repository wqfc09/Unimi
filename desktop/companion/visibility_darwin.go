package main

/*
#cgo CFLAGS: -x objective-c
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>

// macOS 27 的自动策略可能隐藏菜单项图标。只设置当前应用带图标的菜单项。
static void showMenuIcons(void) {
#if __MAC_OS_X_VERSION_MAX_ALLOWED >= 270000
    if (@available(macOS 27.0, *)) {
        [NSNotificationCenter.defaultCenter
            addObserverForName:NSMenuDidBeginTrackingNotification object:nil queue:nil
            usingBlock:^(NSNotification *note) {
                NSMenu *menu = note.object;
                for (NSMenuItem *item in menu.itemArray) {
                    if (item.image) item.preferredImageVisibility = NSMenuItemImageVisibilityVisible;
                }
            }];
    }
#endif
}
*/
import "C"

import "github.com/egoist/mygo"

func init() {
	mygo.App.WhenReady(func() { C.showMenuIcons() })
}
