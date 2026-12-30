package httpd

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A test client, with its own cookies, of server.
type client struct {
	t      *testing.T
	server *httptest.Server
	http   *http.Client
}

func newClient(t *testing.T, server *httptest.Server) *client {
	jar, _ := cookiejar.New(nil)
	return &client{t, server, &http.Client{
		Jar:           jar,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Send a request; body is a string, or url.Values for a form. Returns status and response body.
func (c *client) do(method, path string, body any) (int, string) {
	c.t.Helper()
	var reader io.Reader
	contentType := ""
	switch b := body.(type) {
	case string:
		reader = strings.NewReader(b)
	case url.Values:
		reader = strings.NewReader(b.Encode())
		contentType = "application/x-www-form-urlencoded"
	}
	req, err := http.NewRequest(method, c.server.URL+path, reader)
	if err != nil {
		c.t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	res, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(data)
}

func (c *client) expect(status int, method, path string, body any) string {
	c.t.Helper()
	got, data := c.do(method, path, body)
	if got != status {
		c.t.Fatalf("%s %s: got %d, want %d: %s", method, path, got, status, data)
	}
	return data
}

// Upload content to path (below prefix) in one go, returning the final path
func (c *client) upload(prefix, path, content string) string {
	c.t.Helper()
	q := "?size=" + strconv.Itoa(len(content)) + "&mtime=1&offset=0"
	var status uploadStatus
	json.Unmarshal([]byte(c.expect(200, "PUT", prefix+"/.well-known/upload/"+path+q, content)), &status)
	return status.Path
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func httpServer(t *testing.T, dir string, write bool) *httptest.Server {
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	a := &access{root: root, rootPath: dir, read: true, write: write, indexHTML: true, title: "root"}
	server := httptest.NewServer(http.NewCrossOriginProtection().Handler(WithFixedAccess(NewFileHandler(), a)))
	t.Cleanup(server.Close)
	return server
}

func TestResumableUpload(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a much longer old content"), 0644)
	c := newClient(t, httpServer(t, dir, true))
	u := "/.well-known/upload/a.txt?size=10&mtime=5"

	c.expect(200, "GET", u, nil)
	if got := c.expect(200, "PUT", u+"&offset=0", "hello"); got != `{"offset":5}` {
		t.Fatalf("first chunk: %s", got)
	}
	if got := c.expect(200, "GET", u, nil); got != `{"offset":5}` {
		t.Fatalf("status: %s", got)
	}
	c.expect(409, "PUT", u+"&offset=0", "hello")
	if entries, _ := os.ReadDir(dir); len(entries) != 2 || !strings.HasSuffix(entries[0].Name(), partialSuffix) {
		t.Fatalf("expected a hidden partial file, got %v", entries)
	}
	c.expect(200, "PUT", u+"&offset=5", "world")
	// A client that missed the reply learns that the upload is done
	if got := c.expect(200, "GET", u, nil); !strings.Contains(got, `"path":"a.txt"`) {
		t.Fatalf("status after completion: %s", got)
	}
	// Replaces the old file entirely, no leftover tail
	if got := readFile(t, filepath.Join(dir, "a.txt")); got != "helloworld" {
		t.Fatalf("content: %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("partial file left over: %v", entries)
	}
	c.expect(400, "PUT", "/.well-known/upload/b.txt?size=1&mtime=5&offset=0", "too long")
	c.expect(307, "PUT", "/.well-known/upload/../b.txt?size=1&mtime=5&offset=0", "x")
	// Asking for the status doesn't create directories
	c.expect(200, "GET", "/.well-known/upload/sub/dir/empty?size=0&mtime=5", nil)
	if _, err := os.Stat(filepath.Join(dir, "sub")); err == nil {
		t.Fatal("status request created a directory")
	}
	c.expect(200, "PUT", "/.well-known/upload/sub/dir/empty?size=0&mtime=5&offset=0", "")
	if _, err := os.Stat(filepath.Join(dir, "sub/dir/empty")); err != nil {
		t.Fatal(err)
	}
}

func TestFileOperations(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("a"), 0644)
	os.WriteFile(filepath.Join(dir, "b.txt"), []byte("b"), 0644)
	c := newClient(t, httpServer(t, dir, true))

	c.expect(200, "POST", "/.well-known/mkdir", url.Values{"path": {"new folder"}})
	c.expect(409, "POST", "/.well-known/mkdir", url.Values{"path": {"new folder"}})
	c.expect(409, "POST", "/.well-known/rename", url.Values{"path": {"a.txt"}, "name": {"b.txt"}})
	c.expect(400, "POST", "/.well-known/rename", url.Values{"path": {"a.txt"}, "name": {"../c.txt"}})
	c.expect(200, "POST", "/.well-known/rename", url.Values{"path": {"a.txt"}, "name": {"c.txt"}})
	c.expect(204, "POST", "/.well-known/delete", url.Values{"path": {"b.txt"}})
	c.expect(204, "POST", "/.well-known/delete", url.Values{"path": {"new folder"}})
	c.expect(403, "POST", "/.well-known/delete", url.Values{"path": {"/"}})
	if entries, _ := os.ReadDir(dir); len(entries) != 1 || entries[0].Name() != "c.txt" {
		t.Fatalf("got %v", entries)
	}

	// Cross-origin requests from browsers are refused
	req, _ := http.NewRequest("POST", c.server.URL+"/.well-known/delete", strings.NewReader("path=c.txt"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 403 {
		t.Fatalf("cross-origin delete: %d", res.StatusCode)
	}

	// Selected entries as archive
	os.Mkdir(filepath.Join(dir, "d"), 0755)
	os.WriteFile(filepath.Join(dir, "d", "e.txt"), []byte("e"), 0644)
	archive := c.expect(200, "POST", "/.well-known/archive/", url.Values{"name": {"d"}})
	if !strings.Contains(archive, "d/e.txt") || strings.Contains(archive, "c.txt") {
		t.Fatal("archive has wrong contents")
	}

	ro := newClient(t, httpServer(t, dir, false))
	ro.expect(403, "POST", "/.well-known/delete", url.Values{"path": {"c.txt"}})
	ro.expect(403, "PUT", "/.well-known/upload/x?size=0&mtime=5&offset=0", "")
	if res, _ := http.Get(ro.server.URL + "/"); res.Header.Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatal("listing can be framed")
	}
	if page := ro.expect(200, "GET", "/", nil); strings.Contains(page, `id="upload-form"`) {
		t.Fatal("read-only listing offers upload")
	}
}

func TestSymlinksStayInRoot(t *testing.T) {
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret"), []byte("secret"), 0644)
	dir := t.TempDir()
	os.Symlink(outside, filepath.Join(dir, "link"))
	c := newClient(t, httpServer(t, dir, true))
	c.expect(404, "GET", "/link/secret", nil)
	c.expect(500, "PUT", "/.well-known/upload/link/x?size=1&mtime=1&offset=0", "x")
	if _, err := os.Stat(filepath.Join(outside, "x")); err == nil {
		t.Fatal("upload escaped through symlink")
	}
}

// Multipart bodies are not parsed into temporary files, which Go would leak
func TestNoMultipartSpooling(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", t.TempDir())
	c := newClient(t, httpServer(t, dir, false))
	body := "--x\r\nContent-Disposition: form-data; name=\"file\"; filename=\"f\"\r\n\r\n" + strings.Repeat("x", 11<<20) + "\r\n--x--\r\n"
	for _, endpoint := range []string{"rename", "delete", "mkdir"} {
		req, _ := http.NewRequest("POST", c.server.URL+"/.well-known/"+endpoint, strings.NewReader(body))
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		res, err := c.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 403 {
			t.Fatalf("%s: %d", endpoint, res.StatusCode)
		}
	}
	if entries, _ := os.ReadDir(os.Getenv("TMPDIR")); len(entries) != 0 {
		t.Fatalf("left temporary files: %v", entries)
	}
}

// FIFOs would block requests forever
func TestFIFOs(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0644); err != nil {
		t.Skip(err)
	}
	os.Symlink("fifo", filepath.Join(dir, "link"))
	c := newClient(t, httpServer(t, dir, true))
	c.http.Timeout = 5 * time.Second
	c.expect(404, "GET", "/fifo", nil)
	c.expect(404, "GET", "/link", nil)
	c.expect(200, "GET", "/", nil)
}

// Files that are there already needn't be sent again
func TestUploadExisting(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello"), 0644)
	c := newClient(t, httpServer(t, dir, true))
	u := "/.well-known/upload/a.txt?size=5&mtime=1"
	if got := c.expect(200, "GET", u, nil); got != `{"offset":0,"exists":true}` {
		t.Fatalf("same name and size: %s", got)
	}
	if got := c.expect(200, "GET", "/.well-known/upload/a.txt?size=6&mtime=1", nil); got != `{"offset":0}` {
		t.Fatalf("other size: %s", got)
	}
	if got := c.expect(200, "GET", u+"&sha256="+strings.Repeat("0", 64), nil); got != `{"offset":0,"exists":true}` {
		t.Fatalf("other contents: %s", got)
	}
	hash := sha256.Sum256([]byte("hello"))
	if got := c.expect(200, "GET", u+"&sha256="+hex.EncodeToString(hash[:]), nil); !strings.Contains(got, `"path":"a.txt"`) {
		t.Fatalf("same contents: %s", got)
	}
}
