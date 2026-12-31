// Package response tracks HTTP response state for middleware.
package response

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"

	"github.com/felixge/httpsnoop"
)

// IsCommittedError reports write errors that rule out sending a fallback response
// even when the writer accepted zero bytes.
func IsCommittedError(err error) bool {
	return errors.Is(err, http.ErrContentLength) || errors.Is(err, http.ErrBodyNotAllowed) ||
		errors.Is(err, http.ErrHijacked) || errors.Is(err, http.ErrHandlerTimeout)
}

// Stats describes the response so far. Code defaults to 200 until a final status is sent.
type Stats struct {
	Code      int
	Written   int64
	Committed bool
}

// Track preserves the writer's optional interfaces and records the first
// final status, including implicit success on a write or flush.
func Track(w http.ResponseWriter) (http.ResponseWriter, *Stats) {
	stats := &Stats{Code: http.StatusOK}
	wrapped := httpsnoop.Wrap(w, httpsnoop.Hooks{
		WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
			return func(code int) {
				if !stats.Committed &&
					(code >= http.StatusOK || code == http.StatusSwitchingProtocols) {
					stats.Code = code
					stats.Committed = true
				}

				next(code)
			}
		},
		Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
			return func(data []byte) (int, error) {
				stats.Committed = true
				written, err := next(data)
				stats.Written += int64(written)

				return written, err
			}
		},
		WriteString: func(next httpsnoop.WriteStringFunc) httpsnoop.WriteStringFunc {
			return func(data string) (int, error) {
				stats.Committed = true
				written, err := next(data)
				stats.Written += int64(written)

				return written, err
			}
		},
		ReadFrom: func(next httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
			return func(src io.Reader) (int64, error) {
				// A panic during the copy may follow a partial write. An empty
				// or failed source can return without touching the response.
				committed := stats.Committed
				stats.Committed = true
				written, err := next(src)
				stats.Written += written

				if written == 0 && !IsCommittedError(err) {
					stats.Committed = committed
				}

				return written, err
			}
		},
		Flush: func(next httpsnoop.FlushFunc) httpsnoop.FlushFunc {
			return func() { stats.Committed = true; next() }
		},
		FlushError: func(next httpsnoop.FlushErrorFunc) httpsnoop.FlushErrorFunc {
			return func() error {
				stats.Committed = true

				return next()
			}
		},
		Hijack: func(next httpsnoop.HijackFunc) httpsnoop.HijackFunc {
			return func() (net.Conn, *bufio.ReadWriter, error) {
				conn, rw, err := next()
				if err == nil {
					stats.Committed = true
				}

				return conn, rw, err
			}
		},
	})

	return wrapped, stats
}
