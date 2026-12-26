// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanfour/bamboo/clients/cli/internal/state"
	clientsync "github.com/hanfour/bamboo/clients/cli/internal/sync"
	"github.com/hanfour/bamboo/clients/core/client"
	"github.com/hanfour/bamboo/clients/core/device"
	"github.com/hanfour/bamboo/clients/core/nat64egress"
	"github.com/hanfour/bamboo/clients/core/relay"
	"github.com/hanfour/bamboo/clients/core/stun"
	"github.com/hanfour/bamboo/clients/core/wg"
	bamboov1 "github.com/hanfour/bamboo/proto/gen/go/bamboo/v1"
	"github.com/spf13/cobra"
)

// relaySession bundles the live-relay state mutated by the §4 P2
// stage 4b-2 mid-session swap. The swap path needs to atomically
// replace the client + proxy map AND restart the relay-fallback
// goroutine with the new map (RunRelayFallback captures its
// PeerRelayMap by value at start — without a restart it would
// keep dialing the dead listener ports of the previous relay
// after a swap).
//
// All fields read+write under mu. Held briefly only during swap +
// at process exit; the hot path (RunRelayFallback iteration) does
// not lock — it reads its own immutable map handed in at start,
// and the swap path passes a fresh map to its replacement
// goroutine.
type relaySession struct {
	mu             sync.Mutex
	client         *relay.Client
	url            string
	fallbackCancel context.CancelFunc
}

var flagUpSessionExec bool

func init() {
	upCmd.Flags().BoolVar(&flagUpSessionExec, "session-exec", false, "let mesh peers run commands on this device; file transfer and messages listen either way")
}

var upCmd = &cobra.Command{
	Use:   "up",
	Short: "Register with the controller and bring up the WireGuard tunnel",
	Long: `Register with the controller, generate (or reuse) a stable Curve25519
key pair, build the WireGuard configuration, and bring up the local
interface. The command runs in the foreground until interrupted with
Ctrl-C, at which point the interface is removed.

While the tunnel is up, this device also listens for session requests
on its mesh IP at port 54110. The allowlist is the controller's peer
set, and it follows peer join and leave. File transfer and messages
are accepted from those peers. Commands run only with --session-exec.

With --screen this device's desktop is shared with those same peers: as
VNC on the mesh IP at port 5900 and as a browser viewer at port 54111.
"bamboo screens" opens the screens of your other devices.`,
	RunE: runUp,
}

func runUp(cmd *cobra.Command, _ []string) error {
	// Validate --advertise-routes before any network work — a typo
	// in a CIDR should fail with a clear local error, not after the
	// controller round trip rejects it.
	if err := validateAdvertisedRoutes(flagAdvertiseRoutes); err != nil {
		return err
	}

	priv, err := state.LoadOrCreatePrivateKey()
	if err != nil {
		return fmt.Errorf("load private key: %w", err)
	}
	slog.Info("identity loaded", "pubkey", priv.PublicKey().Base64())

	ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Second)
	defer cancel()

	var dialOpts []client.Option
	if activeTarget.tls {
		dialOpts = append(dialOpts, client.WithTLS())
	}
	cli, err := client.Dial(ctx, activeTarget.grpcAddr, dialOpts...)
	if err != nil {
		return fmt.Errorf("dial controller: %w", err)
	}
	defer func() { _ = cli.Close() }()

	// Decide the WireGuard listen port BEFORE STUN discovery so the
	// STUN binding socket and the eventual WG socket share the same
	// 5-tuple. NATs allocate external mappings keyed on the internal
	// (src_ip, src_port); using two different internal source ports
	// for STUN and WG produces an advertised endpoint that other
	// peers can't actually dial. See Finding #4 in
	// docs/development/project-understanding-2026-05-13.md.
	//
	// pickFreeUDPPort briefly binds + closes a UDP socket to learn a
	// free ephemeral port. There is a small race window between the
	// bind/close pair and WireGuard taking the same port, but in
	// practice nothing else opens UDP on this host between those
	// microseconds, and WG's Apply will return a clear error if it
	// loses the race rather than silently mis-binding.
	wgPort := flagWGListenPort
	if wgPort == 0 {
		wgPort, err = pickFreeUDPPort()
		if err != nil {
			return fmt.Errorf("pick wg listen port: %w", err)
		}
	}
	slog.Info("wireguard listen port chosen", "port", wgPort)

	// session holds the controller-issued peer-bound bearer for the
	// CLI process lifetime. Populated on every Register; consumed by
	// the relay-token mint and the authedAdapter that wraps heartbeat
	// / watch outgoing metadata.
	session := &peerSession{}
	if dir, derr := state.Dir(); derr == nil {
		session.loadFrom(filepath.Join(dir, "session.json"))
	}
	resp, err := registerWithController(ctx, priv, session, wgPort)
	if err != nil {
		return err
	}
	slog.Info("registered",
		"peer_id", resp.GetSelf().GetId(),
		"ip", resp.GetSelf().GetIp(),
		"peers_in_set", len(resp.GetPeers()),
	)

	// NAT64 egress translator (Phase C2): reconcile once on the initial
	// register, then on every re-register via the RunWatchPeers hook
	// below. On a non-egress box the controller sends active=false and
	// this is a no-op.
	v4Pool, err := netip.ParsePrefix(flagNAT64V4Pool)
	if err != nil {
		return fmt.Errorf("--nat64-v4-pool: %w", err)
	}
	egress := nat64egress.NewReconciler(nat64egress.New(), v4Pool, flagNAT64WANIface)
	reconcileEgress(egress, resp)

	cfg, err := wg.BuildDeviceConfig(priv, resp)
	if err != nil {
		return fmt.Errorf("build wireguard config: %w", err)
	}
	// Override the kernel-default listen port with the one we picked
	// pre-Register; this is what the STUN-discovered endpoint already
	// names externally, so the NAT mapping will line up.
	cfg.ListenPort = wgPort

	// Optional: open a relay-server session as a *fallback* path.
	// Triggered by BAMBOO_RELAY_URL env var. The relay is opened
	// proactively so per-peer proxy ports exist; the monitor below
	// swaps individual peers from direct to relay when their direct
	// endpoint stops handshaking. Peers with no direct endpoint at
	// all start on relay immediately.
	relayClient, relayProxies, currentRelayURL, err := maybeOpenRelay(cmd.Context(), resp, priv, session, wgPort)
	if err != nil {
		slog.Warn("relay setup failed; continuing without relay", "err", err)
	}
	relaySess := &relaySession{client: relayClient, url: currentRelayURL}
	defer func() {
		// Close whatever client is current at process exit (may
		// have been swapped out by stage 4b-2). No lock — defer
		// runs after every goroutine that could swap has been
		// cancelled via daemonCtx.
		if relaySess.client != nil {
			_ = relaySess.client.Close()
		}
	}()

	dev, err := device.New(device.Options{InterfaceName: flagIface})
	if err != nil {
		if errors.Is(err, device.ErrUnsupported) {
			return fmt.Errorf("bamboo up requires Linux with root; on macOS / iOS use the app under clients/apple/")
		}
		return fmt.Errorf("device: %w", err)
	}
	defer func() {
		if err := dev.Close(); err != nil {
			slog.Warn("device close", "err", err)
		}
	}()

	// The rotator replaces "controller's first endpoint" with the best
	// one for this host (a remote LAN address goes behind the public
	// ones unless we are on that LAN) and steps through the rest while
	// a peer stays silent. Relay
	// fallback still applies on top; see clientsync.CandidateRotator.
	reapply := &deviceReapplier{dev: dev, rotator: clientsync.NewCandidateRotator(wg.InterfacePrefixes, time.Now)}
	transition := &relayTransition{owner: reapply}
	defer func() {
		if err := transition.Close(); err != nil {
			slog.Warn("pending relay close", "err", err)
		}
	}()
	initialOverrides := make(map[string]string)
	for _, p := range cfg.Peers {
		if p.Endpoint == "" {
			initialOverrides[p.PublicKey.Base64()] = relayProxies[p.PublicKey.Base64()]
		}
	}
	reapply.overrides = initialOverrides
	if err := reapply.Apply(cmd.Context(), cfg); err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	slog.Info("tunnel up", "iface", flagIface, "address", cfg.Address.String())

	// Daemon mode: keep the cache in sync with the controller while the
	// process runs. WatchPeers reconnects with backoff if the stream
	// breaks; Heartbeat keeps the controller's "online" status fresh
	// and is the canonical liveness signal for our own peer row.
	cache := clientsync.New(resp.GetSelf(), resp.GetPeers())
	cache.SetPolicyRevision(resp.GetPolicyRevision())
	// WatchPeers carries the peer-session bearer. Heartbeat is REST so
	// the bandwidth counters ride along. A 401 refreshes the bearer
	// once, which recovers a token that expired during an outage when
	// --auth-key is still accepted.
	adapter := newAuthedAdapter(clientsync.AdaptClient(cli.Coordinator), session)
	refresh := func(refreshCtx context.Context) (*bamboov1.RegisterResponse, error) {
		return registerWithController(refreshCtx, priv, session, wgPort)
	}
	heartbeater := newRefreshingHeartbeater(newRESTHeartbeater(session, flagTenant), func(refreshCtx context.Context) error {
		_, err := refresh(refreshCtx)
		return err
	})
	discover := func() []string { return discoverEndpoints(wgPort) }

	// daemonCtx is the parent of every background goroutine
	// (heartbeat, watch, relay-fallback). Declared here — before
	// onRelaysChanged — because the swap handler needs to spawn
	// the replacement fallback goroutine under daemonCtx (so
	// process-exit cancels it too) but uses an intermediate
	// per-launch context (held in relaySess.fallbackCancel) so
	// the swap can cancel just THIS fallback without taking down
	// the whole daemon.
	daemonCtx, daemonCancel := context.WithCancel(cmd.Context())
	defer daemonCancel()
	startMeshSession(daemonCtx, priv, resp.GetSelf().GetIp(), cache)
	startOperateDesk(daemonCtx, cli.Coordinator, session, resp.GetSelf().GetId())
	startMeshScreen(daemonCtx, resp.GetSelf().GetIp(), resp.GetSelf().GetHostname(), cache)
	startLocalScreens(daemonCtx, resp.GetSelf().GetHostname(), cache)

	// onRelaysChanged is the §4 P2 multi-relay stage 4b-2 swap
	// handler. When the controller pushes a fresh eligible-relay
	// list and the picker now prefers a different relay than the
	// one we're on, we:
	//   1. dial the new relay + AddPeer for every cached peer
	//   2. apply the new endpoint map to the WG device (every
	//      relay-routed peer flips to the new proxy port)
	//   3. restart the relay-fallback goroutine with the new map
	//      (RunRelayFallback captures its map by value at start;
	//      without the restart it would dial dead listener ports
	//      on the previous relay forever)
	//   4. close the old relay client (releases its proxy
	//      listeners and the WSS to the old relay)
	//
	// The env-var override is honored — if BAMBOO_RELAY_URL was
	// set at bring-up, the operator pinned this client and we
	// don't second-guess them. regionHint biases the picker
	// toward a same-region relay (§4 P2 stage 5).
	//
	// §4 P2 stage 5.5b: when the user didn't set a local hint,
	// fall back to whatever the controller inferred from our
	// register-time request IP (resp.GetPreferredRegion()).
	// Local hint wins so an operator who explicitly chose
	// "us-west-1" doesn't get overridden by a server table
	// matching a wider CIDR to "us-east-1". Empty on both sides
	// ⇒ pure RTT ranking, same as before stage 5.
	pinned := os.Getenv("BAMBOO_RELAY_URL") != ""
	regionHint := os.Getenv("BAMBOO_REGION_HINT")
	if regionHint == "" {
		regionHint = resp.GetPreferredRegion()
		if regionHint != "" {
			slog.Info("region hint: using controller-inferred", "region", regionHint)
		}
	}
	// wireRelay lets a relay session accept relayed packets from any
	// peer the controller currently lists for this device, including
	// ones that joined after the session was opened.
	wireRelay := func(c *relay.Client) {
		c.SetAdmit(func(key [relay.PubKeyLen]byte) bool {
			want := base64.StdEncoding.EncodeToString(key[:])
			_, peers := cache.Snapshot()
			for _, p := range peers {
				if p.GetWireguardPublicKey() == want {
					return true
				}
			}
			return false
		})
	}
	// switchRelay opens a session at newURL and moves the device onto
	// it. It is how the relay changes after start-up, whatever the
	// reason: the controller prefers another relay, or the connection
	// to the current one was lost and is opened again.
	switchRelay := func(ctx context.Context, newURL string) error {
		// cache.Snapshot returns the controller's current peer set
		// — this is what we register with the new relay, so a peer
		// that joined since bring-up also gets a proxy port on
		// the new relay (and one that left no longer takes one).
		_, cachedPeers := cache.Snapshot()
		var newClient *relay.Client
		var newProxies clientsync.PeerRelayMap
		err := transition.Apply(ctx, func() (io.Closer, map[string]string, error) {
			var err error
			newClient, newProxies, err = openRelayAtURL(daemonCtx, newURL, resp.GetSelf().GetId(), cachedPeers, priv, session, wgPort)
			return newClient, newProxies, err
		})
		if err != nil {
			return err
		}
		// Cancel old fallback, start fresh with new map, close
		// old client, commit new state. Steps in this order so
		// the brief overlap (~ms) has both relays alive rather
		// than neither.
		relaySess.mu.Lock()
		if relaySess.fallbackCancel != nil {
			relaySess.fallbackCancel()
		}
		fallbackCtx, fallbackCancel := context.WithCancel(daemonCtx)
		relaySess.fallbackCancel = fallbackCancel
		oldClient := relaySess.client
		relaySess.client = newClient
		relaySess.url = newURL
		relaySess.mu.Unlock()
		wireRelay(newClient)
		go clientsync.RunRelayFallback(fallbackCtx, dev, reapply.bound(), relayResolver(newClient), time.Now(), stirPeers(cache))
		if oldClient != nil {
			_ = oldClient.Close()
		}
		return nil
	}
	onRelaysChanged := func(handlerCtx context.Context, servers []*bamboov1.RelayServer) {
		if pinned {
			slog.Info("relays_changed: ignoring (BAMBOO_RELAY_URL pinned by operator)")
			return
		}
		picked, err := pickRelay(handlerCtx, servers, regionHint)
		if err != nil {
			slog.Warn("relays_changed: picker found no usable relay", "err", err)
			return
		}
		if picked == nil {
			slog.Info("relays_changed: empty eligible list; would degrade to direct-only on next reconnect")
			return
		}
		newURL := relayWSSURL(picked)
		relaySess.mu.Lock()
		currentURL := relaySess.url
		relaySess.mu.Unlock()
		if newURL == currentURL {
			slog.Info("relays_changed: picker still prefers current relay", "url", newURL)
			return
		}
		slog.Info("relays_changed: swapping relay",
			"current", currentURL, "preferred", newURL, "region", picked.GetRegion())
		if err := switchRelay(handlerCtx, newURL); err != nil {
			slog.Warn("relays_changed: relay transition failed; staying on current", "err", err)
			return
		}
		slog.Info("relays_changed: swap complete", "url", newURL)
	}
	// Bytes reporter aggregates per-peer wg counters into one cumulative
	// pair the controller writes as a connection_events bandwidth_sample
	// row. Failures (stats unavailable, device not yet brought up) yield
	// (0,0) which the controller treats as "no data" and skips the write.
	reportBytes := func() (uint64, uint64) {
		stats, err := dev.Stats()
		if err != nil {
			slog.Debug("wg stats read for bandwidth report failed", "err", err)
			return 0, 0
		}
		return device.SumBytes(stats)
	}

	if relayClient != nil {
		fallbackCtx, fallbackCancel := context.WithCancel(daemonCtx)
		relaySess.mu.Lock()
		relaySess.fallbackCancel = fallbackCancel
		relaySess.mu.Unlock()
		wireRelay(relayClient)
		go clientsync.RunRelayFallback(fallbackCtx, dev, reapply.bound(), relayResolver(relayClient), time.Now(), stirPeers(cache))
	}

	// A relay session does not reconnect by itself. Without this a
	// relay restart left every relayed peer unreachable until the
	// process was restarted, and choosing "the same relay again" was
	// treated as nothing to do.
	go watchRelay(daemonCtx, func() (<-chan struct{}, string) {
		relaySess.mu.Lock()
		defer relaySess.mu.Unlock()
		if relaySess.client == nil {
			return nil, ""
		}
		return relaySess.client.Done(), relaySess.url
	}, switchRelay, sleepCtxOK)

	go clientsync.RunEndpointRotation(daemonCtx, reapply.rotate)
	// Links: how this device reaches each peer right now. The prober
	// runs inside the reporter, so a round trip is measured at most
	// once per heartbeat and only on tunnels in use.
	prober := clientsync.NewLatencyProber(clientsync.ICMPPing)
	reportLinks := func() []clientsync.LinkReport {
		stats, err := dev.Stats()
		if err != nil {
			slog.Debug("wg stats read for link report failed", "err", err)
			return nil
		}
		_, peers := cache.Snapshot()
		addrs := make(map[string]netip.Addr, len(peers))
		for _, p := range peers {
			if a, err := netip.ParseAddr(p.GetIp()); err == nil {
				addrs[p.GetWireguardPublicKey()] = a
			}
		}
		prober.Probe(stats, func(key string) (netip.Addr, bool) { a, ok := addrs[key]; return a, ok })
		return clientsync.BuildLinks(stats, time.Now(), prober.Latency)
	}
	go clientsync.RunHeartbeat(daemonCtx, heartbeater, resp.GetSelf().GetId(), discover, reportBytes, egress.ActiveHealth, reportLinks)
	go clientsync.RunWatchPeers(daemonCtx, adapter, reapply, priv, cache, resp.GetSelf().GetId(), refresh, onRelaysChanged, func(resp *bamboov1.RegisterResponse) { reconcileEgress(egress, resp) })

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	slog.Info("tearing down tunnel")
	return nil
}

// reconcileEgress drives the local NAT64 translator from a register
// response. Failures are logged, never fatal — a peer that can't run a
// translator still functions as a normal mesh member. A legacy
// controller (no nat64 fields) sends active=false + blank prefix, which
// reconciles to Down (a no-op on a non-egress box).
func reconcileEgress(r *nat64egress.Reconciler, resp *bamboov1.RegisterResponse) {
	prefix, _ := netip.ParsePrefix(resp.GetNat64Prefix())
	if err := r.Reconcile(resp.GetNat64EgressActive(), prefix); err != nil {
		slog.Warn("nat64 egress reconcile", "err", err)
	}
}

// registerWithController posts a Register call over REST carrying
// either the pre-auth-key credential (if --auth-key is set) or the
// dev tenant-slug fallback. STUN discovery binds the same UDP port
// WireGuard will listen on so the advertised endpoint is one other
// peers can actually dial through this host's NAT.
//
// We use REST instead of the gRPC Register stub so the response
// carries the peer-session bearer token. Heartbeat / WatchPeers
// remain on gRPC (those don't need the proto regen this token
// addition would require).
//
// On success the session pointer is updated with the new bearer.
// When the controller returns no token (older deployment without
// PR A), session.Token() stays whatever it was, and the slug-only
// fallback path keeps working for relay-token mint.
func registerWithController(ctx context.Context, priv wg.PrivateKey, session *peerSession, wgPort uint16) (*bamboov1.RegisterResponse, error) {
	bearer := ""
	if session != nil && session.live(time.Now()) {
		bearer = session.Token()
	}
	resp, token, exp, err := restRegister(
		ctx,
		flagHostname,
		priv.PublicKey().Base64(),
		runtime.GOOS,
		Version,
		flagAuthKey,
		flagTenant,
		bearer,
		discoverEndpoints(wgPort),
		flagAdvertiseRoutes,
		flagAdvertiseExitNode,
		flagAdvertiseNAT64Egress,
	)
	if err != nil {
		return nil, err
	}
	if token != "" {
		session.set(token, exp)
		slog.Info("peer session token issued", "expires_at", exp.Format(time.RFC3339))
	}
	return resp, nil
}

// stunEndpoints remembers the last STUN result. After WireGuard binds
// the listen port, a later discovery cannot bind that port again.
// Heartbeat and policy refresh keep reporting the last result instead
// of warning on every tick.
var stunEndpoints endpointCache

// endpointCache stores one discovery result. observe is safe for the
// heartbeat goroutine and the register path to call together.
type endpointCache struct {
	mu        sync.Mutex
	last      []string
	heldNoted bool
}

// known reports whether a public endpoint has been learned.
func (c *endpointCache) known() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.last) > 0
}

// observe records a successful discovery. When err is EADDRINUSE, the
// listen port is already taken by the tunnel, so the previous result
// is returned. Any other error drops this sample and leaves the
// previous result stored for the next held-port refresh.
func (c *endpointCache) observe(found []string, err error) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err == nil {
		c.last = append([]string(nil), found...)
		c.heldNoted = false
		return append([]string(nil), c.last...)
	}
	if errors.Is(err, syscall.EADDRINUSE) {
		if !c.heldNoted {
			c.heldNoted = true
			slog.Info("stun refresh skipped; wireguard holds the listen port")
		}
		if len(c.last) == 0 {
			return nil
		}
		return append([]string(nil), c.last...)
	}
	return nil
}

// discoverEndpoints returns the STUN-observed public host:port for
// this peer, or nil if discovery fails and no earlier result exists.
// A failure does not block tunnel bring-up.
//
// The bind uses 0.0.0.0:<wgPort> so the STUN socket and the
// eventual WireGuard socket share the same internal source port.
// Most NAT types map an external port keyed on the internal source
// port — discovering with a different port would yield an endpoint
// other peers can't actually dial. See Finding #4.
//
// The host's own private addresses follow the STUN result, so two
// devices on one network reach each other directly, also where no
// STUN server answers. Peers order what they are given; see
// wg.OrderCandidates.
func discoverEndpoints(wgPort uint16) []string {
	out := discoverPublicEndpoints(wgPort)
	for _, e := range wg.LANEndpoints(wgPort, flagIface) {
		if !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}

// stunServer is the server asked for this host's public address.
// Tests point it at an address that needs no name lookup.
var stunServer = stun.DefaultServer

// stunDiscover asks the server; tests replace it.
var stunDiscover = stun.DiscoverFrom

// stunFirstTries is how often discovery is tried while nothing has been
// learned yet. Start-up is the only moment it can work: once WireGuard
// holds the listen port the question cannot be asked from that port
// again, so one lost packet then used to mean the public endpoint was
// never learned for the life of the process.
var stunFirstTries = 3

// stunFirstWaits is how long each of those tries waits for an answer.
var stunFirstWaits = []time.Duration{500 * time.Millisecond, 700 * time.Millisecond, 800 * time.Millisecond}

func discoverPublicEndpoints(wgPort uint16) []string {
	local := fmt.Sprintf("0.0.0.0:%d", wgPort)
	tries := 1
	if !stunEndpoints.known() {
		tries = stunFirstTries
	}
	var (
		addr netip.AddrPort
		err  error
	)
	for i := 0; i < tries; i++ {
		// Start-up waits for this, so the tries share about two
		// seconds between them instead of taking two each: an answer
		// normally comes within a fraction of a second, and where no
		// server can be reached the tunnel is up four seconds sooner.
		wait := 2 * time.Second
		if tries > 1 {
			wait = stunFirstWaits[min(i, len(stunFirstWaits)-1)]
		}
		addr, err = stunDiscover(local, stunServer, wait)
		if err == nil || errors.Is(err, syscall.EADDRINUSE) {
			break
		}
	}
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return stunEndpoints.observe(nil, err)
		}
		slog.Warn("stun discovery failed; tunnel will rely on peer-initiated handshake",
			"server", stunServer, "wg_port", wgPort, "tries", tries, "err", err)
		return stunEndpoints.observe(nil, err)
	}
	slog.Info("stun discovered endpoint", "endpoint", addr.String(), "wg_port", wgPort)
	return stunEndpoints.observe([]string{addr.String()}, nil)
}

// pickFreeUDPPort opens an ephemeral UDP socket, reads back the port
// the OS assigned, then closes it. The returned port is what the
// caller will hand to STUN (via DiscoverFrom) and to WireGuard (via
// DeviceConfig.ListenPort). The brief close/reopen window is a
// race; in practice nothing else is racing for UDP ports on a host
// running this CLI and WG will fail loudly if it does lose the
// race (rather than silently picking a different port).
func pickFreeUDPPort() (uint16, error) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{Port: 0})
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	port := conn.LocalAddr().(*net.UDPAddr).Port
	if port <= 0 || port > 0xFFFF {
		return 0, fmt.Errorf("invalid picked port %d", port)
	}
	return uint16(port), nil
}

// maybeOpenRelay opens a relay client and pre-registers every peer
// so per-peer proxy ports exist. It does NOT rewrite peer endpoints
// — the caller decides whether to use direct or relay endpoints
// initially. The fallback monitor (RunRelayFallback) is what swaps
// individual peers from direct to relay on handshake failure.
//
// Relay selection (§4 P2 multi-relay stage 2):
//
//  1. BAMBOO_RELAY_URL env var — operator override / explicit pin.
//     Honored as-is when set; no probe, no health filter.
//  2. RegisterResponse.relay_servers — the controller's curated
//     eligible list (stage 1's health reaper already filtered out
//     unhealthy rows). The CLI RTT-probes each in parallel and
//     picks the lowest-latency one.
//  3. Neither available — returns (nil, nil, nil) so tunnel bring-
//     up proceeds without a relay (direct-only mesh).
//
// Returning a nil client is NOT an error; it just means clients
// behind symmetric NAT will fail to handshake with NATed peers.
// maybeOpenRelay returns the live relay client, the per-peer proxy
// map, and the dial URL that was used. The URL is surfaced so the
// §4 P2 stage 4b RelaysChanged handler can compare "what we're on
// now" vs "what the picker would prefer now" without re-deriving
// the chosen URL from the relay.Client (which doesn't store it).
// relayResolver answers the fallback monitor from a live relay session:
// asking for a peer opens its proxy if there is none yet. That is what
// lets a peer that joined after start-up fall back to the relay.
func relayResolver(c *relay.Client) clientsync.RelayResolver {
	return clientsync.RelayResolverFunc(func(publicKey string) (string, bool) {
		key, err := decodePubKey(publicKey)
		if err != nil {
			return "", false
		}
		addr, err := c.AddPeer(key)
		if err != nil {
			slog.Warn("relay proxy for peer", "err", err)
			return "", false
		}
		return addr, true
	})
}

// stirPeers pings peers at their mesh addresses, which sends traffic
// through their tunnels. The fallback monitor uses it to see whether a
// direct path it has just switched to carries anything. Three pings,
// so that one sent just before the other end switched is not the only
// one; it stops as soon as every peer has answered.
func stirPeers(cache *clientsync.PeerCache) clientsync.Stirrer {
	return stirFunc(func(_ context.Context, publicKeys []string) {
		want := make(map[string]bool, len(publicKeys))
		for _, k := range publicKeys {
			want[k] = true
		}
		var targets []netip.Addr
		_, peers := cache.Snapshot()
		for _, p := range peers {
			if !want[p.GetWireguardPublicKey()] {
				continue
			}
			if addr, err := netip.ParseAddr(p.GetIp()); err == nil {
				targets = append(targets, addr)
			}
		}
		for try := 0; try < 3 && len(targets) > 0; try++ {
			answered := clientsync.ICMPPing(targets, 300*time.Millisecond)
			targets = slices.DeleteFunc(targets, func(a netip.Addr) bool { _, ok := answered[a]; return ok })
		}
	})
}

type stirFunc func(ctx context.Context, publicKeys []string)

func (f stirFunc) Stir(ctx context.Context, publicKeys []string) { f(ctx, publicKeys) }

func maybeOpenRelay(ctx context.Context, resp *bamboov1.RegisterResponse, priv wg.PrivateKey, session *peerSession, wgPort uint16) (*relay.Client, clientsync.PeerRelayMap, string, error) {
	relayURL := os.Getenv("BAMBOO_RELAY_URL")
	if relayURL == "" {
		// Fall through to the controller-supplied list. Region
		// preference precedence (§4 P2 stages 5 + 5.5b):
		//   1. BAMBOO_REGION_HINT env (operator pinned per device)
		//   2. resp.PreferredRegion (controller inferred from our
		//      request IP via stage 5.5a's CIDR table)
		//   3. "" (no preference; pure RTT ranking)
		hint := os.Getenv("BAMBOO_REGION_HINT")
		if hint == "" {
			hint = resp.GetPreferredRegion()
		}
		picked, err := pickRelay(ctx, resp.GetRelayServers(), hint)
		if err != nil {
			slog.Warn("relay picker: no usable relay; continuing direct-only", "err", err)
			return nil, nil, "", nil
		}
		if picked == nil {
			// No relays in the response — direct-only mesh.
			return nil, nil, "", nil
		}
		relayURL = relayWSSURL(picked)
		slog.Info("relay picker: chose", "region", picked.GetRegion(), "hostname", picked.GetHostname())
	}

	c, proxies, err := openRelayAtURL(ctx, relayURL, resp.GetSelf().GetId(), resp.GetPeers(), priv, session, wgPort)
	if err != nil {
		return nil, nil, "", err
	}
	slog.Info("relay opened", "url", relayURL, "peers", len(proxies))
	return c, proxies, relayURL, nil
}

// openRelayAtURL is the dial-and-AddPeer-for-each-peer dance,
// extracted so the §4 P2 stage 4b-2 mid-session swap path reuses
// it without duplicating the token-mint + per-peer loop. Caller
// supplies the relay URL (env override OR picker choice) and the
// peer set to register; returns the live client + the peer-pubkey
// → local-proxy-address map ready to feed wg's endpoint overrides.
//
// On any failure the partially-constructed client is closed before
// returning so a half-up relay can't leak listener ports.
func openRelayAtURL(ctx context.Context, relayURL, selfID string, peers []*bamboov1.Peer, priv wg.PrivateKey, session *peerSession, wgPort uint16) (*relay.Client, clientsync.PeerRelayMap, error) {
	token, err := mintRelayToken(ctx, selfID, priv.PublicKey().Base64(), session)
	if err != nil {
		return nil, nil, fmt.Errorf("mint relay token: %w", err)
	}
	selfKey, err := decodePubKey(priv.PublicKey().Base64())
	if err != nil {
		return nil, nil, err
	}
	// Deliver relay-forwarded WG packets to THIS peer's actual WireGuard
	// listen port — not a hardcoded default. wgListenUDP is where the relay
	// client writes inbound bodies; if it doesn't match wg's bind, every
	// forwarded packet lands on a port nothing is listening on and silently
	// drops. (Regression: a literal "127.0.0.1:51820" here meant a CLI peer
	// only ever received relay traffic when its random wg port happened to be
	// 51820 — so a CLI egress↔Apple-peer relay path never completed, while two
	// Apple peers, which pass their real port, worked fine.)
	c, err := relay.Dial(ctx, relayURL, selfKey, token, fmt.Sprintf("127.0.0.1:%d", wgPort))
	if err != nil {
		return nil, nil, fmt.Errorf("relay dial: %w", err)
	}
	proxies := make(clientsync.PeerRelayMap, len(peers))
	for _, p := range peers {
		peerKey, err := decodePubKey(p.GetWireguardPublicKey())
		if err != nil {
			_ = c.Close()
			return nil, nil, fmt.Errorf("peer %s pubkey: %w", p.GetId(), err)
		}
		proxyAddr, err := c.AddPeer(peerKey)
		if err != nil {
			_ = c.Close()
			return nil, nil, fmt.Errorf("relay add peer %s: %w", p.GetId(), err)
		}
		proxies[p.GetWireguardPublicKey()] = proxyAddr
	}
	return c, proxies, nil
}

// mintRelayToken calls the controller's POST /api/v1/relay-token
// endpoint and returns the JWT. Uses the controller HTTP base URL
// from BAMBOO_CONTROLLER_HTTP_URL (default localhost:8081 in dev).
//
// Credential precedence:
//
//  1. Authorization: Bearer <peer-session-token> — the controller-
//     issued peer-bound bearer captured at Register time. This is
//     the path the prod-mode gate follow-up will require.
//  2. X-Tenant-Slug header — legacy dev fallback. Kept so this
//     command still works against an older controller that does not
//     yet issue peer session tokens.
//
// Both headers may be sent simultaneously; the controller resolves
// tenant from the bearer when valid and falls through to the slug
// otherwise.
func mintRelayToken(ctx context.Context, peerID, wgPubKey string, session *peerSession) (string, error) {
	body, _ := json.Marshal(map[string]string{
		"peerId":             peerID,
		"wireguardPublicKey": wgPubKey,
	})
	u, err := url.JoinPath(controllerHTTPBase(), "/api/v1/relay-token")
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := session.Token(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	req.Header.Set("X-Tenant-Slug", flagTenant)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("relay-token http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return "", err
	}
	return out.Token, nil
}

func decodePubKey(b64 string) ([relay.PubKeyLen]byte, error) {
	var out [relay.PubKeyLen]byte
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return out, err
	}
	if len(raw) != relay.PubKeyLen {
		return out, fmt.Errorf("pubkey wrong size: %d", len(raw))
	}
	copy(out[:], raw)
	return out, nil
}
