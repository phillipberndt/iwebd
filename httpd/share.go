package httpd

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"facette.io/natsort"
	"github.com/spf13/cobra"

	"go.pberndt.com/iwebd/util"
)

// Layout of the directory share mode runs in
const (
	shareStateFile  = "iwebd-share.json" // shareState
	shareFilesDir   = "files"            // what is served
	sharePartialDir = "partial"          // unfinished uploads
)

const (
	adminCookie   = "iwebd_admin"
	sessionCookie = "iwebd_session"
)

// Most guest sessions one share keeps. Uploads from further guests are
// refused in drop boxes, and can't be undone elsewhere.
const maxSessionsPerShare = 1000

// One share link, e.g.
//
//	{"name": "Photos from Anna", "path": "photos/anna", "mode": "dropbox",
//	 "expires": "2026-12-01T11:42:00Z"}
type shareRecord struct {
	// Shown to guests as title
	Name string `json:"name"`
	// Shared folder, relative to files/
	Path string `json:"path"`
	// "read", "write" (upload and read), or "dropbox" (upload only)
	Mode    string    `json:"mode"`
	Expires time.Time `json:"expires"`
}

// A guest's upload session, e.g.
//
//	{"share": "6f1c…", "batch": "2026-11-24 11-42-07",
//	 "owned": {"Album": "", "Album/IMG_0001.jpg": "2318934/1795867234000000000"}}
type sessionRecord struct {
	// Token of the share
	Share string `json:"share"`
	// Drop box only: folder in the share holding this session's uploads
	Batch string `json:"batch,omitempty"`
	// Files and folders this session created, relative to the shared
	// folder, or to Batch for drop boxes, with their fingerprint
	Owned map[string]string `json:"owned"`
}

// Contents of iwebd-share.json
type shareState struct {
	AdminToken string                    `json:"adminToken"`
	Shares     map[string]*shareRecord   `json:"shares"`
	Sessions   map[string]*sessionRecord `json:"sessions"`
}

type shareServer struct {
	// Guards state
	mu        sync.Mutex
	state     shareState
	statePath string

	files       *os.Root
	filesPath   string
	partialPath string
}

// A guest's view of its sessionRecord. id is "" for a guest that has not
// started an upload yet. The record is only written once the guest created
// something, so that requests that fail cost nothing.
type guestSession struct {
	srv   *shareServer
	id    string
	share string
}

// Open the share mode state in dir, creating it if needed.
func openShareServer(dir string, rotateAdmin bool) (*shareServer, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	s := &shareServer{
		statePath:   filepath.Join(dir, shareStateFile),
		filesPath:   filepath.Join(dir, shareFilesDir),
		partialPath: filepath.Join(dir, sharePartialDir),
	}
	for _, d := range []string{s.filesPath, s.partialPath} {
		if err := os.MkdirAll(d, 0755); err != nil {
			return nil, err
		}
	}
	if s.files, err = os.OpenRoot(s.filesPath); err != nil {
		return nil, err
	}

	data, err := os.ReadFile(s.statePath)
	if err == nil {
		err = json.Unmarshal(data, &s.state)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if s.state.AdminToken == "" || rotateAdmin {
		s.state.AdminToken = randomToken()
	}
	if s.state.Shares == nil {
		s.state.Shares = map[string]*shareRecord{}
	}
	if s.state.Sessions == nil {
		s.state.Sessions = map[string]*sessionRecord{}
	}
	s.mu.Lock()
	s.expire()
	err = s.save()
	s.mu.Unlock()

	go func() {
		for {
			s.sweepPartials()
			time.Sleep(time.Hour)
		}
	}()
	return s, err
}

// Remove unfinished uploads that are old, or belong to a share that expired
// or was revoked. Their names start with the share's token, or "admin".
func (s *shareServer) sweepPartials() {
	s.mu.Lock()
	s.expire()
	active := map[string]bool{"admin": true}
	for token := range s.state.Shares {
		active[token] = true
	}
	s.mu.Unlock()
	entries, _ := os.ReadDir(s.partialPath)
	for _, e := range entries {
		owner, _, _ := strings.Cut(e.Name(), "-")
		info, err := e.Info()
		if err == nil && (!active[owner] || time.Since(info.ModTime()) > partialMaxAge) {
			os.Remove(filepath.Join(s.partialPath, e.Name()))
		}
	}
}

// Write the state file. Requires s.mu.
func (s *shareServer) save() error {
	data, err := json.MarshalIndent(s.state, "", "\t")
	if err != nil {
		return err
	}
	tmp := s.statePath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, s.statePath)
}

// Forget expired shares and their sessions. Requires s.mu.
func (s *shareServer) expire() {
	for token, share := range s.state.Shares {
		if time.Now().After(share.Expires) {
			delete(s.state.Shares, token)
		}
	}
	for id, session := range s.state.Sessions {
		if s.state.Shares[session.Share] == nil {
			delete(s.state.Sessions, id)
		}
	}
}

// The path a reverse proxy strips before passing requests on, from its
// X-Forwarded-Prefix header, e.g. "/share" when the proxy serves
// https://example.com/share/s/<token>/ from iwebd's /s/<token>/. Cookies need
// it in their path, or the browser never sends them back. "" without the
// header or when it is not a plain absolute path.
func forwardedPrefix(r *http.Request) string {
	p := strings.TrimSuffix(r.Header.Get("X-Forwarded-Prefix"), "/")
	if !strings.HasPrefix(p, "/") || strings.Contains(p, "//") {
		return ""
	}
	for _, c := range p {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("/-._~", c)) {
			return ""
		}
	}
	return p
}

func isHTTPS(r *http.Request) bool {
	return r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https"
}

func (s *shareServer) isAdmin(r *http.Request) bool {
	c, err := r.Cookie(adminCookie)
	if err != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.state.AdminToken)) == 1
}

// GET /.well-known/admin/{token}: log in as admin, then go to /
func (s *shareServer) login(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	ok := subtle.ConstantTimeCompare([]byte(r.PathValue("token")), []byte(s.state.AdminToken)) == 1
	token := s.state.AdminToken
	s.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     adminCookie,
		Value:    token,
		Path:     "/",
		MaxAge:   400 * 24 * 3600,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	util.Log.Info("Admin logged in")
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *shareServer) adminOnly(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.isAdmin(r) {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

// The admin's view of files/. Everyone else gets 404, so that nothing
// reveals that there is a login.
func (s *shareServer) serveAdmin(files http.Handler) http.HandlerFunc {
	return s.adminOnly(func(w http.ResponseWriter, r *http.Request) {
		files.ServeHTTP(w, withAccess(r, &access{
			root:       s.files,
			rootPath:   s.filesPath,
			read:       true,
			write:      true,
			admin:      true,
			partialDir: s.partialPath,
			showHidden: true,
			sandbox:    true,
			title:      "root",
		}))
	})
}

// A share as returned by the shares API, e.g.
//
//	{"token": "6f1c…", "name": "Photos from Anna", "path": "photos/anna",
//	 "mode": "dropbox", "expires": "2026-12-01T11:42:00Z"}
type shareInfo struct {
	Token string `json:"token"`
	shareRecord
}

// GET /.well-known/shares: all shares, soonest expiry first
func (s *shareServer) listShares(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.expire()
	shares := []shareInfo{}
	for token, share := range s.state.Shares {
		shares = append(shares, shareInfo{token, *share})
	}
	s.mu.Unlock()
	sort.Slice(shares, func(i, j int) bool { return shares[i].Expires.Before(shares[j].Expires) })
	writeJSON(w, http.StatusOK, shares)
}

// POST /.well-known/shares: name=&path=&mode=&days=, returns the new shareInfo
func (s *shareServer) createShare(w http.ResponseWriter, r *http.Request) {
	rel, ok := cleanRel(formValue(r, "path"))
	mode := formValue(r, "mode")
	days, err := strconv.Atoi(formValue(r, "days"))
	if !ok || (mode != "read" && mode != "write" && mode != "dropbox") || err != nil || days < 1 || days > 3650 {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	if info, err := s.files.Stat(rel); err != nil || !info.IsDir() {
		http.Error(w, "Not a folder", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(formValue(r, "name"))
	if name == "" {
		name = path.Base(rel)
	}
	if name == "." {
		name = "Shared files"
	}
	share := shareInfo{randomToken(), shareRecord{
		Name:    name,
		Path:    rel,
		Mode:    mode,
		Expires: time.Now().Add(time.Duration(days) * 24 * time.Hour).Truncate(time.Minute),
	}}
	s.mu.Lock()
	s.state.Shares[share.Token] = &share.shareRecord
	err = s.save()
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "Failed to save share", http.StatusInternalServerError)
		return
	}
	util.Log.Info("Shared %s (%s) until %s", rel, mode, share.Expires.Format(time.DateTime))
	writeJSON(w, http.StatusOK, share)
}

// DELETE /.well-known/shares/{token}
func (s *shareServer) revokeShare(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	delete(s.state.Shares, r.PathValue("token"))
	s.expire()
	err := s.save()
	s.mu.Unlock()
	if err != nil {
		http.Error(w, "Failed to save", http.StatusInternalServerError)
		return
	}
	s.sweepPartials()
	w.WriteHeader(http.StatusNoContent)
}

// /s/{token}/...: a guest's view of a shared folder
func (s *shareServer) serveGuest(files http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token := r.PathValue("token")
		s.mu.Lock()
		s.expire()
		var share shareRecord
		found := s.state.Shares[token] != nil
		if found {
			share = *s.state.Shares[token]
		}
		s.mu.Unlock()
		if !found {
			if s.isAdmin(r) {
				// The admin browsing a folder called "s"
				s.serveAdmin(files)(w, r)
				return
			}
			http.Error(w, "This link has expired or was revoked.", http.StatusNotFound)
			return
		}

		prefix := "/s/" + token
		root, err := s.files.OpenRoot(share.Path)
		if err != nil {
			http.Error(w, "The shared folder no longer exists.", http.StatusNotFound)
			return
		}
		defer root.Close()
		a := &access{
			root:       root,
			rootPath:   filepath.Join(s.filesPath, share.Path),
			prefix:     prefix,
			read:       share.Mode != "dropbox",
			write:      share.Mode != "read",
			partialDir: s.partialPath,
			showHidden: true,
			sandbox:    true,
			title:      share.Name,
			expires:    share.Expires,
		}
		if a.write {
			// Hand out the session cookie with the page already: the page
			// starts several uploads at once, which would otherwise each
			// start a session of their own. The session is only stored once
			// the guest created something.
			rel := strings.TrimPrefix(r.URL.Path, prefix)
			create := (r.Method == http.MethodGet && !strings.HasPrefix(rel, "/.well-known/")) ||
				(r.Method == http.MethodPut && strings.HasPrefix(rel, "/.well-known/upload/")) ||
				(r.Method == http.MethodPost && (rel == "/.well-known/upload" || rel == "/.well-known/mkdir"))
			a.session = s.guestSession(w, r, token, share, create)
		}
		if share.Mode == "dropbox" {
			// Drop box guests see only their batch folder, created on their
			// first upload
			shareRootPath := a.rootPath
			openBatch := func(create bool) error {
				batch := s.batch(root, a.session, create)
				if batch == "" {
					return errors.New("no upload folder")
				}
				batchRoot, err := root.OpenRoot(batch)
				if err != nil {
					return err
				}
				a.root, a.rootPath = batchRoot, filepath.Join(shareRootPath, batch)
				a.ensureRoot = nil
				return nil
			}
			a.root = nil
			a.ensureRoot = func() error { return openBatch(true) }
			openBatch(false)
			defer func() {
				if a.root != nil {
					a.root.Close()
				}
			}()
		}
		http.StripPrefix(prefix, files).ServeHTTP(w, withAccess(r, a))
	}
}

// The guest's session from its cookie. Without one, starts a new session if
// create is set, and else returns one that owns nothing.
func (s *shareServer) guestSession(w http.ResponseWriter, r *http.Request, token string, share shareRecord, create bool) *guestSession {
	if c, err := r.Cookie(sessionCookie); err == nil {
		s.mu.Lock()
		rec := s.state.Sessions[c.Value]
		s.mu.Unlock()
		// The cookie's path limits it to this share, but it may be left from
		// an earlier, revoked share of the same token. No record yet means
		// the guest started uploading without finishing anything.
		if rec == nil || rec.Share == token {
			return &guestSession{s, c.Value, token}
		}
	}
	if !create {
		return &guestSession{srv: s}
	}
	id := randomToken()
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookie,
		Value:    id,
		Path:     forwardedPrefix(r) + "/s/" + token + "/",
		Expires:  share.Expires,
		HttpOnly: true,
		Secure:   isHTTPS(r),
		SameSite: http.SameSiteLaxMode,
	})
	return &guestSession{s, id, token}
}

// The session's record, created if needed. nil if the share has too many
// sessions already. Requires s.mu.
func (g *guestSession) record() *sessionRecord {
	if rec := g.srv.state.Sessions[g.id]; rec != nil || g.id == "" {
		return rec
	}
	n := 0
	for _, rec := range g.srv.state.Sessions {
		if rec.Share == g.share {
			n++
		}
	}
	if n >= maxSessionsPerShare {
		util.Log.Error("Share %s has too many guest sessions", g.share)
		return nil
	}
	rec := &sessionRecord{Share: g.share, Owned: map[string]string{}}
	g.srv.state.Sessions[g.id] = rec
	return rec
}

// The drop box batch folder of a session, below the share's root. With
// create, creates it if needed, named after the time, e.g.
// "2026-11-24 11-42-07". Returns "" if there is none.
func (s *shareServer) batch(root *os.Root, g *guestSession, create bool) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.state.Sessions[g.id]
	if create {
		rec = g.record()
	}
	if rec == nil {
		return ""
	}
	if rec.Batch != "" {
		if info, err := root.Stat(rec.Batch); err == nil && info.IsDir() {
			return rec.Batch
		}
		// The admin moved it away. Start over.
		rec.Owned = map[string]string{}
	}
	if !create {
		return ""
	}
	name := time.Now().Format("2006-01-02 15-04-05")
	for i := 0; ; i++ {
		err := root.Mkdir(numberedName(name, i), 0755)
		if err == nil {
			rec.Batch = numberedName(name, i)
			if err := s.save(); err != nil {
				util.Log.Error("Failed to save state: %v", err)
			}
			return rec.Batch
		}
		if !errors.Is(err, fs.ErrExist) {
			util.Log.Error("Failed to create upload folder: %v", err)
			return ""
		}
	}
}

// Identifies one version of a file: "<size>/<mtime in ns>", "" for directories.
// Ownership ends when the fingerprint changes, e.g. when someone replaces
// the file, or deletes it and someone else uploads one of the same name.
func fingerprint(info fs.FileInfo) string {
	if info.IsDir() {
		return ""
	}
	return strconv.FormatInt(info.Size(), 10) + "/" + strconv.FormatInt(info.ModTime().UnixNano(), 10)
}

// Whether the session created rel and everything below it
func (g *guestSession) ownsTree(root *os.Root, rel string) bool {
	if root == nil {
		return false
	}
	g.srv.mu.Lock()
	owned := map[string]string{}
	if rec := g.srv.state.Sessions[g.id]; rec != nil {
		maps.Copy(owned, rec.Owned)
	}
	g.srv.mu.Unlock()
	if len(owned) == 0 {
		return false
	}
	result := true
	fs.WalkDir(root.FS(), rel, func(p string, d fs.DirEntry, err error) error {
		var info fs.FileInfo
		if err == nil {
			info, err = d.Info()
		}
		if fp, ok := owned[p]; err != nil || !ok || fp != fingerprint(info) {
			result = false
			return fs.SkipAll
		}
		return nil
	})
	return result
}

// Record that the session created rel
func (g *guestSession) add(root *os.Root, rel string) {
	info, err := root.Lstat(rel)
	if err != nil {
		return
	}
	g.update(func(owned map[string]string) { owned[rel] = fingerprint(info) })
}

func (g *guestSession) rename(from, to string) {
	g.update(func(owned map[string]string) {
		for p, fp := range owned {
			if p == from || strings.HasPrefix(p, from+"/") {
				delete(owned, p)
				owned[to+strings.TrimPrefix(p, from)] = fp
			}
		}
	})
}

func (g *guestSession) remove(rel string) {
	g.update(func(owned map[string]string) {
		for p := range owned {
			if p == rel || strings.HasPrefix(p, rel+"/") {
				delete(owned, p)
			}
		}
	})
}

func (g *guestSession) update(change func(owned map[string]string)) {
	g.srv.mu.Lock()
	defer g.srv.mu.Unlock()
	if rec := g.record(); rec != nil {
		change(rec.Owned)
		if err := g.srv.save(); err != nil {
			util.Log.Error("Failed to save state: %v", err)
		}
	}
}

// Everything the session created, in natural order
func (g *guestSession) ownedPaths() []string {
	g.srv.mu.Lock()
	defer g.srv.mu.Unlock()
	var paths []string
	if rec := g.srv.state.Sessions[g.id]; rec != nil {
		for p := range rec.Owned {
			paths = append(paths, p)
		}
	}
	sort.Slice(paths, func(i, j int) bool { return natsort.Compare(paths[i], paths[j]) })
	return paths
}

// Launch the share server, in the current directory.
func ServeShare(cmd *cobra.Command, args []string) {
	rotateAdmin, _ := cmd.Flags().GetBool("rotate-admin")
	s, err := openShareServer(".", rotateAdmin)
	if err != nil {
		util.Log.Error("Failed to set up share directory: %v", err)
		return
	}

	util.Log.Info("%s server starting, serving %s", "share", s.filesPath)
	util.Log.Info("Admin login: <this server's URL>/.well-known/admin/%s", s.state.AdminToken)
	runServer(cmd, s.handler())
}

func (s *shareServer) handler() http.Handler {
	files := NewFileHandler()
	m := http.NewServeMux()
	m.HandleFunc("GET /.well-known/admin/{token}", s.login)
	m.HandleFunc("GET /.well-known/shares", s.adminOnly(s.listShares))
	m.HandleFunc("POST /.well-known/shares", s.adminOnly(s.createShare))
	m.HandleFunc("DELETE /.well-known/shares/{token}", s.adminOnly(s.revokeShare))
	m.Handle("/s/{token}/", s.serveGuest(files))
	m.Handle("/", s.serveAdmin(files))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		if redirectCleanURLPath(w, r) {
			return
		}
		m.ServeHTTP(w, r)
	})
}
