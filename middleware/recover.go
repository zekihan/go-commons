package middleware

import (
	"log/slog"
	"net/http"

	"github.com/zekihan/go-commons/internal/response"
)

func RecoverHandler(next http.Handler) http.Handler {
	fn := func(w http.ResponseWriter, r *http.Request) {
		wrapped, stats := response.Track(w)

		defer func() {
			if err := recover(); err != nil {
				//nolint:err113,errorlint // net/http recognizes the exact panic value.
				if err == http.ErrAbortHandler {
					panic(err)
				}

				slog.ErrorContext(
					r.Context(),
					"Panic recovered in HTTP handler",
					slog.Any("error", err),
				)

				if stats.Committed {
					panic(http.ErrAbortHandler)
				}

				http.Error(
					w,
					http.StatusText(http.StatusInternalServerError),
					http.StatusInternalServerError,
				)
			}
		}()

		next.ServeHTTP(wrapped, r)
	}

	return http.HandlerFunc(fn)
}
