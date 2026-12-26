// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"image/png"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	clientsync "github.com/hanfour/bamboo/clients/cli/internal/sync"
	"github.com/hanfour/bamboo/clients/core/rfb"
	"github.com/hanfour/bamboo/clients/core/screen"
	"github.com/spf13/cobra"
)

// screenPasswordEnv carries the screen password, so it does not show
// in the process list the way a flag would.
const screenPasswordEnv = "BAMBOO_SCREEN_PASSWORD"

var (
	flagUpScreen         bool
	flagUpScreenDisplay  string
	flagUpScreenXauth    string
	flagUpScreenViewOnly bool
	flagUpScreenPassFile string
	flagUpScreensListen  string
	flagUpScreenFiles    string
	flagScreenFiles      string
	flagUpScreenAudio    string
	flagScreenAudio      string

	flagScreenListen   string
	flagScreenWeb      string
	flagScreenDisplay  string
	flagScreenMonitor  string
	flagScreenXauth    string
	flagScreenViewOnly bool
	flagScreenPassFile string
	flagScreenUser     string
	flagScreenOut      string
	flagScreensURL     string
	flagScreensNoOpen  bool
)

var screenCmd = &cobra.Command{
	Use:   "screen",
	Short: "Share this device's screen, or capture another device's",
}

var screenServeCmd = &cobra.Command{
	Use:   "serve",
	Short: "Share a screen without joining a mesh",
	Long: `Share a desktop on the given addresses: --listen speaks VNC (RFB 3.8)
and --web serves the browser viewer. Use it to try screen sharing, or
on a network you already trust. On a mesh, "bamboo up --screen" does
the same and admits mesh devices only.

--display names an X11 display such as ":0". Left empty, the running
desktop session is found automatically. "--display test" shares a
generated test picture instead, which needs no desktop at all.

An address that is not a loopback address needs a password: set
` + screenPasswordEnv + ` or --password-file.`,
	Args: cobra.NoArgs,
	RunE: runScreenServe,
}

var screenCaptureCmd = &cobra.Command{
	Use:   "capture <device[:port]>",
	Short: "Save a picture of a device's screen as PNG",
	Long: `Connect to a shared screen, take one full picture, and write it as
PNG to --output ("-" for standard output). The device is a mesh
address or name; the port defaults to 5900.`,
	Args: cobra.ExactArgs(1),
	RunE: runScreenCapture,
}

var screensCmd = &cobra.Command{
	Use:   "screens [device]",
	Short: "Open the screens of your devices in the browser",
	Long: `Open the viewer that "bamboo up" serves on this computer. It lists
the devices on your mesh that share a screen: Linux devices running
"bamboo up --screen", Macs with Screen Sharing turned on, and anything
else that runs a VNC server. With a device name or address, that
screen is opened directly.`,
	Args: cobra.MaximumNArgs(1),
	RunE: runScreens,
}

func init() {
	upCmd.Flags().BoolVar(&flagUpScreen, "screen", false, "share this device's desktop with mesh peers (VNC on port 5900, browser viewer on port 54111)")
	upCmd.Flags().StringVar(&flagUpScreenDisplay, "screen-display", "", `display to share: an X11 display such as ":1", "wayland" or "wayland:<socket>" (default: the running desktop session)`)
	upCmd.Flags().StringVar(&flagScreenMonitor, "screen-monitor", "", `with --screen, share one monitor: its number from 1, its name, or "primary" (default: the whole desktop)`)
	upCmd.Flags().StringVar(&flagUpScreenXauth, "screen-xauthority", "", "Xauthority file for --screen-display (default: found from the session)")
	upCmd.Flags().BoolVar(&flagUpScreenViewOnly, "screen-view-only", false, "let peers watch the screen but not control it")
	upCmd.Flags().StringVar(&flagUpScreenPassFile, "screen-password-file", "", "file holding a password viewers must give (or set "+screenPasswordEnv+")")
	upCmd.Flags().StringVar(&flagUpScreenFiles, "screen-files", "", `folder peers send files to and fetch files from (default: the desktop user's Downloads; "off" to refuse)`)
	upCmd.Flags().StringVar(&flagUpScreenAudio, "screen-audio", "on", `send the desktop's sound to browser viewers ("off" to disable; needs parec)`)
	upCmd.Flags().StringVar(&flagUpScreensListen, "screens-listen", net.JoinHostPort("127.0.0.1", strconv.Itoa(screen.WebPort)), `loopback address of the local viewer ("off" to disable)`)

	screenServeCmd.Flags().StringVar(&flagScreenListen, "listen", net.JoinHostPort("127.0.0.1", strconv.Itoa(screen.RFBPort)), `address for VNC clients ("off" to disable)`)
	screenServeCmd.Flags().StringVar(&flagScreenWeb, "web", net.JoinHostPort("127.0.0.1", strconv.Itoa(screen.WebPort)), `address for the browser viewer ("off" to disable)`)
	screenServeCmd.Flags().StringVar(&flagScreenDisplay, "display", "", `display to share: an X11 display such as ":1", "wayland", "wayland:<socket>", or "test" for a test picture`)
	screenServeCmd.Flags().StringVar(&flagScreenXauth, "xauthority", "", "Xauthority file for --display")
	screenServeCmd.Flags().StringVar(&flagScreenMonitor, "monitor", "", `share one monitor: its number from 1, its name, or "primary" (default: the whole desktop)`)
	screenServeCmd.Flags().BoolVar(&flagScreenViewOnly, "view-only", false, "let viewers watch but not control")
	screenServeCmd.Flags().StringVar(&flagScreenFiles, "files", "", `folder viewers send files to and fetch files from (default: the desktop user's Downloads; "off" to refuse)`)
	screenServeCmd.Flags().StringVar(&flagScreenAudio, "audio", "on", `send the desktop's sound to browser viewers ("off" to disable; needs parec)`)
	screenServeCmd.Flags().StringVar(&flagScreenPassFile, "password-file", "", "file holding the password viewers must give")

	screenCaptureCmd.Flags().StringVarP(&flagScreenOut, "output", "o", "screen.png", `PNG file to write, or "-"`)
	screenCaptureCmd.Flags().StringVar(&flagScreenUser, "user", "", "user name, for a Mac")
	screenCaptureCmd.Flags().StringVar(&flagScreenPassFile, "password-file", "", "file holding the screen's password")

	screensCmd.Flags().StringVar(&flagScreensURL, "url", "http://"+net.JoinHostPort("127.0.0.1", strconv.Itoa(screen.WebPort)), "address of the local viewer")
	screensCmd.Flags().BoolVar(&flagScreensNoOpen, "no-open", false, "print the address instead of opening a browser")

	screenCmd.AddCommand(screenServeCmd, screenCaptureCmd)
	rootCmd.AddCommand(screenCmd, screensCmd)
}

// screenPassword reads the password from file, or from the
// environment when no file is named.
func screenPassword(file string) (string, error) {
	if file == "" {
		return os.Getenv(screenPasswordEnv), nil
	}
	raw, err := os.ReadFile(file) //nolint:gosec // the operator names the file
	if err != nil {
		return "", fmt.Errorf("screen password: %w", err)
	}
	pw := strings.TrimRight(string(raw), "\r\n")
	if pw == "" {
		return "", fmt.Errorf("screen password: %s is empty", file)
	}
	return pw, nil
}

// openScreenBackend opens the display to share. "test" is a generated
// picture that moves, for trying the viewer without a desktop.
func openScreenBackend(display, xauthority string) (screen.Backend, error) {
	if display == "test" {
		s := screen.NewSynthetic(1280, 800)
		s.Animate(50 * time.Millisecond)
		return s, nil
	}
	b, err := screen.OpenDisplay(display, xauthority)
	if err != nil || flagScreenMonitor == "" {
		return b, err
	}
	one, err := screen.OneMonitor(b, flagScreenMonitor)
	if err != nil {
		_ = b.Close()
		return nil, err
	}
	return one, nil
}

// peerAddr returns a peer's mesh address without a prefix length.
func peerAddr(ip string) (netip.Addr, bool) {
	if i := strings.IndexByte(ip, '/'); i >= 0 {
		ip = ip[:i]
	}
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	return a.Unmap(), err == nil
}

// meshAllow admits the addresses of the peers the controller lists
// right now, so a device that leaves the mesh loses access with it.
func meshAllow(cache *clientsync.PeerCache) func(netip.Addr) (string, bool) {
	return func(addr netip.Addr) (string, bool) {
		_, peers := cache.Snapshot()
		for _, p := range peers {
			if a, ok := peerAddr(p.GetIp()); ok && a == addr {
				name := p.GetHostname()
				if name == "" {
					name = addr.String()
				}
				return name, true
			}
		}
		return "", false
	}
}

func meshPeers(cache *clientsync.PeerCache) func() []screen.Peer {
	return func() []screen.Peer {
		_, peers := cache.Snapshot()
		out := make([]screen.Peer, 0, len(peers))
		for _, p := range peers {
			a, ok := peerAddr(p.GetIp())
			if !ok {
				continue
			}
			out = append(out, screen.Peer{ID: p.GetId(), Name: p.GetHostname(), IP: a.String(), OS: p.GetOs()})
		}
		return out
	}
}

// meshScreenLive is true while this device serves its desktop on the
// mesh: --screen was given and a desktop session is open.
var meshScreenLive atomic.Bool

// screenSharingNow is what the heartbeat reports.
func screenSharingNow() *bool {
	live := meshScreenLive.Load()
	return &live
}

// startMeshScreen shares the desktop on the mesh address for as long
// as ctx lives. The desktop may not exist yet (a service starts
// before anyone logs in) and may go away (logout), so the display is
// opened in a loop. Failures are logged and never take the tunnel
// down.
func startMeshScreen(ctx context.Context, meshIP, name string, cache *clientsync.PeerCache) {
	if !flagUpScreen {
		return
	}
	addr, ok := peerAddr(meshIP)
	if !ok {
		slog.Warn("screen sharing", "err", fmt.Sprintf("mesh ip %q", meshIP))
		return
	}
	password, err := screenPassword(flagUpScreenPassFile)
	if err != nil {
		slog.Warn("screen sharing", "err", err)
		return
	}
	go func() {
		// The loop is: waiting for a desktop → serving → (it ended)
		// → waiting again. "Serving" starts when the ports are bound,
		// not when the display opened: with a port taken by another
		// program the device used to tell the controller it was
		// sharing while nothing listened.
		waiting := false
		retry := screenRetryFirst
		lastErr := ""
		for ctx.Err() == nil {
			backend, err := openScreenBackend(flagUpScreenDisplay, flagUpScreenXauth)
			if err != nil {
				if !waiting {
					slog.Info("screen sharing is waiting for a desktop session", "reason", err.Error())
					waiting = true
				}
				sleepCtx(ctx, 5*time.Second)
				continue
			}
			waiting = false
			started := time.Now()
			err = shareScreen(ctx, backend, shareConfig{
				live:     func() { meshScreenLive.Store(true) },
				name:     name,
				password: password,
				viewOnly: flagUpScreenViewOnly,
				rfbAddr:  net.JoinHostPort(addr.String(), strconv.Itoa(screen.RFBPort)),
				webAddr:  net.JoinHostPort(addr.String(), strconv.Itoa(screen.WebPort)),
				hosts:    []string{addr.String(), name},
				allow:    meshAllow(cache),
				files:    flagUpScreenFiles,
				audio:    flagUpScreenAudio,
			})
			meshScreenLive.Store(false)
			retry = nextScreenRetry(retry, time.Since(started))
			if err != nil && ctx.Err() == nil {
				// The same failure every few seconds is said once.
				if msg := err.Error(); msg != lastErr || retry == screenRetryFirst {
					slog.Warn("screen sharing stopped; retrying", "err", err, "in", retry)
					lastErr = msg
				}
			}
			sleepCtx(ctx, retry)
		}
	}()
}

const (
	screenRetryFirst = 2 * time.Second
	screenRetryMax   = time.Minute
	// A share that ran this long was working; what ended it is new.
	screenRetrySettled = 30 * time.Second
)

// nextScreenRetry is how long to wait before sharing again, given the
// previous wait and how long the share that just ended had run. A share
// that fails at once (a taken port) is retried ever more slowly; one
// that worked and then ended (a logout) is retried promptly.
func nextScreenRetry(prev, ran time.Duration) time.Duration {
	if ran >= screenRetrySettled {
		return screenRetryFirst
	}
	next := prev * 2
	if next > screenRetryMax {
		return screenRetryMax
	}
	return next
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

type shareConfig struct {
	name     string
	password string
	viewOnly bool
	rfbAddr  string // "" disables
	webAddr  string // "" disables
	hosts    []string
	files    string // folder for received files; "" picks one, "off" refuses
	audio    string // "off" sends no sound
	allow    func(netip.Addr) (string, bool)
	// live is called once every address asked for is listening.
	live func()
}

// shareScreen serves one backend until it fails or ctx ends, and
// closes the backend.
func shareScreen(ctx context.Context, backend screen.Backend, cfg shareConfig) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	host := screen.NewHost(backend, screen.HostConfig{Name: cfg.name, Password: cfg.password, ViewOnly: cfg.viewOnly})
	errc := make(chan error, 3)
	if cfg.rfbAddr != "" {
		ln, err := net.Listen("tcp", cfg.rfbAddr)
		if err != nil {
			_ = backend.Close()
			return err
		}
		slog.Info("screen shared", "vnc", ln.Addr().String(), "viewOnly", cfg.viewOnly, "password", cfg.password != "")
		go func() { errc <- screen.ServeRFB(ctx, ln, host, cfg.allow) }()
	}
	if cfg.webAddr != "" {
		ln, err := net.Listen("tcp", cfg.webAddr)
		if err != nil {
			cancel()
			_ = backend.Close()
			return err
		}
		slog.Info("screen shared", "web", "http://"+ln.Addr().String())
		dir, owner := filesFolder(backend, cfg.files)
		audio := audioSource(backend, cfg.audio)
		if audio != nil {
			defer audio.Close()
		}
		gw := screen.NewGateway(screen.GatewayConfig{
			Host: host, Password: cfg.password, Allow: cfg.allow, Hosts: cfg.hosts, Name: cfg.name,
			Files: dir, FilesOwner: owner, Audio: audio,
		})
		if dir != "" {
			slog.Info("screen accepts files", "folder", dir)
		}
		go func() { errc <- gw.Serve(ctx, ln) }()
	}
	go func() { errc <- host.Run(ctx) }()
	if cfg.live != nil {
		cfg.live()
	}
	err := <-errc
	cancel()
	return err
}

var noAudioLogged sync.Once

// audioSource returns the sound of the backend's desktop for browser
// viewers, or nil when it is turned off or cannot be captured. The
// capture command runs as the desktop's user, whose sound server a
// root service cannot reach by itself.
func audioSource(backend screen.Backend, flag string) *screen.AudioSource {
	if flag == "off" {
		return nil
	}
	if !screen.AudioAvailable(nil) {
		noAudioLogged.Do(func() {
			slog.Info("screen sound is off: parec is not installed (package pulseaudio-utils)")
		})
		return nil
	}
	cfg := screen.AudioConfig{}
	if so, ok := backend.(screen.SessionOwner); ok && os.Geteuid() == 0 {
		if uid, gid, ok := so.Owner(); ok && uid != 0 {
			cfg.Owner = &[2]int{uid, gid}
		}
	}
	return screen.NewAudioSource(cfg)
}

// filesFolder picks where files sent to the screen are saved and who
// owns them: the Downloads folder of the desktop's user. A service
// runs as root, so that user is asked of the backend. With no user
// to give them to, files are refused.
func filesFolder(backend screen.Backend, flag string) (string, *[2]int) {
	if flag == "off" {
		return "", nil
	}
	var owner *[2]int
	home := ""
	if so, ok := backend.(screen.SessionOwner); ok {
		if uid, gid, ok := so.Owner(); ok && uid != os.Geteuid() {
			if u, err := user.LookupId(strconv.Itoa(uid)); err == nil {
				owner, home = &[2]int{uid, gid}, u.HomeDir
			}
		}
	}
	if os.Geteuid() != 0 {
		// Not root: files can only be ours.
		owner = nil
		home, _ = os.UserHomeDir()
	}
	if flag != "" {
		return flag, owner
	}
	if home == "" {
		return "", nil
	}
	return filepath.Join(home, "Downloads"), owner
}

// startLocalScreens serves the viewer for this computer's own user
// on a loopback address.
func startLocalScreens(ctx context.Context, name string, cache *clientsync.PeerCache) {
	addr := flagUpScreensListen
	if addr == "" || addr == "off" {
		return
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || !ap.Addr().IsLoopback() {
		slog.Warn("local screens viewer", "err", fmt.Sprintf("--screens-listen %q is not a loopback address", addr))
		return
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Warn("local screens viewer", "addr", addr, "err", err)
		return
	}
	slog.Info("screens viewer ready", "url", "http://"+ln.Addr().String())
	gw := screen.NewGateway(screen.GatewayConfig{Peers: meshPeers(cache), Name: name})
	go func() {
		if err := gw.Serve(ctx, ln); err != nil && ctx.Err() == nil {
			slog.Warn("local screens viewer ended", "err", err)
		}
	}()
}

func offAddr(s string) string {
	if s == "off" {
		return ""
	}
	return s
}

func isLoopbackListen(addr string) bool {
	if addr == "" {
		return true
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func runScreenServe(cmd *cobra.Command, _ []string) error {
	password, err := screenPassword(flagScreenPassFile)
	if err != nil {
		return err
	}
	rfbAddr, webAddr := offAddr(flagScreenListen), offAddr(flagScreenWeb)
	if rfbAddr == "" && webAddr == "" {
		return errors.New("both --listen and --web are off; nothing to serve")
	}
	cfg := shareConfig{password: password, viewOnly: flagScreenViewOnly, rfbAddr: rfbAddr, webAddr: webAddr, files: flagScreenFiles, audio: flagScreenAudio}
	cfg.name, _ = os.Hostname()
	if !isLoopbackListen(rfbAddr) || !isLoopbackListen(webAddr) {
		if password == "" {
			return fmt.Errorf("sharing beyond this computer needs a password: set %s or --password-file", screenPasswordEnv)
		}
		cfg.allow = func(a netip.Addr) (string, bool) { return a.String(), true }
		if host, _, err := net.SplitHostPort(webAddr); err == nil && host != "" {
			cfg.hosts = append(cfg.hosts, host)
		}
		cfg.hosts = append(cfg.hosts, cfg.name)
	}
	backend, err := openScreenBackend(flagScreenDisplay, flagScreenXauth)
	if err != nil {
		return err
	}
	return shareScreen(cmd.Context(), backend, cfg)
}

func runScreenCapture(cmd *cobra.Command, args []string) error {
	target := args[0]
	if _, _, err := net.SplitHostPort(target); err != nil {
		target = net.JoinHostPort(strings.Trim(target, "[]"), strconv.Itoa(screen.RFBPort))
	}
	password, err := screenPassword(flagScreenPassFile)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", target)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	var cred *rfb.Credentials
	if password != "" || flagScreenUser != "" {
		cred = &rfb.Credentials{Username: flagScreenUser, Password: password}
	}
	c, err := rfb.NewClient(conn, cred)
	if err != nil {
		var ae *rfb.AuthError
		if errors.As(err, &ae) {
			return fmt.Errorf("%s asks for a login: set %s or --password-file (and --user for a Mac): %w", target, screenPasswordEnv, err)
		}
		return err
	}
	if err := c.SetEncodings(-1, rfb.EncTight, rfb.EncZRLE, rfb.EncRaw); err != nil {
		return err
	}
	img, err := c.Capture()
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	if flagScreenOut != "-" {
		f, err := os.OpenFile(flagScreenOut, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // the operator names the file
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		out = f
	}
	if err := png.Encode(out, img); err != nil {
		return err
	}
	if flagScreenOut != "-" {
		b := img.Bounds()
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "wrote %s (%d×%d)\n", flagScreenOut, b.Dx(), b.Dy())
	}
	return nil
}

func runScreens(cmd *cobra.Command, args []string) error {
	base, err := url.Parse(flagScreensURL)
	if err != nil || base.Host == "" {
		return fmt.Errorf("--url %q is not an address", flagScreensURL)
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("api/info").String(), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("the viewer is not running at %s; start the tunnel with \"bamboo up\" first", flagScreensURL)
	}
	_ = resp.Body.Close()
	if len(args) == 1 {
		base.Fragment = "peer=" + url.QueryEscape(args[0])
	}
	target := base.String()
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), target)
	if flagScreensNoOpen {
		return nil
	}
	if err := openBrowser(cmd.Context(), target); err != nil {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "open that address in a browser")
	}
	return nil
}

func openBrowser(ctx context.Context, target string) error {
	var name string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		name = "open"
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler"}
	default:
		name = "xdg-open"
	}
	return exec.CommandContext(ctx, name, append(args, target)...).Start() //nolint:gosec // fixed opener, URL built above
}
