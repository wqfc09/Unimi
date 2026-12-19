import AppKit

final class Fixture: NSObject, NSApplicationDelegate {
    let field = NSTextField(string: "initial")
    let result = NSTextField(labelWithString: "ready")
    let window = NSWindow(contentRect: NSRect(x: 0, y: 0, width: 320, height: 132),
                          styleMask: [.titled, .closable], backing: .buffered, defer: false)

    func applicationDidFinishLaunching(_ notification: Notification) {
        window.title = "Unimi desktop test"
        window.center()
        field.frame = NSRect(x: 12, y: 94, width: 296, height: 24)
        field.setAccessibilityIdentifier("message")
        result.frame = NSRect(x: 12, y: 12, width: 296, height: 24)
        result.setAccessibilityIdentifier("result")
        let button = NSButton(title: "Apply", target: self, action: #selector(apply))
        button.frame = NSRect(x: 12, y: 49, width: 140, height: 30)
        button.setAccessibilityIdentifier("apply")
        let secure = NSSecureTextField(string: "synthetic-private-text")
        secure.frame = NSRect(x: 165, y: 52, width: 143, height: 24)
        secure.setAccessibilityIdentifier("protected")
        for view in [field, result, button, secure] as [NSView] {
            window.contentView?.addSubview(view)
        }
        window.orderFrontRegardless()
    }

    @objc func apply() { result.stringValue = "Applied: " + field.stringValue }
}

let app = NSApplication.shared
let fixture = Fixture()
app.setActivationPolicy(.accessory)
app.delegate = fixture
app.run()
