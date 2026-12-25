// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// call makes a request with headers and returns the status, the
// response headers and the body.
func call(t *testing.T, method, u string, headers map[string]string) (int, http.Header, string) {
	t.Helper()
	req, err := http.NewRequest(method, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, string(body)
}

func ticketFor(t *testing.T, base, query string, headers map[string]string) (int, string) {
	t.Helper()
	code, _, body := call(t, http.MethodPost, base+"/api/files/ticket?"+query, headers)
	var out fileTicket
	_ = json.Unmarshal([]byte(body), &out)
	return code, out.Ticket
}

// offerDir is a files folder with plain files and things that must
// never be handed out.
func offerDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "secret.txt")
	write := func(path, body string) {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(secret, "outside the folder")
	write(filepath.Join(dir, "report 報告.pdf"), "the report")
	write(filepath.Join(dir, "old.txt"), "older")
	write(filepath.Join(dir, ".hidden"), "dotfile")
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(dir, "old.txt"), old, old)
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(dir, "sub", "inner.txt"), "in a folder")
	if err := os.Symlink(secret, filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestGatewayOffersFiles(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{})
	dir := offerDir(t)
	srv := serveGateway(t, GatewayConfig{Host: r.h, Files: dir, Password: "pw"})
	open := map[string]string{fileHeader: "1", filePasswordHeader: "pw"}

	// The gate.
	if code, _, _ := call(t, http.MethodGet, srv.URL+"/api/files/list", map[string]string{filePasswordHeader: "pw"}); code != http.StatusForbidden {
		t.Errorf("list without the header: %d, want 403", code)
	}
	if code, _, _ := call(t, http.MethodGet, srv.URL+"/api/files/list", map[string]string{fileHeader: "1", filePasswordHeader: "no"}); code != http.StatusUnauthorized {
		t.Errorf("list with a wrong password: %d, want 401", code)
	}
	if code, _ := ticketFor(t, srv.URL, "name=old.txt", map[string]string{fileHeader: "1"}); code != http.StatusUnauthorized {
		t.Errorf("ticket without a password: %d, want 401", code)
	}

	// The list: plain files only, newest first.
	code, _, body := call(t, http.MethodGet, srv.URL+"/api/files/list", open)
	var list fileList
	if err := json.Unmarshal([]byte(body), &list); err != nil || code != http.StatusOK {
		t.Fatalf("list: %d %s", code, body)
	}
	if len(list.Files) != 2 || list.Files[0].Name != "report 報告.pdf" || list.Files[1].Name != "old.txt" || list.Files[0].Bytes != 10 {
		t.Fatalf("list = %+v", list.Files)
	}

	// Nothing but those files gets a ticket.
	for _, name := range []string{"link.txt", ".hidden", "sub", "sub/inner.txt", "../secret.txt", "missing.txt", ""} {
		if code, tk := ticketFor(t, srv.URL, "name="+url.QueryEscape(name), open); code == http.StatusOK || tk != "" {
			t.Errorf("a ticket was given for %q", name)
		}
	}

	// A ticket fetches its file once.
	code, tk := ticketFor(t, srv.URL, "name="+url.QueryEscape("report 報告.pdf"), open)
	if code != http.StatusOK || len(tk) != 32 {
		t.Fatalf("ticket: %d %q", code, tk)
	}
	code, h, body := call(t, http.MethodGet, srv.URL+"/api/files/get?ticket="+tk, nil)
	if code != http.StatusOK || body != "the report" {
		t.Fatalf("download: %d %q", code, body)
	}
	if !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Content-Type") != "application/octet-stream" {
		t.Errorf("download headers: %v", h)
	}
	if code, _, _ := call(t, http.MethodGet, srv.URL+"/api/files/get?ticket="+tk, nil); code != http.StatusForbidden {
		t.Errorf("a ticket worked twice: %d", code)
	}
	for _, bad := range []string{"", "00000000000000000000000000000000", tk + "0"} {
		if code, _, _ := call(t, http.MethodGet, srv.URL+"/api/files/get?ticket="+bad, nil); code != http.StatusForbidden {
			t.Errorf("ticket %q: %d, want 403", bad, code)
		}
	}

	// A file replaced by a link after the ticket was given is not sent.
	_, tk = ticketFor(t, srv.URL, "name=old.txt", open)
	_ = os.Remove(filepath.Join(dir, "old.txt"))
	if err := os.Symlink(filepath.Join(dir, "link.txt"), filepath.Join(dir, "old.txt")); err != nil {
		t.Fatal(err)
	}
	if code, _, body := call(t, http.MethodGet, srv.URL+"/api/files/get?ticket="+tk, nil); code == http.StatusOK {
		t.Errorf("a link was followed: %q", body)
	}
}

func TestTicketsLapse(t *testing.T) {
	var ts tickets
	id, err := ts.issue("a")
	if err != nil {
		t.Fatal(err)
	}
	ts.mu.Lock()
	ts.m[id] = ticket{name: "a", expires: time.Now().Add(-time.Second)}
	ts.mu.Unlock()
	if _, ok := ts.redeem(id); ok {
		t.Fatal("a lapsed ticket was accepted")
	}
	for i := 0; i < maxTickets; i++ {
		if _, err := ts.issue("a"); err != nil {
			t.Fatalf("ticket %d: %v", i, err)
		}
	}
	if _, err := ts.issue("a"); err == nil {
		t.Fatal("more tickets than the limit were given")
	}
}

func TestGatewayOffersNoFilesWhenOffOrViewOnly(t *testing.T) {
	h := map[string]string{fileHeader: "1"}
	r := newRig(t, 64, 64, HostConfig{})
	off := serveGateway(t, GatewayConfig{Host: r.h})
	v := newRig(t, 64, 64, HostConfig{ViewOnly: true})
	ro := serveGateway(t, GatewayConfig{Host: v.h, Files: offerDir(t)})
	for name, srv := range map[string]string{"no folder": off.URL, "view-only": ro.URL} {
		if code, _, _ := call(t, http.MethodGet, srv+"/api/files/list", h); code != http.StatusForbidden {
			t.Errorf("%s: list %d, want 403", name, code)
		}
		if code, _ := ticketFor(t, srv, "name=old.txt", h); code != http.StatusForbidden {
			t.Errorf("%s: ticket %d, want 403", name, code)
		}
	}
}

func TestGatewayFetchesFilesFromPeer(t *testing.T) {
	r := newRig(t, 64, 64, HostConfig{})
	far := serveGateway(t, GatewayConfig{Host: r.h, Files: offerDir(t), Password: "pw", Hosts: []string{"100.64.0.9"}})
	farAddr := strings.TrimPrefix(far.URL, "http://")
	lib := serveGateway(t, GatewayConfig{
		Peers: func() []Peer {
			return []Peer{{ID: "f", Name: "far", IP: "100.64.0.9"}, {ID: "v", Name: "plainvnc", IP: "100.64.0.10"}}
		},
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "100.64.0.9:54111" {
				return nil, &net.OpError{Op: "dial", Err: context.DeadlineExceeded}
			}
			return (&net.Dialer{}).DialContext(ctx, network, farAddr)
		},
	})
	open := map[string]string{fileHeader: "1", filePasswordHeader: "pw"}

	code, _, body := call(t, http.MethodGet, lib.URL+"/api/files/list?peer=far", open)
	var list fileList
	if err := json.Unmarshal([]byte(body), &list); err != nil || code != http.StatusOK || len(list.Files) != 2 {
		t.Fatalf("list through the library: %d %s", code, body)
	}
	if code, _, _ := call(t, http.MethodGet, lib.URL+"/api/files/list?peer=far", map[string]string{fileHeader: "1"}); code != http.StatusUnauthorized {
		t.Errorf("list without the peer's password: %d, want 401", code)
	}
	if code, _, _ := call(t, http.MethodGet, lib.URL+"/api/files/list?peer=far", nil); code != http.StatusForbidden {
		t.Errorf("list without the header: %d, want 403", code)
	}
	if code, _, _ := call(t, http.MethodGet, lib.URL+"/api/files/list?peer=plainvnc", open); code != http.StatusBadGateway {
		t.Errorf("peer without a gateway: %d, want 502", code)
	}
	if code, _, _ := call(t, http.MethodGet, lib.URL+"/api/files/list?peer=10.1.1.1", open); code != http.StatusNotFound {
		t.Errorf("unknown peer: %d, want 404", code)
	}

	code, tk := ticketFor(t, lib.URL, "peer=far&name="+url.QueryEscape("report 報告.pdf"), open)
	if code != http.StatusOK || tk == "" {
		t.Fatalf("ticket through the library: %d", code)
	}
	code, h, body := call(t, http.MethodGet, lib.URL+"/api/files/get?peer=far&ticket="+tk, nil)
	if code != http.StatusOK || body != "the report" {
		t.Fatalf("download through the library: %d %q", code, body)
	}
	if !strings.Contains(h.Get("Content-Disposition"), "attachment") || !strings.Contains(h.Get("Content-Disposition"), "report") || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("download headers: %v", h)
	}
	if code, _, _ := call(t, http.MethodGet, lib.URL+"/api/files/get?peer=far&ticket="+tk, nil); code != http.StatusForbidden {
		t.Errorf("a ticket worked twice through the library: %d", code)
	}
}
