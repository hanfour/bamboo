// SPDX-License-Identifier: Apache-2.0

package screen

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"sync"
)

// The viewer's files are part of the binary, so they have no
// modification time and the standard file server can neither answer
// "not modified" nor compress. Over a mesh link through a relay that
// is the whole page, about 120 kB, on every visit. staticFiles serves
// them with a tag made from their content and gzipped, both prepared
// once.

type staticFile struct {
	ctype string
	etag  string
	plain []byte
	gz    []byte // nil when compressing does not help
}

var (
	staticOnce sync.Once
	staticSet  map[string]*staticFile
)

func loadStatic() map[string]*staticFile {
	staticOnce.Do(func() {
		staticSet = map[string]*staticFile{}
		sub, err := fs.Sub(webFiles, "web")
		if err != nil {
			panic(err) // the directory is embedded at build time
		}
		_ = fs.WalkDir(sub, ".", func(name string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := fs.ReadFile(sub, name)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(data)
			f := &staticFile{
				ctype: staticType(name),
				etag:  `"` + hex.EncodeToString(sum[:8]) + `"`,
				plain: data,
			}
			var buf bytes.Buffer
			zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
			_, _ = zw.Write(data)
			_ = zw.Close()
			if buf.Len() < len(data)*9/10 {
				f.gz = buf.Bytes()
			}
			staticSet["/"+name] = f
			return nil
		})
	})
	return staticSet
}

func staticType(name string) string {
	switch path.Ext(name) {
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".webmanifest":
		return "application/manifest+json"
	}
	if t := mime.TypeByExtension(path.Ext(name)); t != "" {
		return t
	}
	return "application/octet-stream"
}

// serveStatic answers a request for one of the viewer's files.
func serveStatic(w http.ResponseWriter, r *http.Request) {
	name := path.Clean(r.URL.Path)
	if name == "/" {
		name = "/index.html"
	}
	f, ok := loadStatic()[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("ETag", f.etag)
	h.Set("Vary", "Accept-Encoding")
	// "no-cache" (set for every answer) makes the browser ask each
	// time; the tag lets the answer be "you have it".
	for _, tag := range strings.Split(r.Header.Get("If-None-Match"), ",") {
		if strings.TrimPrefix(strings.TrimSpace(tag), "W/") == f.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	h.Set("Content-Type", f.ctype)
	body := f.plain
	if f.gz != nil && strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		body = f.gz
	}
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}
