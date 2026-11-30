package webdavd

import (
	"errors"
	"context"
	"net/http"
	"os"

	"golang.org/x/net/webdav"
)

var forbidden = errors.New("Forbidden")

// Refuse all methods that modify anything with 403, rather than with the
// assorted errors webdav.Handler derives from readOnlyDir's. Also covers LOCK,
// which readOnlyDir can't refuse.
func readOnlyHandler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET", "HEAD", "OPTIONS", "PROPFIND":
			h.ServeHTTP(w, r)
		default:
			http.Error(w, "Forbidden", http.StatusForbidden)
		}
	})
}

// A file system that only opens regular files and directories. Anything
// else, like a FIFO, would block the request forever.
type regularOnly struct {
	webdav.FileSystem
}

func (d regularOnly) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	if info, err := d.Stat(ctx, name); err == nil && !info.IsDir() && !info.Mode().IsRegular() {
		return nil, os.ErrNotExist
	}
	return d.FileSystem.OpenFile(ctx, name, flag, perm)
}

type readOnlyDir struct {
	webdav.Dir
}

func (d readOnlyDir) Mkdir(c context.Context, name string, perm os.FileMode) error {
	return forbidden
}

func (d readOnlyDir) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	if flag & (os.O_RDWR | os.O_WRONLY | os.O_CREATE | os.O_TRUNC | os.O_APPEND) != 0 {
		return nil, forbidden
	}
	return d.Dir.OpenFile(ctx, name, flag, perm)
}

func (d readOnlyDir) RemoveAll(ctx context.Context, name string) error {
	return forbidden
}

func (d readOnlyDir) Rename(ctx context.Context, oldName, newName string) error {
	return forbidden
}
