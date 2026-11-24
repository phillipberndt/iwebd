package httpd

import (
	"bytes"
	_ "embed"
	"io"
	"net/http"
	"net/url"
	"path/filepath"

	"github.com/fsnotify/fsnotify"
)

//go:embed liveReload.html
var javascriptSnippet []byte

// Each feed holds an inotify instance, of which a user only gets a few
// (128 on most systems), so limit how many can be open at a time.
var liveReloadFeeds = make(chan struct{}, 32)

// Add the live reload script to an HTML file, before its </body>. Returns
// the file unchanged if it has none.
func EmbedLiveReload(f io.ReadSeeker) io.ReadSeeker {
	data, err := io.ReadAll(f)
	pos := bytes.LastIndex(bytes.ToLower(data), []byte("</body>"))
	if err != nil || pos < 0 {
		f.Seek(0, io.SeekStart)
		return f
	}

	out := append([]byte(""), data[:pos]...)
	out = append(out, javascriptSnippet...)
	out = append(out, data[pos:]...)
	return bytes.NewReader(out)
}

// Event stream that sends one event once one of the files in the "f" query
// parameters (each a URL path, escaped) changes.
func LiveReloadFeed(w http.ResponseWriter, r *http.Request) {
	select {
	case liveReloadFeeds <- struct{}{}:
		defer func() { <-liveReloadFeeds }()
	default:
		http.Error(w, "Too many live reload feeds", http.StatusServiceUnavailable)
		return
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		http.Error(w, "Not Allowed", 400)
		return
	}
	defer watcher.Close()

	a := accessOf(r)
	for _, f := range r.URL.Query()["f"] {
		f, err = url.PathUnescape(f)
		if err != nil {
			http.Error(w, "Not Allowed", 400)
			return
		}
		rel, ok := cleanRel(f)
		if !ok {
			continue
		}
		if rel == "." {
			rel = "index.html"
		}
		watcher.Add(filepath.Join(a.rootPath, rel))
	}

	w.Header().Add("Content-Type", "text/event-stream")
	w.Header().Add("Cache-Control", "no-cache")
	w.(http.Flusher).Flush()

	select {
	case <-watcher.Events:
		break
	case <-r.Context().Done():
		break
	}

	w.Write([]byte("data: done\n\n"))
}
