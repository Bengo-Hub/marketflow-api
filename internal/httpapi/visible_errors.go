package httpapi

import (
	"net/http"
	"strings"
)

// VisibleErrors sends a browser 424 (Failed Dependency) where a route answers 502. The proxy in
// front of the API replaces the body of a 502, so the reason a platform gave ("Meta said ...")
// never reached the page: on 2026-12-28 an owner saw only "The platform did not delete the
// campaign". Our own services, which call without an Origin header, still get the 502.
func VisibleErrors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") == "" || strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(&visibleWriter{ResponseWriter: w}, r)
	})
}

type visibleWriter struct{ http.ResponseWriter }

func (w *visibleWriter) WriteHeader(status int) {
	if status == http.StatusBadGateway {
		status = http.StatusFailedDependency
	}
	w.ResponseWriter.WriteHeader(status)
}

// Unwrap lets http.ResponseController reach the real writer (AllowLongWork, flushes).
func (w *visibleWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush keeps streamed answers working for handlers that ask for an http.Flusher.
func (w *visibleWriter) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }
