package middleware

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/zekihan/go-commons/metrics"
)

type readerFromRecorder struct {
	*httptest.ResponseRecorder
}

func (rec readerFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	count, err := io.Copy(rec.ResponseRecorder, src)
	if err != nil {
		return count, fmt.Errorf("copy response: %w", err)
	}

	return count, nil
}

func TestLoggingAndMetricsUseCommittedStatus(t *testing.T) {
	for _, tc := range []struct {
		write  func(http.ResponseWriter)
		name   string
		status int
	}{
		{
			name:   "switching protocols",
			write:  func(w http.ResponseWriter) { w.WriteHeader(http.StatusSwitchingProtocols) },
			status: http.StatusSwitchingProtocols,
		},
		{
			name: "flush commits success",
			write: func(w http.ResponseWriter) {
				_ = http.NewResponseController(w).Flush()
				w.WriteHeader(http.StatusCreated)
			},
			status: http.StatusOK,
		},
		{
			name: "empty copy does not commit",
			write: func(w http.ResponseWriter) {
				_, _ = io.Copy(w, io.LimitReader(http.NoBody, 1))
				w.WriteHeader(http.StatusNoContent)
			},
			status: http.StatusNoContent,
		},
		{
			name: "source error before first byte",
			write: func(w http.ResponseWriter) {
				_, err := io.Copy(w, iotest.ErrReader(io.ErrUnexpectedEOF))
				if err != nil {
					w.WriteHeader(http.StatusBadGateway)
				}
			},
			status: http.StatusBadGateway,
		},
		{
			name: "mixed body writes",
			write: func(w http.ResponseWriter) {
				_, _ = io.WriteString(w, "first")
				_, _ = w.Write([]byte("second"))
				_, _ = io.Copy(w, io.LimitReader(strings.NewReader("third"), 5))
				w.WriteHeader(http.StatusCreated)
			},
			status: http.StatusOK,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer

			previous := slog.Default()

			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			registry := metrics.New()
			handler := registry.Middleware(Logging(http.HandlerFunc(
				func(w http.ResponseWriter, _ *http.Request) { tc.write(w) },
			)))
			rec := readerFromRecorder{httptest.NewRecorder()}
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
			handler.ServeHTTP(rec, req)

			if rec.Code != tc.status {
				t.Fatalf("response status = %d, want %d", rec.Code, tc.status)
			}

			var record struct {
				Status int `json:"status"`
				Size   int `json:"size"`
			}

			err := json.Unmarshal(logs.Bytes(), &record)
			if err != nil {
				t.Fatal(err)
			}

			if record.Status != rec.Code || record.Size != rec.Body.Len() {
				t.Errorf(
					"logged %+v, response status = %d, size = %d",
					record,
					rec.Code,
					rec.Body.Len(),
				)
			}

			status := strconv.Itoa(tc.status)

			labels := metrics.Labels{"method": http.MethodGet, "route": "unknown", "status": status}
			if count := registry.Counter("http_requests_total", labels).Get(); count != 1 {
				t.Errorf("count for HTTP %s = %d, want 1", status, count)
			}
		})
	}
}

func TestLogging_HandlerCalled(t *testing.T) {
	var logBuffer bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuffer, nil))) // capture logs in buffer

	called := false
	handler := Logging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true

		w.WriteHeader(http.StatusCreated)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/test", http.NoBody)
	req.RemoteAddr = "192.0.2.100:12345" // simulate a request from a specific IP
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if !called {
		t.Error("expected wrapped handler to be called")
	}

	if rr.Code != http.StatusCreated {
		t.Errorf("expected status 201, got %d", rr.Code)
	}

	logStr := logBuffer.String()
	checkLogs(t, logStr, http.MethodPost, "192.0.2.100", http.StatusCreated, "/test")

	if !strings.Contains(logStr, "hasQuery=false") {
		t.Errorf("expected absent query metadata, got %s", logStr)
	}
}

func TestLogging_HandlerCalled_IPUnknown(t *testing.T) {
	var logBuffer bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuffer, nil))) // capture logs in buffer

	called := false
	handler := Logging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true

		w.WriteHeader(http.StatusCreated)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/test", http.NoBody)
	req.RemoteAddr = "300.0.113.1:1234" // simulate invalid IP
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	if !called {
		t.Error("expected wrapped handler to be called")
	}

	if rr.Code != http.StatusCreated {
		t.Errorf("expected status %d, got %d", http.StatusCreated, rr.Code)
	}

	logStr := logBuffer.String()
	checkLogs(t, logStr, http.MethodPost, "unknown", http.StatusCreated, "/test")
}

func TestLogging_SkippedPaths(t *testing.T) {
	paths := []string{"/ping", "/health", "/ready", "/api/ping", "/api/health", "/api/ready"}

	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			var logBuffer bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuffer, nil)))

			called := false
			handler := Logging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true

				w.WriteHeader(http.StatusOK)
			}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, http.NoBody)
			req.RemoteAddr = "127.0.0.1:1234"
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if !called {
				t.Errorf("expected handler to be called for skipped path %s", path)
			}

			if strings.Contains(logBuffer.String(), "HTTP request") {
				t.Errorf(
					"expected no log entry for skipped path %s, got: %s",
					path,
					logBuffer.String(),
				)
			}
		})
	}
}

func TestLogging_Favicon(t *testing.T) {
	tests := []struct {
		path   string
		logged bool
	}{
		{path: "/favicon.ico", logged: false},
		{path: "/app/favicon.ico?v=1", logged: false},
		{path: "/app/custom-favicon.ico", logged: true},
		{path: "/app/favicon.ico/details", logged: true},
		{path: "/app/favicon.ico/", logged: true},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			var logBuffer bytes.Buffer

			previous := slog.Default()

			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuffer, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			handler := Logging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusAccepted)
			}))

			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, http.NoBody)
			rr := httptest.NewRecorder()
			handler.ServeHTTP(rr, req)

			if rr.Code != http.StatusAccepted {
				t.Errorf("expected status %d, got %d", http.StatusAccepted, rr.Code)
			}

			if got := strings.Contains(logBuffer.String(), "HTTP request"); got != tt.logged {
				t.Errorf("logged = %t, want %t, output: %s", got, tt.logged, logBuffer.String())
			}
		})
	}
}

func checkLogs(t *testing.T, logStr, method, ip string, status int, path string) {
	t.Helper()

	if !strings.Contains(logStr, method) {
		t.Errorf("expected log to contain method '%s', got %s", method, logStr)
	}

	if !strings.Contains(logStr, ip) {
		t.Errorf("expected log to contain IP '%s', got %s", ip, logStr)
	}

	if !strings.Contains(logStr, strconv.Itoa(status)) {
		t.Errorf("expected log to contain status '%d', got %s", status, logStr)
	}

	if !strings.Contains(logStr, path) {
		t.Errorf("expected log to contain path '%s', got %s", path, logStr)
	}
}

func TestLogging_QueryPrivacy(t *testing.T) {
	queries := []string{
		"apiKey=SECRET_SENTINEL",
		"api_key=SECRET_SENTINEL&APIKEY=SECOND_SENTINEL",
		"access_token=SECRET_SENTINEL&refreshToken=SECOND_SENTINEL",
		"code=SECRET_SENTINEL&authorization_code=SECOND_SENTINEL",
		"password=SECRET_SENTINEL&passwd=SECOND_SENTINEL&pwd=THIRD_SENTINEL",
		"%61piKey=%53ECRET_SENTINEL&apiKey=SECOND_SENTINEL",
		"apiKey=SECRET_SENTINEL;password=SECOND_SENTINEL&broken=%zz",
		"unexpected=SECRET_SENTINEL&SECRET_SENTINEL=value",
		"filter=unread&page=2",
		"",
	}

	for _, query := range queries {
		t.Run(query, func(t *testing.T) {
			var buffer bytes.Buffer

			previous := slog.Default()

			slog.SetDefault(slog.New(slog.NewJSONHandler(&buffer, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })

			request := httptest.NewRequestWithContext(
				t.Context(), http.MethodGet, "/reports?"+query, http.NoBody,
			)
			request.RemoteAddr = "192.0.2.1:1234"
			handler := Logging(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.RawQuery != query {
					t.Errorf("middleware changed the query: %q", r.URL.RawQuery)
				}

				w.WriteHeader(http.StatusAccepted)
			}))
			handler.ServeHTTP(httptest.NewRecorder(), request)

			logOutput := buffer.String()
			if strings.Contains(logOutput, "SENTINEL") || strings.Contains(logOutput, "unread") {
				t.Fatalf("query contents leaked into logs: %s", logOutput)
			}

			var record map[string]any

			err := json.Unmarshal(buffer.Bytes(), &record)
			if err != nil {
				t.Fatal(err)
			}

			if _, exists := record["query"]; exists {
				t.Error("raw query must not be logged")
			}

			if record["hasQuery"] != true {
				t.Error("expected query presence metadata, including an empty trailing query")
			}

			checkLogs(t, logOutput, http.MethodGet, "192.0.2.1", http.StatusAccepted, "/reports")
		})
	}
}
