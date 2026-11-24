package httpd

import (
	"net"
	"net/http"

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

// Wrap a HTTP handler to emit request logs using
// the logger in go.pberndt.com/iwebd/util.Log.
func WithHttpLogging(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := &statusCatcher{
			ResponseWriter: w,
			Flusher:        w.(http.Flusher),
			Status:         http.StatusOK,
		}
		h.ServeHTTP(s, r)

		remoteHost, _, _ := net.SplitHostPort(r.RemoteAddr)
		util.Log.Info("%s %d %s", remoteHost, s.Status, r.URL.Path)
	})
}
