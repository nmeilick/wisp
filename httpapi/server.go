package httpapi

import (
	"log/slog"
	"net/http"
	"time"

	"github.com/nmeilick/wisp/httpapi/local"
)

// MaxHeaderBytes bounds the request headers the wire API accepts (docs/api.md section 1.1).
const MaxHeaderBytes = 16 << 10

// NewServer returns an http.Server for h with the transport rules of the wire API: HTTP/1.1 only, headers of at most
// MaxHeaderBytes, a bound on slow request headers, and the peers of local listeners (package local) in every
// request's context. Serve it on a listener from package local, or on a TLS listener for network access.
func NewServer(h http.Handler, log *slog.Logger) *http.Server {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Server{
		Handler:           h,
		ConnContext:       local.ConnContext,
		MaxHeaderBytes:    MaxHeaderBytes,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		Protocols:         &protocols,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
}
