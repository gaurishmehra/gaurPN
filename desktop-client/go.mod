module gaur-share

go 1.27.1

require (
	github.com/godbus/dbus/v5 v5.2.4
	github.com/gorilla/websocket v1.5.3
	golang.org/x/crypto v0.58.0
	golang.org/x/term v0.47.0
	relaylink v0.0.0
)

require (
	github.com/Jigsaw-Code/outline-sdk v0.0.7 // indirect
	github.com/shadowsocks/go-shadowsocks2 v0.1.5 // indirect
	golang.org/x/sys v0.49.0 // indirect
)

replace relaylink => ../go/relaylink
