package httpd

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"go.pberndt.com/iwebd/util"
)

// What the client of one request may do, and where.
type access struct {
	// Directory the client sees as "/". All paths below are relative to it,
	// slash-separated, "." for the root itself.
	root *os.Root
	// Absolute path of root, to move finished uploads into it.
	rootPath string

	// Upload, create folders, rename and delete.
	write bool
	// Inject the live reload script into HTML files.
	liveReload bool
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

// Whether the client may rename or delete rel, including everything below it.
func (a *access) mayModify(rel string) bool {
	if !a.write || rel == "." {
		return false
	}
	return true
}

// Absolute path of directory rel, for the one operation os.Root can't do:
// moving a finished upload into place. Fails if a symlink leads out of the
// root.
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

// Where to keep the unfinished upload for rel: a hidden file next to it,
// ".<hash>.iwebd-partial". key distinguishes different files uploaded to the
// same name. create makes the directory it goes in.
func (a *access) partialPath(rel, key string, create bool) (string, error) {
	name := shortHash(a.rootPath, rel, key)
	dir := path.Dir(rel)
	if create {
		if err := a.root.MkdirAll(dir, 0755); err != nil {
			return "", err
		}
	}
	dirAbs, err := a.absDir(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dirAbs, "."+name+partialSuffix), nil
}

// Move a finished upload from partial to rel.
func (a *access) place(partial, rel string) error {
	dir := path.Dir(rel)
	if err := a.root.MkdirAll(dir, 0755); err != nil {
		return err
	}
	dirAbs, err := a.absDir(dir)
	if err != nil {
		return err
	}
	return os.Rename(partial, filepath.Join(dirAbs, path.Base(rel)))
}

// Listing entry for rel, e.g.
//
//	{Name: "IMG 1.jpg", Link: "IMG%201.jpg", Icon: "/.well-known/icons/image-jpeg.png",
//	 Annotation: "2.10 MiB", Dir: false, Modifiable: true}
func (a *access) fragment(rel string, info fs.FileInfo) fileContentsFragment {
	headerGetter := func() []byte {
		var header [512]byte
		fp, err := a.root.Open(rel)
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
