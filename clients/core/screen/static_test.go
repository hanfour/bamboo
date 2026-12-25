// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func staticGet(t *testing.T, g http.Handler, path string, hdr map[string]string) *http.Response {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1"+path, nil)
	r.RemoteAddr = "127.0.0.1:5555"
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	return w.Result()
}

func TestStaticFilesAreTaggedAndCompressed(t *testing.T) {
	g := NewGateway(GatewayConfig{})

	plain := staticGet(t, g, "/app.js", nil)
	body, _ := io.ReadAll(plain.Body)
	if plain.StatusCode != 200 || plain.Header.Get("Content-Encoding") != "" || !strings.Contains(string(body), "machine(") {
		t.Fatalf("plain: status %d, encoding %q, %d bytes", plain.StatusCode, plain.Header.Get("Content-Encoding"), len(body))
	}
	if got := plain.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/javascript") {
		t.Errorf("app.js is served as %q", got)
	}
	tag := plain.Header.Get("ETag")
	if tag == "" {
		t.Fatal("no ETag")
	}

	zipped := staticGet(t, g, "/app.js", map[string]string{"Accept-Encoding": "gzip, br"})
	if zipped.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("encoding %q, want gzip", zipped.Header.Get("Content-Encoding"))
	}
	raw, _ := io.ReadAll(zipped.Body)
	zr, err := gzip.NewReader(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	unzipped, _ := io.ReadAll(zr)
	if string(unzipped) != string(body) {
		t.Error("the compressed file is not the file")
	}
	if len(raw) > len(body)/2 {
		t.Errorf("app.js compressed to %d of %d bytes", len(raw), len(body))
	}

	again := staticGet(t, g, "/app.js", map[string]string{"If-None-Match": tag})
	if b, _ := io.ReadAll(again.Body); again.StatusCode != http.StatusNotModified || len(b) != 0 {
		t.Errorf("a matching tag got status %d and %d bytes", again.StatusCode, len(b))
	}
	if stale := staticGet(t, g, "/app.js", map[string]string{"If-None-Match": `"old"`}); stale.StatusCode != 200 {
		t.Errorf("another tag got status %d", stale.StatusCode)
	}

	index := staticGet(t, g, "/", nil)
	page, _ := io.ReadAll(index.Body)
	if index.StatusCode != 200 || !strings.HasPrefix(index.Header.Get("Content-Type"), "text/html") || !strings.Contains(string(page), `id="library"`) {
		t.Errorf("/ gave status %d, type %q", index.StatusCode, index.Header.Get("Content-Type"))
	}
	for _, missing := range []string{"/nope.js", "/gateway.go", "/web/app.js"} {
		if res := staticGet(t, g, missing, nil); res.StatusCode != http.StatusNotFound {
			t.Errorf("%s gave status %d, want 404", missing, res.StatusCode)
		}
	}
	// Every script the page names is there to be preloaded.
	for _, name := range []string{"/machine.js", "/rfb.js", "/keys.js", "/strings.js", "/audio.js", "/inflate.js", "/audio-worklet.js", "/style.css", "/icon.svg", "/manifest.webmanifest"} {
		if res := staticGet(t, g, name, nil); res.StatusCode != 200 {
			t.Errorf("%s gave status %d", name, res.StatusCode)
		}
	}
}
