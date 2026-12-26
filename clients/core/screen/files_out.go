// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Files of the device's files folder can be fetched by a viewer that
// may also send files there: same folder, same password, not in
// view-only mode. Only plain files directly in the folder are
// offered.
//
// A browser cannot add the request headers to a download it saves
// to disk, so a download takes two steps: a request with the headers
// asks for a ticket for one file, and a plain GET with the ticket
// fetches it. A ticket is random, names one file, works once and
// lapses after ticketLife.

const (
	ticketLife  = time.Minute
	maxTickets  = 256
	maxListed   = 500
	listTimeout = 10 * time.Second
)

// offeredFile is one entry of the list a viewer is shown.
type offeredFile struct {
	Name     string `json:"name"`
	Bytes    int64  `json:"bytes"`
	Modified int64  `json:"modified"` // Unix seconds
}

type fileList struct {
	Files []offeredFile `json:"files"`
	Error string        `json:"error,omitempty"`
}

type fileTicket struct {
	Ticket string `json:"ticket,omitempty"`
	Error  string `json:"error,omitempty"`
}

type ticket struct {
	name    string
	expires time.Time
}

// tickets holds the downloads that were allowed and not yet made.
type tickets struct {
	mu sync.Mutex
	m  map[string]ticket
}

func (t *tickets) issue(name string) (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw[:])
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]ticket{}
	}
	for k, v := range t.m {
		if now.After(v.expires) {
			delete(t.m, k)
		}
	}
	if len(t.m) >= maxTickets {
		return "", io.ErrShortBuffer
	}
	t.m[id] = ticket{name: name, expires: now.Add(ticketLife)}
	return id, nil
}

// redeem returns the file a ticket is for, and spends the ticket.
func (t *tickets) redeem(id string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, v := range t.m {
		if subtle.ConstantTimeCompare([]byte(k), []byte(id)) == 1 {
			delete(t.m, k)
			return v.name, time.Now().Before(v.expires)
		}
	}
	return "", false
}

// mayFetch checks the gate shared by the list and the ticket
// requests, and answers the request itself when it does not pass.
func (g *Gateway) mayFetch(w http.ResponseWriter, r *http.Request) bool {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(fileResult{Error: msg})
	}
	switch {
	case r.Header.Get(fileHeader) == "":
		fail(http.StatusForbidden, "missing "+fileHeader+" header")
	case g.cfg.Host == nil || g.cfg.Files == "" || g.cfg.Host.cfg.ViewOnly:
		fail(http.StatusForbidden, "this device does not offer files")
	case g.cfg.Password != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(filePasswordHeader)), []byte(g.cfg.Password)) != 1:
		fail(http.StatusUnauthorized, "password required")
	default:
		return true
	}
	return false
}

// offered lists the plain files of the files folder, newest first.
func (g *Gateway) offered() ([]offeredFile, error) {
	root, err := os.OpenRoot(g.cfg.Files)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]offeredFile, 0, len(entries))
	for _, e := range entries {
		// Links are not followed: a link in the folder must not
		// hand out a file from elsewhere.
		if !e.Type().IsRegular() || strings.HasPrefix(e.Name(), ".") || safeFileName(e.Name()) != e.Name() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, offeredFile{Name: e.Name(), Bytes: info.Size(), Modified: info.ModTime().Unix()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Modified != out[j].Modified {
			return out[i].Modified > out[j].Modified
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > maxListed {
		out = out[:maxListed]
	}
	return out, nil
}

func (g *Gateway) listFiles(w http.ResponseWriter, r *http.Request) {
	if peer := r.URL.Query().Get("peer"); peer != "" {
		g.forwardFileAPI(w, r, peer, "/api/files/list", nil)
		return
	}
	if !g.mayFetch(w, r) {
		return
	}
	list, err := g.offered()
	if err != nil {
		g.log.Warn("screen files not listed", "err", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(fileList{Error: "could not read the folder"})
		return
	}
	writeJSON(w, fileList{Files: list})
}

func (g *Gateway) ticketFile(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if peer := r.URL.Query().Get("peer"); peer != "" {
		g.forwardFileAPI(w, r, peer, "/api/files/ticket", url.Values{"name": {name}})
		return
	}
	if !g.mayFetch(w, r) {
		return
	}
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(fileTicket{Error: msg})
	}
	if name == "" || safeFileName(name) != name {
		fail(http.StatusBadRequest, "no such file")
		return
	}
	f, _, err := g.openOffered(name)
	if err != nil {
		fail(http.StatusNotFound, "no such file")
		return
	}
	_ = f.Close()
	id, err := g.tickets.issue(name)
	if err != nil {
		fail(http.StatusTooManyRequests, "too many downloads waiting")
		return
	}
	writeJSON(w, fileTicket{Ticket: id})
}

// openOffered opens a plain file directly in the files folder.
func (g *Gateway) openOffered(name string) (*os.File, os.FileInfo, error) {
	root, err := os.OpenRoot(g.cfg.Files)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	// Lstat first: a link is refused, not followed, even to a file
	// inside the folder.
	info, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, os.ErrNotExist
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, nil, err
	}
	if info, err = f.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, os.ErrNotExist
	}
	return f, info, nil
}

func (g *Gateway) getFile(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("ticket")
	if peer := r.URL.Query().Get("peer"); peer != "" {
		g.forwardDownload(w, r, peer, id)
		return
	}
	// The ticket was given to a viewer that passed the gate; the
	// settings may have changed since.
	if g.cfg.Host == nil || g.cfg.Files == "" || g.cfg.Host.cfg.ViewOnly {
		http.Error(w, "this device does not offer files", http.StatusForbidden)
		return
	}
	name, ok := g.tickets.redeem(id)
	if !ok {
		http.Error(w, "this download link is no longer valid", http.StatusForbidden)
		return
	}
	f, info, err := g.openOffered(name)
	if err != nil {
		http.Error(w, "no such file", http.StatusNotFound)
		return
	}
	defer func() { _ = f.Close() }()
	who, _ := r.Context().Value(whoKey{}).(string)
	g.log.Info("screen file sent", "peer", who, "name", name, "bytes", info.Size())
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	h.Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	_, _ = io.CopyN(w, f, info.Size())
}

// peerURL is the address of a path on a peer's own gateway.
func peerURL(ip, path string, q url.Values) string {
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(ip, strconv.Itoa(WebPort)), Path: path, RawQuery: q.Encode()}
	return u.String()
}

// forwardFileAPI passes a list or ticket request on to a peer's own
// gateway and hands back its JSON answer.
func (g *Gateway) forwardFileAPI(w http.ResponseWriter, r *http.Request, peer, path string, q url.Values) {
	fail := func(code int, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(fileResult{Error: msg})
	}
	if r.Header.Get(fileHeader) == "" {
		fail(http.StatusForbidden, "missing "+fileHeader+" header")
		return
	}
	target, ok := g.resolve(peer)
	if !ok {
		fail(http.StatusNotFound, "not a device on this mesh")
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, peerURL(target.IP, path, q), nil)
	if err != nil {
		fail(http.StatusBadRequest, "bad request")
		return
	}
	req.Header.Set(fileHeader, "1")
	if pw := r.Header.Get(filePasswordHeader); pw != "" {
		req.Header.Set(filePasswordHeader, pw)
	}
	client := &http.Client{Timeout: listTimeout, Transport: &http.Transport{DialContext: g.cfg.Dial, DisableKeepAlives: true}}
	resp, err := client.Do(req) //nolint:gosec // G704: the address is a peer from the mesh list, see resolve
	if err != nil {
		fail(http.StatusBadGateway, "this device does not offer files")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		fail(http.StatusBadGateway, "this device does not offer files")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, 1<<20))
}

// forwardDownload streams a ticketed file from a peer's own gateway.
func (g *Gateway) forwardDownload(w http.ResponseWriter, r *http.Request, peer, id string) {
	target, ok := g.resolve(peer)
	if !ok {
		http.Error(w, "not a device on this mesh", http.StatusNotFound)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, peerURL(target.IP, "/api/files/get", url.Values{"ticket": {id}}), nil)
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	client := &http.Client{Transport: &http.Transport{DialContext: g.cfg.Dial, DisableKeepAlives: true}}
	resp, err := client.Do(req) //nolint:gosec // G704: the address is a peer from the mesh list, see resolve
	if err != nil {
		http.Error(w, "the device did not answer", http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		http.Error(w, "this download link is no longer valid", http.StatusForbidden)
		return
	}
	// Whatever the far side says it is, the browser is told to save
	// it and not to show it.
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	name := "download"
	if _, params, err := mime.ParseMediaType(resp.Header.Get("Content-Disposition")); err == nil {
		if n := safeFileName(params["filename"]); n != "" {
			name = n
		}
	}
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	if resp.ContentLength >= 0 {
		h.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	_, _ = io.Copy(w, resp.Body)
}
