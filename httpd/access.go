package httpd

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"go.pberndt.com/iwebd/util"
)

// What the client of one request may do, and where.
//
// http mode uses one fixed access for all requests. share mode derives it per
// request, from the admin cookie or from the share token in the URL.
type access struct {
	// Directory the client sees as "/". All paths below are relative to it,
	// slash-separated, "." for the root itself. nil for a drop box guest
	// that has not uploaded anything yet.
	root *os.Root
	// Absolute path of root, to move finished uploads into it.
	rootPath string
	// URL path that root is served at: "" in http mode and for the share
	// admin, "/s/<token>" for share guests.
	prefix string

	// Download and list files.
	read bool
	// Upload, create folders, rename and delete.
	write bool
	// Create and revoke share links.
	admin bool

	// Directory for unfinished uploads, which are named "<owner>-<hash>",
	// owner being the share's token or "admin". "" keeps them as hidden
	// files next to their target, ".<hash>.iwebd-partial".
	partialDir string
	// List dotfiles.
	showHidden bool
	// Serve index.html instead of the directory listing, where present.
	indexHTML bool
	// Inject the live reload script into HTML files.
	liveReload bool
	// Serve files with "Content-Security-Policy: sandbox", so that scripts
	// in uploaded HTML can't act as this site, e.g. with the admin's cookie.
	sandbox bool

	// Name of "/" in the breadcrumbs, e.g. "root" or the share's name.
	title string
	// When the share link stops working, for share guests. Zero otherwise.
	expires time.Time
	// Non-nil for share guests with write access. Guests never overwrite
	// existing files, and can only rename and delete what they created.
	session *guestSession
	// For drop box guests without upload folder (and so root nil): creates
	// it and sets root. Called by writes.
	ensureRoot func() error
}

const partialSuffix = ".iwebd-partial"

type accessKey struct{}

func withAccess(r *http.Request, a *access) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), accessKey{}, a))
}

func accessOf(r *http.Request) *access {
	return r.Context().Value(accessKey{}).(*access)
}

// Wrap a handler to serve all requests with access a.
func WithFixedAccess(h http.Handler, a *access) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, withAccess(r, a))
	})
}

// Open a regular file or directory. Refuses anything else, like FIFOs, which
// would block the request forever.
func openFile(root *os.Root, rel string) (*os.File, error) {
	info, err := root.Stat(rel)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return nil, fs.ErrNotExist
	}
	return root.Open(rel)
}

// Clean a client supplied path, e.g. "/foo/bar/", into one relative to
// access.root, e.g. "foo/bar". "" and "/" become ".". Returns false for paths
// leaving the root, e.g. "../foo".
func cleanRel(p string) (string, bool) {
	p = strings.Trim(p, "/")
	if p == "" {
		return ".", true
	}
	p = path.Clean(p)
	return p, filepath.IsLocal(p)
}

// redirectCleanURLPath replaces the canonical redirect performed by net/http
// ServeMux with a Temporary Redirect. ServeMux otherwise returns a cached
// 301 for dot segments and duplicate slashes, including on upload requests.
func redirectCleanURLPath(w http.ResponseWriter, r *http.Request) bool {
	cleaned := path.Clean(r.URL.Path)
	if strings.HasSuffix(r.URL.Path, "/") && cleaned != "/" {
		cleaned += "/"
	}
	if strings.Contains(r.URL.Path, "/../") &&
		strings.HasPrefix(cleaned, "/s/") &&
		strings.Count(strings.Trim(cleaned, "/"), "/") == 1 {
		cleaned += "/"
	}
	if cleaned == r.URL.Path {
		return false
	}
	u := *r.URL
	u.Path = cleaned
	u.RawPath = ""
	http.Redirect(w, r, u.RequestURI(), http.StatusTemporaryRedirect)
	return true
}

// Whether the client may rename or delete rel, including everything below it.
func (a *access) mayModify(rel string) bool {
	if !a.write || rel == "." {
		return false
	}
	return a.session == nil || a.session.ownsTree(a.root, rel)
}

// Make sure root is set, for writes.
func (a *access) writableRoot() error {
	if a.root == nil && a.ensureRoot != nil {
		return a.ensureRoot()
	}
	return nil
}

// Create directory rel and its parents. Guests own the directories this creates.
func (a *access) mkdirAll(rel string) error {
	if a.session == nil {
		return a.root.MkdirAll(rel, 0755)
	}
	p := "."
	for _, c := range strings.Split(rel, "/") {
		p = path.Join(p, c)
		if p == "." {
			continue
		}
		err := a.root.Mkdir(p, 0755)
		if err == nil {
			a.session.add(a.root, p)
		} else if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return nil
}

// Absolute path of directory rel, for the one operation os.Root can't do:
// moving a finished upload in from the partial directory. Fails if a symlink
// leads out of the root.
func (a *access) absDir(rel string) (string, error) {
	rootAbs, err := filepath.EvalSymlinks(a.rootPath)
	if err != nil {
		return "", err
	}
	dirAbs, err := filepath.EvalSymlinks(filepath.Join(rootAbs, rel))
	if err != nil {
		return "", err
	}
	if dirAbs != rootAbs && !strings.HasPrefix(dirAbs, rootAbs+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is outside of the served directory", rel)
	}
	return dirAbs, nil
}

// Where to keep the unfinished upload for rel. key distinguishes different
// files uploaded to the same name. create makes the directory it goes in.
func (a *access) partialPath(rel, key string, create bool) (string, error) {
	session := ""
	if a.session != nil {
		session = a.session.id
	}
	name := shortHash(a.prefix, a.rootPath, session, rel, key)
	if a.partialDir != "" {
		owner := strings.TrimPrefix(a.prefix, "/s/")
		if owner == "" {
			owner = "admin"
		}
		return filepath.Join(a.partialDir, owner+"-"+name), nil
	}
	dir := path.Dir(rel)
	if create {
		if err := a.mkdirAll(dir); err != nil {
			return "", err
		}
	}
	dirAbs, err := a.absDir(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dirAbs, "."+name+partialSuffix), nil
}

// Move a finished upload from partial to rel. Returns where it ended up:
// guests never overwrite, so for them an existing "a.jpg" makes this "a (1).jpg".
func (a *access) place(partial, rel string) (string, error) {
	if err := a.writableRoot(); err != nil {
		return "", err
	}
	dir, name := path.Dir(rel), path.Base(rel)
	if err := a.mkdirAll(dir); err != nil {
		return "", err
	}
	dirAbs, err := a.absDir(dir)
	if err != nil {
		return "", err
	}
	if a.session == nil {
		return rel, os.Rename(partial, filepath.Join(dirAbs, name))
	}
	for i := 0; ; i++ {
		candidate := numberedName(name, i)
		err := os.Link(partial, filepath.Join(dirAbs, candidate))
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		os.Remove(partial)
		final := path.Join(dir, candidate)
		a.session.add(a.root, final)
		return final, nil
	}
}

// numberedName("a.jpg", 2) is "a (2).jpg"; i == 0 returns the name unchanged.
func numberedName(name string, i int) string {
	if i == 0 {
		return name
	}
	ext := path.Ext(name)
	if ext == name {
		ext = ""
	}
	return fmt.Sprintf("%s (%d)%s", strings.TrimSuffix(name, ext), i, ext)
}

// Listing entry for rel, e.g.
//
//	{Name: "IMG 1.jpg", Link: "IMG%201.jpg", Icon: "/.well-known/icons/image-jpeg.png",
//	 Annotation: "2.10 MiB", Dir: false, Modifiable: true}
func (a *access) fragment(rel string, info fs.FileInfo) fileContentsFragment {
	headerGetter := func() []byte {
		var header [512]byte
		fp, err := openFile(a.root, rel)
		if err != nil {
			return []byte{}
		}
		n, _ := fp.Read(header[:])
		fp.Close()
		return header[:n]
	}
	link := url.PathEscape(info.Name())
	annotation := util.SizeToHumanReadableSize(info.Size())
	if info.IsDir() {
		link += "/"
		annotation = ""
	}
	return fileContentsFragment{
		Name:       info.Name(),
		Link:       link,
		Icon:       getIconURI(info, headerGetter),
		Annotation: annotation,
		Dir:        info.IsDir(),
		Modifiable: a.mayModify(rel),
	}
}

// Listing entry for the item in directory base that rel is, or is in. E.g.
// for base "photos" and rel "photos/2024/a.jpg", the entry for "photos/2024".
// nil if rel is not below base.
func (a *access) topFragment(base, rel string) *fileContentsFragment {
	sub := rel
	if base != "." {
		var ok bool
		if sub, ok = strings.CutPrefix(rel, base+"/"); !ok {
			return nil
		}
	}
	first, _, _ := strings.Cut(sub, "/")
	top := path.Join(base, first)
	info, err := a.root.Stat(top)
	if err != nil {
		return nil
	}
	f := a.fragment(top, info)
	return &f
}
