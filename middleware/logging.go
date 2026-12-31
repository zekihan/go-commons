package middleware

import (
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/zekihan/go-commons/internal/response"
	"github.com/zekihan/go-commons/utils"
)

var defaultSkippedPaths = []string{
	"/ping",
	"/health",
	"/ready",
	"/api/ping",
	"/api/health",
	"/api/ready",
}

func Logging(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if slices.Contains(defaultSkippedPaths, r.URL.Path) {
			handler.ServeHTTP(w, r)

			return
		}

		if path := r.URL.Path; strings.HasSuffix(path, "/favicon.ico") || path == "favicon.ico" {
			handler.ServeHTTP(w, r)

			return
		}

		ip, err := utils.GetIP(r)
		if err != nil {
			slog.ErrorContext(r.Context(), "Error getting IP: ", slog.Any("error", err))

			ip = "unknown"
		}

		start := time.Now()
		wrapped, stats := response.Track(w)
		handler.ServeHTTP(wrapped, r)
		slog.InfoContext(r.Context(), "HTTP request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			// Query names and values can contain credentials, even when malformed.
			slog.Bool("hasQuery", r.URL.RawQuery != "" || r.URL.ForceQuery),
			slog.String("ip", ip),
			slog.Int("status", stats.Code),
			slog.Int64("size", stats.Written),
			slog.Duration("duration", time.Since(start).Round(time.Millisecond)),
		)
	})
}
