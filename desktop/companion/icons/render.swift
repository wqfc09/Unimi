// 从 desktop/companion 运行 swift icons/render.swift，更新随程序内嵌的图标。
import AppKit

let paths = [
    "tray": ##"<path fill="black" fill-rule="evenodd" d="M7 1H17Q23 1 23 7V17Q23 23 17 23H7Q1 23 1 17V7Q1 1 7 1 M5.6 7.4a1.4 1.4 0 0 1 2.8 0v5a3.6 3.6 0 0 0 7.2 0v-5a1.4 1.4 0 0 1 2.8 0v5a6.4 6.4 0 0 1-12.8 0Z"/>"##,
    "online": ##"<circle cx="12" cy="12" r="10" fill="#19AD75"/><path stroke="white" stroke-width="2.4" d="m7.3 12 3.1 3.2 6.5-6.6"/>"##,
    "offline": ##"<circle cx="12" cy="12" r="8.5" stroke-width="2.5" stroke="#92949E"/><path stroke-width="2.5" stroke="#92949E" d="M9 12h6"/>"##,
    "warning": ##"<path fill="#E58B24" d="M9.9 3.5Q12 0 14.1 3.5L23 19Q24 22 20.5 22h-17Q0 22 1 19Z"/><path stroke="white" stroke-width="2.4" d="M12 9v5m0 3.8v.1"/>"##,
    "plain": ##"<path fill="#268BE5" d="M1 6Q1 3 4 3h5l3 3h8q3 0 3 3v9q0 3-3 3H4q-3 0-3-3Z"/><path stroke="#D5F1FF" stroke-width="2" d="M4 9h16"/><rect fill="#50B7FB" x="1" y="9.5" width="22" height="11.5" rx="3"/>"##,
    "git": ##"<rect x="1" y="1" width="22" height="22" rx="6" fill="#8960DE"/><g stroke="white" stroke-width="1.9"><circle cx="8" cy="6.8" r="1.8"/><circle cx="8" cy="17.4" r="1.8"/><circle cx="16.2" cy="7.8" r="1.8"/><path d="M8 8.6v7m.2-1c2-3 8-1 8-5"/></g>"##,
    "hybrid": ##"<path fill="#168887" d="m1 17 11-5.6L23 17l-11 5.6Z"/><path fill="#24B2AE" stroke="white" d="m1 12 11-5.6L23 12l-11 5.6Z"/><path fill="#43D6C2" stroke="white" d="m1 7 11-5.6L23 7l-11 5.6Z"/>"##,
    "refresh": ##"<path stroke="black" stroke-width="2.1" d="M20 9a8.4 8.4 0 1 0-.3 7M20 3.5V9h-5.5"/>"##,
    "power": ##"<path stroke="black" stroke-width="2.1" d="M12 2v9M6.8 5.4a8.4 8.4 0 1 0 10.4 0"/>"##,
    "device": ##"<path stroke="black" stroke-width="2" d="M9 21h6m-3-4v4"/><rect x="2" y="4" width="20" height="13" rx="2.5" stroke="black" stroke-width="2"/>"##,
    "more": ##"<circle cx="5" cy="12" r="2" fill="black"/><circle cx="12" cy="12" r="2" fill="black"/><circle cx="19" cy="12" r="2" fill="black"/>"##
]
for (name, path) in paths {
    let size = name == "tray" ? 32 : 64
    let svg = #"<svg xmlns="http://www.w3.org/2000/svg" width="\#(size)" height="\#(size)" viewBox="0 0 24 24" fill="none" stroke-linecap="round" stroke-linejoin="round">\#(path)</svg>"#
    let image = NSImage(data: Data(svg.utf8))!
    let bitmap = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: size, pixelsHigh: size,
        bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
        colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
    NSGraphicsContext.saveGraphicsState()
    NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: bitmap)
    image.draw(in: NSRect(origin: .zero, size: image.size))
    NSGraphicsContext.restoreGraphicsState()
    try bitmap.representation(using: .png, properties: [:])!.write(to: URL(fileURLWithPath: "icons/\(name).png"))
}
