package httpapi

import (
	"bytes"
	"compress/gzip"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

// The all: prefix keeps built files whose names begin with _ or ., which a
// plain pattern leaves out.
//
//go:embed all:dashboard
var dashboardAssets embed.FS

// dashboardFiles serves the embedded build (component-http-api v93
// invariant 37; DEC-16).
var dashboardFiles = newDashboardServer(dashboardAssets)

func serveDashboard(w http.ResponseWriter, r *http.Request) {
	dashboardFiles.serve(w, r)
}

// dashboardCompressible lists the asset types served gzip-encoded when the
// request negotiates gzip. Every other type is always identity.
var dashboardCompressible = map[string]bool{".js": true, ".css": true, ".html": true, ".svg": true, ".json": true}

// dashboardServer serves one embedded tree. It keeps one gzip representation
// per compressible file it has served, keyed by the resolved embedded name,
// filled on the first eligible request with concurrent misses coalesced.
// The identity bytes stay in the embed.
type dashboardServer struct {
	files  fs.FS
	encode func([]byte) ([]byte, error)

	mu      sync.Mutex
	encoded map[string]*dashboardEncoding
}

type dashboardEncoding struct {
	ready chan struct{}
	body  []byte
	err   error
}

func newDashboardServer(files fs.FS) *dashboardServer {
	return &dashboardServer{files: files, encode: gzipBytes, encoded: map[string]*dashboardEncoding{}}
}

func (d *dashboardServer) serve(w http.ResponseWriter, r *http.Request) {
	assetPath := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	// Extensionless paths are SPA routes (/activity, /tasks/<id>, …): the
	// client router owns them, so they all serve the app shell.
	if assetPath == "." || assetPath == "" || !strings.Contains(path.Base(assetPath), ".") {
		assetPath = "index.html"
	}
	name := "dashboard/" + assetPath
	data, err := fs.ReadFile(d.files, name)
	if err != nil {
		if assetPath != "index.html" {
			http.NotFound(w, r)
			return
		}
		http.Error(w, "dashboard unavailable", http.StatusInternalServerError)
		return
	}
	header := w.Header()
	if contentType := mime.TypeByExtension(path.Ext(assetPath)); contentType != "" {
		header.Set("Content-Type", contentType)
	}
	if strings.HasPrefix(assetPath, "assets/") {
		header.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		header.Set("Cache-Control", "no-cache")
	}
	body := data
	if dashboardCompressible[strings.ToLower(path.Ext(assetPath))] {
		addVary(header, "Accept-Encoding")
		// Ranges stay unsupported: a range request gets the full identity
		// representation.
		if r.Header.Get("Range") == "" && acceptsGzip(r.Header.Values("Accept-Encoding")) {
			if encoded, ok := d.gzipped(name, data); ok {
				header.Set("Content-Encoding", "gzip")
				body = encoded
			}
		}
	}
	header.Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// gzipped returns the cached gzip representation of name, encoding it once.
// A failed encoding is not kept, and the caller serves identity.
func (d *dashboardServer) gzipped(name string, data []byte) ([]byte, bool) {
	d.mu.Lock()
	entry, ok := d.encoded[name]
	if ok {
		d.mu.Unlock()
		<-entry.ready
		return entry.body, entry.err == nil
	}
	entry = &dashboardEncoding{ready: make(chan struct{})}
	d.encoded[name] = entry
	d.mu.Unlock()
	entry.body, entry.err = d.encode(data)
	if entry.err != nil {
		d.mu.Lock()
		delete(d.encoded, name)
		d.mu.Unlock()
	}
	close(entry.ready)
	return entry.body, entry.err == nil
}

func gzipBytes(data []byte) ([]byte, error) {
	var buffer bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buffer, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := writer.Write(data); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}
