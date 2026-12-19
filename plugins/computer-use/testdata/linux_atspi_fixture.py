#!/usr/bin/env python3

import gi

gi.require_version("Gtk", "3.0")
from gi.repository import Gtk


window = Gtk.Window(title="Unimi AT-SPI test fixture")
window.set_default_size(420, 120)
box = Gtk.Box(orientation=Gtk.Orientation.VERTICAL, spacing=8)
box.set_border_width(12)
window.add(box)

entry = Gtk.Entry()
entry.set_text("before")
entry.get_accessible().set_name("Computer Use fixture entry")
box.pack_start(entry, False, False, 0)

button = Gtk.Button(label="Computer Use fixture button")
button.connect("clicked", lambda _button: entry.set_text("clicked"))
box.pack_start(button, False, False, 0)

window.connect("destroy", Gtk.main_quit)
window.show_all()
Gtk.main()
