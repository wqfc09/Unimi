module github.com/wqfc09/unimi/plugins

go 1.26.2

require github.com/wqfc09/unimi/core v0.0.0

require golang.org/x/sys v0.36.0

require github.com/godbus/dbus/v5 v5.2.4

require (
	github.com/oklog/ulid/v2 v2.1.2 // indirect
)

replace github.com/wqfc09/unimi/core => ../core
