module github.com/jughodorf/beamwg-vpn

go 1.26.2

require (
	fyne.io/systray v1.12.2
	github.com/Microsoft/go-winio v0.6.2
	github.com/amnezia-vpn/amneziawg-go v0.2.19
	github.com/huin/goupnp v1.3.0
	github.com/jackpal/gateway v1.2.0
	github.com/jackpal/go-nat-pmp v1.1.0
	github.com/jchv/go-webview2 v0.0.0-20260205173254-56598839c808
	github.com/skip2/go-qrcode v0.0.0-20200617195104-da1b6568686e
	golang.org/x/crypto v0.57.0
	golang.org/x/image v0.46.0
	golang.org/x/sys v0.48.0
	golang.zx2c4.com/wintun v0.0.0-20230126152724-0fa3db229ce2
	golang.zx2c4.com/wireguard/windows v1.1.1
)

require (
	github.com/godbus/dbus/v5 v5.1.0 // indirect
	github.com/jchv/go-winloader v0.0.0-20250406163304-c1995be93bd1 // indirect
	golang.org/x/net v0.58.0 // indirect
	golang.org/x/sync v0.23.0 // indirect
	golang.org/x/text v0.42.0 // indirect
)

// The v1.0.x tags of amneziawg-go are an older code line that keeps the
// obfuscation parameters in package-level variables, which breaks running
// several networks (devices) in one process. Stay on the maintained v0.2.x.
exclude (
	github.com/amnezia-vpn/amneziawg-go v1.0.0
	github.com/amnezia-vpn/amneziawg-go v1.0.1
	github.com/amnezia-vpn/amneziawg-go v1.0.3
	github.com/amnezia-vpn/amneziawg-go v1.0.4
)
