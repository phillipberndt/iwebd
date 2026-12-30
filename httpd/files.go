package httpd

import (
	"archive/tar"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"facette.io/natsort"

	"go.pberndt.com/iwebd/util"
)

// Hidden partial uploads untouched for this long are removed when their
// directory is listed (http mode), or at startup (share mode).
const partialMaxAge = 7 * 24 * time.Hour

// Partial uploads currently being written to, so that a client retrying a
// chunk while its earlier attempt still runs can't interleave the two.
var uploadsInProgress sync.Map

// Uploads completed in the last hour, by partial path, so that a client that
// missed the reply to its last chunk is told it is done instead of starting over
var recentUploads sync.Map

type recentUpload struct {
	status uploadStatus
	time   time.Time
}

// Handler for file access, with what a request may do taken from its access.
//
// Endpoints, relative to access.prefix:
//
//	GET  /<path>                          file, or directory listing
//	GET  /.well-known/archive/<dir>       tar of dir
//	POST /.well-known/archive/<dir>       tar of the form's "name" entries in dir
//	GET  /.well-known/upload/<path>?size=&mtime=           {"offset": 123}: bytes received so far
//	PUT  /.well-known/upload/<path>?size=&mtime=&offset=   append body, see uploadChunk
//	POST /.well-known/upload              multipart form upload (no JavaScript)
//	POST /.well-known/mkdir               path=<new dir>
//	POST /.well-known/rename              path=<old>&name=<new base name>
//	POST /.well-known/delete              path=<file or dir>
type fileHandler struct {
	*http.ServeMux
}

func (h *fileHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if redirectCleanURLPath(w, r) {
		return
	}
	h.ServeMux.ServeHTTP(w, r)
}

func NewFileHandler() *fileHandler {
	m := http.NewServeMux()
	m.HandleFunc("/.well-known/icons/", ServeIcon)
	m.HandleFunc("/.well-known/archive/", archive)
	m.HandleFunc("/.well-known/upload/", uploadChunk)
	m.HandleFunc("POST /.well-known/upload", uploadForm)
	m.HandleFunc("POST /.well-known/mkdir", mkdir)
	m.HandleFunc("POST /.well-known/rename", rename)
	m.HandleFunc("POST /.well-known/delete", remove)
	m.HandleFunc("/", serve)
	return &fileHandler{ServeMux: m}
}

func shortHash(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:8])
}

func randomToken() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	out, _ := json.Marshal(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(out)
}

// A field of a URL-encoded POST body. Unlike r.PostFormValue, never parses
// multipart bodies, whose files Go would spool to temporary files that it
// fails to remove for requests replaced by withAccess.
func formValue(r *http.Request, key string) string {
	r.ParseForm()
	return r.PostForm.Get(key)
}

// Stat rel, or fail if there is no root, as for a drop box guest that has not
// uploaded yet
func statFile(root *os.Root, rel string) (fs.FileInfo, error) {
	if root == nil {
		return nil, fs.ErrNotExist
	}
	return root.Stat(rel)
}

// Hex SHA-256 of the regular file rel, "" if it can't be read
func fileSHA256(root *os.Root, rel string) string {
	f, err := openFile(root, rel)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))
}

func forbidden(w http.ResponseWriter) {
	http.Error(w, "Forbidden", http.StatusForbidden)
}

// Serve a file or directory listing
func serve(w http.ResponseWriter, r *http.Request) {
	a := accessOf(r)
	if !a.read {
		if a.session != nil && strings.Trim(r.URL.Path, "/") == "" {
			renderDropBox(w, a)
			return
		}
		http.NotFound(w, r)
		return
	}
	rel, ok := cleanRel(r.URL.Path)
	if !ok {
		http.Error(w, "Request for invalid path", http.StatusBadRequest)
		return
	}
	f, err := openFile(a.root, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || (!info.IsDir() && strings.HasSuffix(r.URL.Path, "/")) {
		http.NotFound(w, r)
		return
	}

	if info.IsDir() {
		if !strings.HasSuffix(r.URL.Path, "/") {
			// Relative, so that this works below a share's prefix, and with
			// "./" so that a colon in the name isn't read as URL scheme
			w.Header().Set("Location", "./"+url.PathEscape(path.Base(r.URL.Path))+"/")
			w.WriteHeader(http.StatusTemporaryRedirect)
			return
		}
		index, err := openFile(a.root, path.Join(rel, "index.html"))
		if !a.indexHTML || err != nil {
			listDirectory(w, a, rel, f)
			return
		}
		defer index.Close()
		f = index
		if info, err = f.Stat(); err != nil {
			http.NotFound(w, r)
			return
		}
	}

	var content io.ReadSeeker = f
	if a.liveReload && strings.HasSuffix(info.Name(), ".html") {
		content = EmbedLiveReload(f)
		w.Header().Set("Cache-Control", "no-cache")
	}
	if a.sandbox {
		w.Header().Set("Content-Security-Policy", "sandbox")
	}
	http.ServeContent(w, r, info.Name(), info.ModTime(), content)
}

func listDirectory(w http.ResponseWriter, a *access, rel string, dir *os.File) {
	// os.File.ReadDir, unlike Readdir, does not fail entirely at the first
	// entry we are not allowed to stat(2).
	entries, err := dir.ReadDir(-1)
	if err != nil {
		http.Error(w, "Can not read directory", http.StatusInternalServerError)
		return
	}
	var infos []fs.FileInfo
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			util.Log.Info("Can not read %s: %v", e.Name(), err)
			continue
		}
		if !a.showHidden && e.Name()[0] == '.' {
			if strings.HasSuffix(e.Name(), partialSuffix) && time.Since(info.ModTime()) > partialMaxAge {
				a.root.Remove(path.Join(rel, e.Name()))
			}
			continue
		}
		infos = append(infos, info)
	}
	sort.Slice(infos, func(i, j int) bool {
		if infos[i].IsDir() != infos[j].IsDir() {
			return infos[i].IsDir()
		}
		return natsort.Compare(infos[i].Name(), infos[j].Name())
	})
	var files []fileContentsFragment
	for _, info := range infos {
		files = append(files, a.fragment(path.Join(rel, info.Name()), info))
	}

	dirName := "/"
	if rel != "." {
		dirName = "/" + rel + "/"
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Other sites must not frame it, to trick clicks on delete
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Write([]byte(renderDirectoryIndexPage(a, dirName, files, false)))
}

// The drop box page: upload, plus the files this guest uploaded
func renderDropBox(w http.ResponseWriter, a *access) {
	var files []fileContentsFragment
	if a.root != nil {
		for _, rel := range a.session.ownedPaths() {
			info, err := a.root.Stat(rel)
			if err != nil || info.IsDir() || !a.session.ownsTree(a.root, rel) {
				continue
			}
			f := a.fragment(rel, info)
			f.Name = rel
			files = append(files, f)
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Other sites must not frame it, to trick clicks on delete
	w.Header().Set("X-Frame-Options", "SAMEORIGIN")
	w.Write([]byte(renderDirectoryIndexPage(a, "/", files, true)))
}

// Generate a TAR archive for a directory, or for the entries named in a POST
// form's "name" fields
func archive(w http.ResponseWriter, r *http.Request) {
	a := accessOf(r)
	if !a.read {
		http.NotFound(w, r)
		return
	}
	dir, ok := cleanRel(strings.TrimPrefix(r.URL.Path, "/.well-known/archive"))
	if !ok {
		http.Error(w, "Request for invalid path", http.StatusBadRequest)
		return
	}
	r.ParseForm()
	names := r.PostForm["name"]
	if len(names) == 0 {
		names = []string{"."}
	}
	archiveName := path.Base(dir)
	if dir == "." {
		archiveName = "directory"
	}

	w.Header().Set("Content-Type", "application/tar")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(archiveName+".tar"))

	fsys := a.root.FS()
	archiveWriter := tar.NewWriter(w)
	for _, name := range names {
		start, ok := cleanRel(path.Join(dir, name))
		if !ok {
			continue
		}
		fs.WalkDir(fsys, start, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				util.Log.Info("Error copying %s: %v", p, err)
				return nil
			}
			if strings.HasSuffix(p, partialSuffix) {
				return nil
			}
			// Stat, unlike d.Info(), follows symlinks (within the root)
			info, err := fs.Stat(fsys, p)
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
			header, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return nil
			}
			header.Name = p
			if dir != "." {
				header.Name = strings.TrimPrefix(p, dir+"/")
			}
			f, err := fsys.Open(p)
			if err != nil {
				util.Log.Info("Error copying %s: %v", p, err)
				return nil
			}
			defer f.Close()
			archiveWriter.WriteHeader(header)
			io.Copy(archiveWriter, f)
			return nil
		})
	}
	archiveWriter.Close()
}

// Reply of uploadChunk, e.g.
//
//	{"offset": 8388608}
//	{"offset": 0, "exists": true}
//	{"offset": 12345678, "path": "photos/a (1).jpg", "file": {...}, "top": {...}}
type uploadStatus struct {
	// Bytes the server has
	Offset int64 `json:"offset"`
	// Once complete: where the file ended up
	Path string `json:"path,omitempty"`
	// Once complete: listing entry for the file
	File *fileContentsFragment `json:"file,omitempty"`
	// Once complete: listing entry for what contains the file in the
	// ?base= directory, e.g. the folder of a folder upload
	Top *fileContentsFragment `json:"top,omitempty"`
	// GET without progress: a file of the same name and size exists already
	Exists bool `json:"exists,omitempty"`
}

// Resumable upload of one file.
//
// The file is identified by its target path and the size and mtime query
// parameters. GET returns the bytes received so far. PUT with ?offset= equal
// to that appends the request body. Once all bytes are there the file is moved
// into place. A mismatching offset gets 409 with the actual offset.
//
// If a file of the same name and size exists already, GET says so. GET with
// ?sha256= of the file then answers as for a completed upload if the
// existing file has the same contents, so that it needn't be sent again.
func uploadChunk(w http.ResponseWriter, r *http.Request) {
	a := accessOf(r)
	if !a.write {
		forbidden(w)
		return
	}
	q := r.URL.Query()
	rel, ok := cleanRel(strings.TrimPrefix(r.URL.Path, "/.well-known/upload/"))
	size, err := strconv.ParseInt(q.Get("size"), 10, 64)
	if !ok || rel == "." || err != nil || size < 0 {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodPut {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	partial, err := a.partialPath(rel, shortHash(q.Get("size"), q.Get("mtime")), r.Method == http.MethodPut)
	if r.Method == http.MethodGet && errors.Is(err, fs.ErrNotExist) {
		// The target directory doesn't exist yet
		writeJSON(w, http.StatusOK, uploadStatus{})
		return
	}
	if err != nil {
		util.Log.Error("Failed to prepare upload to %s: %v", rel, err)
		http.Error(w, "Failed to prepare upload", http.StatusInternalServerError)
		return
	}
	if v, ok := recentUploads.Load(partial); ok && a.root != nil {
		status := v.(recentUpload).status
		if info, err := a.root.Stat(status.Path); err == nil && info.Size() == size {
			writeJSON(w, http.StatusOK, status)
			return
		}
	}

	var offset int64
	if info, err := os.Stat(partial); err == nil {
		offset = info.Size()
	}
	if r.Method == http.MethodGet {
		status := uploadStatus{Offset: offset}
		if info, err := statFile(a.root, rel); offset == 0 && err == nil && info.Mode().IsRegular() && info.Size() == size {
			status.Exists = true
			if want := q.Get("sha256"); want != "" && want == fileSHA256(a.root, rel) {
				status = uploadStatus{Offset: size, Path: rel}
				f := a.fragment(rel, info)
				status.File = &f
				if base, ok := cleanRel(q.Get("base")); ok {
					status.Top = a.topFragment(base, rel)
				}
			}
		}
		writeJSON(w, http.StatusOK, status)
		return
	}
	if _, busy := uploadsInProgress.LoadOrStore(partial, true); busy {
		writeJSON(w, http.StatusConflict, uploadStatus{Offset: offset})
		return
	}
	defer uploadsInProgress.Delete(partial)
	if info, err := os.Stat(partial); err == nil {
		offset = info.Size()
	}
	if q.Get("offset") != strconv.FormatInt(offset, 10) {
		writeJSON(w, http.StatusConflict, uploadStatus{Offset: offset})
		return
	}
	var disk syscall.Statfs_t
	if syscall.Statfs(filepath.Dir(partial), &disk) == nil && uint64(size-offset) > disk.Bavail*uint64(disk.Bsize) {
		http.Error(w, "Not enough disk space", http.StatusInsufficientStorage)
		return
	}

	handle, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0644)
	if err != nil {
		http.Error(w, "Couldn't open file for writing", http.StatusInternalServerError)
		return
	}
	// Bytes received before a connection drops are kept, the client resumes after them
	n, err := io.Copy(handle, io.LimitReader(r.Body, size-offset+1))
	offset += n
	if err == nil && offset == size {
		err = handle.Sync()
	}
	if cerr := handle.Close(); err == nil {
		err = cerr
	}
	if offset > size {
		os.Remove(partial)
		http.Error(w, "More data than announced", http.StatusBadRequest)
		return
	}
	if err != nil {
		http.Error(w, "Failed to write file", http.StatusInternalServerError)
		return
	}
	if offset < size {
		writeJSON(w, http.StatusOK, uploadStatus{Offset: offset})
		return
	}

	final, err := a.place(partial, rel)
	if err != nil {
		util.Log.Error("Failed to store upload to %s: %v", rel, err)
		http.Error(w, "Failed to store file", http.StatusInternalServerError)
		return
	}
	util.Log.Info("Uploaded a file to %s", final)
	status := uploadStatus{Offset: offset, Path: final}
	if info, err := a.root.Stat(final); err == nil {
		f := a.fragment(final, info)
		status.File = &f
	}
	if base, ok := cleanRel(q.Get("base")); ok {
		status.Top = a.topFragment(base, final)
	}
	recentUploads.Range(func(k, v any) bool {
		if time.Since(v.(recentUpload).time) > time.Hour {
			recentUploads.Delete(k)
		}
		return true
	})
	recentUploads.Store(partial, recentUpload{status, time.Now()})
	writeJSON(w, http.StatusOK, status)
}

// Multipart form upload, for browsers without JavaScript. Expects a "path"
// field with the target directory, followed by "file" fields.
func uploadForm(w http.ResponseWriter, r *http.Request) {
	a := accessOf(r)
	if !a.write {
		forbidden(w)
		return
	}
	reader, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	part, err := reader.NextPart()
	if err != nil || part.FormName() != "path" {
		http.Error(w, "Invalid request", http.StatusBadRequest)
		return
	}
	dirBytes, _ := io.ReadAll(io.LimitReader(part, 4096))
	dir, ok := cleanRel(string(dirBytes))
	if !ok {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}

	var fileList []fileContentsFragment
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, "Invalid request", http.StatusBadRequest)
			return
		}
		if part.FormName() != "file" || part.FileName() == "" {
			continue
		}
		rel, ok := cleanRel(path.Join(dir, path.Base(part.FileName())))
		if !ok || rel == "." {
			http.Error(w, "Invalid path", http.StatusBadRequest)
			return
		}
		partial, err := a.partialPath(rel, randomToken(), true)
		if err != nil {
			http.Error(w, "Failed to prepare upload", http.StatusInternalServerError)
			return
		}
		handle, err := os.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			http.Error(w, "Couldn't open file for writing", http.StatusInternalServerError)
			return
		}
		_, err = io.Copy(handle, part)
		if err == nil {
			err = handle.Sync()
		}
		if cerr := handle.Close(); err == nil {
			err = cerr
		}
		var final string
		if err == nil {
			final, err = a.place(partial, rel)
		}
		if err != nil {
			os.Remove(partial)
			http.Error(w, "Failed to write file", http.StatusInternalServerError)
			return
		}
		util.Log.Info("Uploaded a file to %s", final)
		if top := a.topFragment(dir, final); top != nil {
			fileList = append(fileList, *top)
		}
	}

	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, http.StatusOK, fileList)
		return
	}
	target := a.prefix + "/"
	if dir != "." {
		target += dir + "/"
	}
	w.Header().Set("Location", (&url.URL{Path: target}).String())
	w.WriteHeader(http.StatusSeeOther)
}

func mkdir(w http.ResponseWriter, r *http.Request) {
	a := accessOf(r)
	if !a.write {
		forbidden(w)
		return
	}
	rel, ok := cleanRel(formValue(r, "path"))
	if !ok || rel == "." {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}
	if err := a.writableRoot(); err != nil {
		http.Error(w, "Failed to create folder", http.StatusServiceUnavailable)
		return
	}
	if err := a.root.Mkdir(rel, 0755); err != nil {
		if errors.Is(err, fs.ErrExist) {
			http.Error(w, "Already exists", http.StatusConflict)
		} else {
			http.Error(w, "Failed to create folder", http.StatusInternalServerError)
		}
		return
	}
	if a.session != nil {
		a.session.add(a.root, rel)
	}
	util.Log.Info("Created folder %s", rel)
	info, err := a.root.Stat(rel)
	if err != nil {
		http.Error(w, "Failed to create folder", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, a.fragment(rel, info))
}

// Rename within the same directory. Never replaces an existing file.
func rename(w http.ResponseWriter, r *http.Request) {
	a := accessOf(r)
	if !a.write {
		forbidden(w)
		return
	}
	rel, ok := cleanRel(formValue(r, "path"))
	name := formValue(r, "name")
	if !ok || name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		http.Error(w, "Invalid name", http.StatusBadRequest)
		return
	}
	if !a.mayModify(rel) {
		forbidden(w)
		return
	}
	target := path.Join(path.Dir(rel), name)
	if _, err := a.root.Lstat(target); err == nil {
		http.Error(w, "Already exists", http.StatusConflict)
		return
	}
	if err := a.root.Rename(rel, target); err != nil {
		http.Error(w, "Failed to rename", http.StatusInternalServerError)
		return
	}
	if a.session != nil {
		a.session.rename(rel, target)
	}
	util.Log.Info("Renamed %s to %s", rel, target)
	info, err := a.root.Stat(target)
	if err != nil {
		http.Error(w, "Failed to rename", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, a.fragment(target, info))
}

// Delete a file, or a directory with everything in it
func remove(w http.ResponseWriter, r *http.Request) {
	a := accessOf(r)
	if !a.write {
		forbidden(w)
		return
	}
	rel, ok := cleanRel(formValue(r, "path"))
	if !ok {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}
	if !a.mayModify(rel) {
		forbidden(w)
		return
	}
	if err := a.root.RemoveAll(rel); err != nil {
		http.Error(w, "Failed to delete", http.StatusInternalServerError)
		return
	}
	if a.session != nil {
		a.session.remove(rel)
	}
	util.Log.Info("Deleted %s", rel)
	w.WriteHeader(http.StatusNoContent)
}
