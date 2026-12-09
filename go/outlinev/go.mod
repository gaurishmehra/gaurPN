module outlinev

go 1.18

require (
	github.com/Jigsaw-Code/outline-go-tun2socks v0.0.0-00010101000000-000000000000
	github.com/Jigsaw-Code/outline-sdk v0.0.7
	relaylink v0.0.0
)

require (
	github.com/eycorsican/go-tun2socks v1.16.11 // indirect
	github.com/shadowsocks/go-shadowsocks2 v0.1.5 // indirect
	golang.org/x/crypto v0.14.0 // indirect
	golang.org/x/sys v0.13.0 // indirect
)

// gomobile bind refuses to run unless golang.org/x/mobile is in this module's
// graph, even though nothing here imports it: the tool needs to resolve its
// own runtime against the module being bound. `go mod tidy` cannot see that
// and drops the requirement, which is what broke the AAR build in CI. Keep
// this line; go.sum carries its hashes for the same reason.
require golang.org/x/mobile v0.0.0-20230906132913-2077a3224571 // indirect

// Use the vendored copy in third_party for build reproducibility.
replace github.com/Jigsaw-Code/outline-go-tun2socks => ../../third_party/outline-go-tun2socks

// The VPN-less relay link is shared with desktop-client so the two clients
// cannot drift on the target guard or the cipher wiring.
replace relaylink => ../relaylink
