package errorroutes

import (
	"io"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/zekihan/go-commons/web"
)

func SendErrorMessage(w http.ResponseWriter, r *http.Request, status int) {
	statusText := http.StatusText(status)
	contentType, body := "text/plain", statusText

	switch web.GetAcceptType(r) {
	case web.AcceptTypeHTML:
		contentType = "text/html; charset=utf-8"
		body = "<html><body><h1>" + strconv.Itoa(status) + " " + statusText + "</h1></body></html>"
	case web.AcceptTypeJSON:
		contentType = "application/json"
		body = `{"error": "` + statusText + `"}`
	case web.AcceptTypePlain, web.AcceptTypeNone:
	default:
	}

	w.Header().Add("Vary", "Accept")
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)

	// The status is committed. A failed write cannot be replaced with another response.
	_, err := io.WriteString(w, body)
	if err != nil {
		slog.ErrorContext(r.Context(), "Failed to write error response",
			slog.Int("httpCode", status),
			slog.Any("error", err),
		)
	}
}
