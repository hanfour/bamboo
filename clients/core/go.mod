module github.com/hanfour/bamboo/clients/core

go 1.26.12

require (
	github.com/hanfour/bamboo/apps/relay v0.0.0-20261103001130-549b92dae28c
	github.com/hanfour/bamboo/proto v0.0.0-00010101000000-000000000000
	github.com/jezek/xgb v1.3.1
	github.com/klauspost/compress v1.21.0
	github.com/vishvananda/netlink v1.3.1
	golang.org/x/crypto v0.62.0
	golang.org/x/sys v0.51.0
	golang.zx2c4.com/wireguard/wgctrl v0.0.0-20241231184526-a9ab2273dd10
	google.golang.org/grpc v1.86.0
	google.golang.org/protobuf v1.36.12
)

require golang.zx2c4.com/wintun v0.0.0-20230126152724-0fa3db229ce2 // indirect

require (
	github.com/coder/websocket v1.8.17
	github.com/google/go-cmp v0.7.0 // indirect
	github.com/josharian/native v1.1.0 // indirect
	github.com/mdlayher/genetlink v1.3.2 // indirect
	github.com/mdlayher/netlink v1.7.2 // indirect
	github.com/mdlayher/socket v0.5.1 // indirect
	github.com/vishvananda/netns v0.0.5 // indirect
	golang.org/x/net v0.65.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/text v0.45.0 // indirect
	golang.zx2c4.com/wireguard v0.0.0-20231211153847-12269c276173
	google.golang.org/genproto/googleapis/rpc v0.0.0-20260921155816-b14227669459 // indirect
)

// In-tree dependency. go.work covers `go build`; this replace lets `go mod
// tidy` resolve the local module without hitting the private GitHub remote.
replace github.com/hanfour/bamboo/proto => ../../proto
