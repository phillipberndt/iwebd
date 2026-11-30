package httpd

import (
	"io"
	"net"
	"net/http"
	"time"

	"go.pberndt.com/iwebd/util"
)

type statusCatcher struct {
	http.ResponseWriter
	http.Flusher
	Status int
}

// For http.ResponseController
func (r *statusCatcher) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (r *statusCatcher) WriteHeader(status int) {
	r.Status = status
	r.ResponseWriter.WriteHeader(status)
}

// A request body that fails after 30s without data, so that neither a
// connection that silently died nor one sending slowly on purpose holds its
// request forever
type idleTimeoutReader struct {
	io.ReadCloser
	rc *http.ResponseController
}

func (r idleTimeoutReader) Read(p []byte) (int, error) {
	r.rc.SetReadDeadline(time.Now().Add(30 * time.Second))
	return r.ReadCloser.Read(p)
}

// Wrap a HTTP handler to emit request logs using
// the logger in go.pberndt.com/iwebd/util.Log. Also limits how long reading
// the request body may stall, see idleTimeoutReader.
func WithHttpLogging(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := &statusCatcher{
			ResponseWriter: w,
			Flusher:        w.(http.Flusher),
			Status:         http.StatusOK,
		}
		r.Body = idleTimeoutReader{r.Body, http.NewResponseController(s)}
		h.ServeHTTP(s, r)

		remoteHost, _, _ := net.SplitHostPort(r.RemoteAddr)
		util.Log.Info("%s %d %s", remoteHost, s.Status, r.URL.Path)
	})
}
