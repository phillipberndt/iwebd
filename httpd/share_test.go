package httpd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func shareServerFor(t *testing.T, dir string) (*shareServer, *httptest.Server) {
	s, err := openShareServer(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.NewCrossOriginProtection().Handler(s.handler()))
	t.Cleanup(server.Close)
	return s, server
}

func createShare(c *client, path, mode string) string {
	var share shareInfo
	json.Unmarshal([]byte(c.expect(200, "POST", "/.well-known/shares", url.Values{
		"path": {path}, "mode": {mode}, "days": {"7"}, "name": {"Test"},
	})), &share)
	return "/s/" + share.Token
}

func TestShareAdminIsHidden(t *testing.T) {
	dir := t.TempDir()
	s, server := shareServerFor(t, dir)
	anon := newClient(t, server)
	anon.expect(404, "GET", "/", nil)
	anon.expect(404, "GET", "/.well-known/shares", nil)
	anon.expect(404, "GET", "/.well-known/admin/wrong", nil)
	anon.expect(404, "GET", "/"+shareStateFile, nil)

	admin := newClient(t, server)
	admin.expect(303, "GET", "/.well-known/admin/"+s.state.AdminToken, nil)
	admin.expect(200, "GET", "/", nil)
	// The state lives outside of what is served
	admin.expect(404, "GET", "/"+shareStateFile, nil)
	admin.expect(307, "GET", "/../"+shareStateFile, nil) // to /iwebd-share.json
}

func TestShareGuestWrite(t *testing.T) {
	dir := t.TempDir()
	s, server := shareServerFor(t, dir)
	admin := newClient(t, server)
	admin.expect(303, "GET", "/.well-known/admin/"+s.state.AdminToken, nil)
	admin.expect(200, "POST", "/.well-known/mkdir", url.Values{"path": {"shared"}})
	admin.upload("", "shared/a.jpg", "admin")
	admin.upload("", "private.txt", "private")
	prefix := createShare(admin, "shared", "write")

	guest := newClient(t, server)
	if page := guest.expect(200, "GET", prefix+"/", nil); !strings.Contains(page, "a.jpg") {
		t.Fatal("guest listing lacks a.jpg")
	}
	guest.expect(307, "GET", prefix+"/../private.txt", nil) // to /s/private.txt/
	guest.expect(404, "GET", "/s/private.txt/", nil)
	if got := guest.upload(prefix, "a.jpg", "guest"); got != "a (1).jpg" {
		t.Fatalf("guest upload ended up at %s", got)
	}
	if got := readFile(t, filepath.Join(dir, shareFilesDir, "shared/a.jpg")); got != "admin" {
		t.Fatalf("guest overwrote a.jpg: %q", got)
	}
	guest.upload(prefix, "album/b.jpg", "b")
	guest.expect(403, "POST", prefix+"/.well-known/delete", url.Values{"path": {"a.jpg"}})
	guest.expect(403, "POST", prefix+"/.well-known/rename", url.Values{"path": {"a.jpg"}, "name": {"x.jpg"}})
	guest.expect(200, "POST", prefix+"/.well-known/rename", url.Values{"path": {"album"}, "name": {"Album"}})
	// The admin adding a file makes the guest's folder no longer entirely theirs
	admin.upload("", "shared/Album/admin.jpg", "admin")
	guest.expect(403, "POST", prefix+"/.well-known/delete", url.Values{"path": {"Album"}})
	guest.expect(204, "POST", prefix+"/.well-known/delete", url.Values{"path": {"Album/b.jpg"}})
	guest.expect(204, "POST", prefix+"/.well-known/delete", url.Values{"path": {"a (1).jpg"}})

	// Another guest owns nothing
	other := newClient(t, server)
	other.upload(prefix, "c.jpg", "c")
	guest.expect(403, "POST", prefix+"/.well-known/delete", url.Values{"path": {"c.jpg"}})

	// Sessions survive restarts
	_, server2 := shareServerFor(t, dir)
	other.server = server2
	other.expect(204, "POST", prefix+"/.well-known/delete", url.Values{"path": {"c.jpg"}})

	// Ownership ends when someone else replaces the file
	guest.upload(prefix, "e.jpg", "guest")
	admin.expect(204, "POST", "/.well-known/delete", url.Values{"path": {"shared/e.jpg"}})
	other.server = server
	other.upload(prefix, "e.jpg", "other guest")
	guest.expect(403, "POST", prefix+"/.well-known/delete", url.Values{"path": {"e.jpg"}})

	// Read-only shares
	ro := createShare(admin, "shared", "read")
	guest.expect(403, "PUT", ro+"/.well-known/upload/d.jpg?size=0&mtime=1&offset=0", "")
	guest.expect(200, "GET", ro+"/a.jpg", nil)
}

func TestShareDropBox(t *testing.T) {
	dir := t.TempDir()
	s, server := shareServerFor(t, dir)
	admin := newClient(t, server)
	admin.expect(303, "GET", "/.well-known/admin/"+s.state.AdminToken, nil)
	admin.expect(200, "POST", "/.well-known/mkdir", url.Values{"path": {"inbox"}})
	admin.upload("", "inbox/existing.jpg", "admin")
	prefix := createShare(admin, "inbox", "dropbox")

	a, b := newClient(t, server), newClient(t, server)
	// Looking doesn't create sessions or folders
	a.expect(200, "GET", prefix+"/", nil)
	a.expect(200, "HEAD", prefix+"/", nil)
	// Nor do failing writes
	for i := 0; i < 5; i++ {
		newClient(t, server).expect(400, "PUT", prefix+"/.well-known/upload/x?size=bogus", "")
		newClient(t, server).expect(400, "POST", prefix+"/.well-known/mkdir", url.Values{})
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, shareFilesDir, "inbox")); len(entries) != 1 {
		t.Fatalf("expected no batch folder yet, got %v", entries)
	}
	s.mu.Lock()
	sessions := len(s.state.Sessions)
	s.mu.Unlock()
	if sessions != 0 {
		t.Fatalf("expected no sessions yet, got %d", sessions)
	}
	a.expect(404, "GET", prefix+"/existing.jpg", nil)
	a.expect(404, "GET", prefix+"/.well-known/archive/", nil)
	a.upload(prefix, "IMG_0001.jpg", "a")
	b.upload(prefix, "IMG_0001.jpg", "b")
	if page := a.expect(200, "GET", prefix+"/", nil); !strings.Contains(page, "IMG_0001.jpg") || strings.Contains(page, "existing.jpg") {
		t.Fatal("drop box page should list only the guest's own files")
	}

	entries, _ := os.ReadDir(filepath.Join(dir, shareFilesDir, "inbox"))
	var batches []string
	for _, e := range entries {
		if e.IsDir() {
			batches = append(batches, e.Name())
		}
	}
	if len(batches) != 2 {
		t.Fatalf("expected one folder per guest, got %v", batches)
	}
	for i, content := range []string{"a", "b"} {
		if got := readFile(t, filepath.Join(dir, shareFilesDir, "inbox", batches[i], "IMG_0001.jpg")); got != content {
			t.Fatalf("batch %s: %q", batches[i], got)
		}
	}
	if !strings.HasPrefix(batches[0], time.Now().Format("2006-01-02")) {
		t.Fatalf("batch folder name %s", batches[0])
	}
	a.expect(204, "POST", prefix+"/.well-known/delete", url.Values{"path": {"IMG_0001.jpg"}})
	b.expect(200, "GET", prefix+"/", nil)
}

func TestShareExpiry(t *testing.T) {
	dir := t.TempDir()
	s, server := shareServerFor(t, dir)
	admin := newClient(t, server)
	admin.expect(303, "GET", "/.well-known/admin/"+s.state.AdminToken, nil)
	prefix := createShare(admin, ".", "read")
	guest := newClient(t, server)
	guest.expect(200, "GET", prefix+"/", nil)

	s.mu.Lock()
	s.state.Shares[strings.TrimPrefix(prefix, "/s/")].Expires = time.Now().Add(-time.Minute)
	s.mu.Unlock()
	guest.expect(404, "GET", prefix+"/", nil)

	prefix = createShare(admin, ".", "read")
	admin.expect(204, "DELETE", "/.well-known/shares/"+strings.TrimPrefix(prefix, "/s/"), nil)
	guest.expect(404, "GET", prefix+"/", nil)
}

// Guests without a session must not share upload state with the admin, in a
// share of the root folder
func TestShareRootUploadsSeparate(t *testing.T) {
	dir := t.TempDir()
	s, server := shareServerFor(t, dir)
	admin := newClient(t, server)
	admin.expect(303, "GET", "/.well-known/admin/"+s.state.AdminToken, nil)
	u := "/.well-known/upload/a.jpg?size=10&mtime=1"
	admin.expect(200, "PUT", u+"&offset=0", "hello")
	for _, mode := range []string{"write", "dropbox"} {
		prefix := createShare(admin, ".", mode)
		if got := newClient(t, server).expect(200, "GET", prefix+u, nil); got != `{"offset":0}` {
			t.Fatalf("%s guest sees the admin's upload: %s", mode, got)
		}
	}
	admin.expect(200, "PUT", u+"&offset=5", "world")
	prefix := createShare(admin, ".", "dropbox")
	if got := newClient(t, server).expect(200, "GET", prefix+u, nil); got != `{"offset":0}` {
		t.Fatalf("guest sees the admin's finished upload: %s", got)
	}
}

// Unfinished uploads go when their share does, and can't exceed free space
func TestSharePartials(t *testing.T) {
	dir := t.TempDir()
	s, server := shareServerFor(t, dir)
	admin := newClient(t, server)
	admin.expect(303, "GET", "/.well-known/admin/"+s.state.AdminToken, nil)
	prefix := createShare(admin, ".", "write")
	guest := newClient(t, server)
	guest.expect(507, "PUT", prefix+"/.well-known/upload/a?size=4611686018427387904&mtime=1&offset=0", "x")
	guest.expect(200, "PUT", prefix+"/.well-known/upload/a?size=10&mtime=1&offset=0", "x")
	admin.expect(200, "PUT", "/.well-known/upload/a?size=10&mtime=1&offset=0", "x")
	if entries, _ := os.ReadDir(filepath.Join(dir, sharePartialDir)); len(entries) != 2 {
		t.Fatalf("expected two partial uploads, got %v", entries)
	}
	admin.expect(204, "DELETE", "/.well-known/shares/"+strings.TrimPrefix(prefix, "/s/"), nil)
	if entries, _ := os.ReadDir(filepath.Join(dir, sharePartialDir)); len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "admin-") {
		t.Fatalf("expected only the admin's partial upload, got %v", entries)
	}
}

func TestShareCookieBehindProxy(t *testing.T) {
	dir := t.TempDir()
	s, server := shareServerFor(t, dir)
	admin := newClient(t, server)
	admin.expect(303, "GET", "/.well-known/admin/"+s.state.AdminToken, nil)
	admin.expect(200, "POST", "/.well-known/mkdir", url.Values{"path": {"shared"}})
	prefix := createShare(admin, "shared", "write")
	for _, tc := range []struct{ header, path string }{
		{"", prefix + "/"},
		{"/share", "/share" + prefix + "/"},
		{"/share/", "/share" + prefix + "/"},
		{"/a b", prefix + "/"},
		{"share", prefix + "/"},
		{"//evil", prefix + "/"},
	} {
		req, _ := http.NewRequest("PUT", server.URL+prefix+"/.well-known/upload/x.txt?size=1&mtime=5&offset=0", strings.NewReader("x"))
		if tc.header != "" {
			req.Header.Set("X-Forwarded-Prefix", tc.header)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		cookies := res.Cookies()
		if len(cookies) != 1 || cookies[0].Path != tc.path {
			t.Errorf("X-Forwarded-Prefix %q: cookies %v, want path %s", tc.header, cookies, tc.path)
		}
		admin.expect(204, "POST", "/.well-known/delete", url.Values{"path": {"shared/x.txt"}})
	}
}

// The page's first uploads run in parallel, and must still share a session
func TestShareParallelFirstUploads(t *testing.T) {
	dir := t.TempDir()
	s, server := shareServerFor(t, dir)
	admin := newClient(t, server)
	admin.expect(303, "GET", "/.well-known/admin/"+s.state.AdminToken, nil)
	prefix := createShare(admin, ".", "dropbox")
	guest := newClient(t, server)
	guest.expect(200, "GET", prefix+"/", nil)
	done := make(chan bool)
	for _, name := range []string{"a", "b", "c"} {
		go func() {
			req, _ := http.NewRequest("PUT", server.URL+prefix+"/.well-known/upload/"+name+"?size=1&mtime=1&offset=0", strings.NewReader("x"))
			res, err := guest.http.Do(req)
			if err == nil {
				res.Body.Close()
			}
			done <- err == nil && res.StatusCode == 200
		}()
	}
	for range 3 {
		if !<-done {
			t.Fatal("upload failed")
		}
	}
	for _, name := range []string{"a", "b", "c"} {
		guest.expect(204, "POST", prefix+"/.well-known/delete", url.Values{"path": {name}})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.state.Sessions) != 1 {
		t.Fatalf("expected one session, got %d", len(s.state.Sessions))
	}
}
