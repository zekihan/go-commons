package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheckError_NoError(t *testing.T) {
	rec := httptest.NewRecorder()
	if CheckError(t.Context(), rec, nil, http.StatusBadRequest) {
		t.Error("expected false when err is nil")
	}

	if rec.Code != http.StatusOK {
		t.Errorf("expected status %d, got %d", http.StatusOK, rec.Code)
	}

	if rec.Body.Len() != 0 {
		t.Errorf("expected no writes, got %q", rec.Body.String())
	}
}

var errFail = errors.New("fail")

func TestCheckError_WithError(t *testing.T) {
	rec := httptest.NewRecorder()
	if !CheckError(t.Context(), rec, errFail, 418, "msg1", "msg2") {
		t.Error("expected true when err occurs")
	}

	if rec.Code != 418 {
		t.Errorf("expected status 418, got %d", rec.Code)
	}

	if rec.Body.String() != "fail\nmsg1\nmsg2\n" {
		t.Errorf("expected body %q, got %q", "fail\nmsg1\nmsg2\n", rec.Body.String())
	}
}

var errBadWrite = errors.New("bad write")

// badWriter Simulates Write failures.
type badWriter struct{ *httptest.ResponseRecorder }

func (b *badWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "trigger error") {
		return 0, errBadWrite
	}

	n, err := b.ResponseRecorder.Write(p)
	if err != nil {
		return 0, fmt.Errorf("failed to write bytes: %w", err)
	}

	return n, nil
}

func (b *badWriter) WriteString(s string) (int, error) {
	if strings.Contains(s, "trigger error") {
		return 0, errBadWrite
	}

	n, err := b.ResponseRecorder.WriteString(s)
	if err != nil {
		return 0, fmt.Errorf("failed to write string: %w", err)
	}

	return n, nil
}

func TestWrite_Positive(t *testing.T) {
	rec := httptest.NewRecorder()
	if Write(t.Context(), rec, []byte("hello")) {
		t.Error("expected false on successful write")
	}

	if rec.Code != http.StatusOK || rec.Body.String() != "hello" {
		t.Errorf("got code %d body %q", rec.Code, rec.Body.String())
	}
}

func TestWrite_Error(t *testing.T) {
	bad := &badWriter{httptest.NewRecorder()}
	if !Write(t.Context(), bad, []byte("trigger error")) {
		t.Error("expected true on write error")
	}

	if bad.Code != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", bad.Code)
	}

	if bad.Body.String() != "bad write\nfailed to write string\n" {
		t.Errorf("expected %q, got %q", "bad write\nfailed to write string\n", bad.Body.String())
	}
}

func TestWriteString_Positive(t *testing.T) {
	rec := httptest.NewRecorder()
	if WriteString(t.Context(), rec, "world") {
		t.Error("expected false on successful writeString")
	}

	if rec.Code != http.StatusOK || rec.Body.String() != "world" {
		t.Errorf("got code %d body %q", rec.Code, rec.Body.String())
	}
}

func TestWriteString_Error(t *testing.T) {
	bad := &badWriter{httptest.NewRecorder()}
	if !WriteString(t.Context(), bad, "trigger error") {
		t.Error("expected true on writeString error")
	}

	if bad.Code != http.StatusInternalServerError {
		t.Errorf("expected 500, got %d", bad.Code)
	}

	if bad.Body.String() != "bad write\nfailed to write string\n" {
		t.Errorf("expected %q, got %q", "bad write\nfailed to write string\n", bad.Body.String())
	}
}

type partialWriter struct{ *httptest.ResponseRecorder }

func (pw *partialWriter) Write(data []byte) (int, error) {
	return pw.WriteString(string(data))
}

func (pw *partialWriter) WriteString(data string) (int, error) {
	var writeErr error

	if pw.Body.Len() == 0 {
		data = data[:min(len(data), 2)]
		writeErr = errBadWrite
	}

	n, err := pw.ResponseRecorder.WriteString(data)
	if err != nil {
		return n, fmt.Errorf("record test response: %w", err)
	}

	return n, writeErr
}

func TestWrite_PartialError(t *testing.T) {
	const payload = `{"ok":true}`

	tests := []struct {
		write func(context.Context, http.ResponseWriter) bool
		name  string
	}{
		{
			name: "bytes",
			write: func(ctx context.Context, w http.ResponseWriter) bool {
				return Write(ctx, w, []byte(payload))
			},
		},
		{
			name: "string",
			write: func(ctx context.Context, w http.ResponseWriter) bool {
				return WriteString(ctx, w, payload)
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writer := &partialWriter{httptest.NewRecorder()}
			writer.Header().Set("Content-Type", "application/json")

			if !test.write(t.Context(), writer) {
				t.Fatal("expected true on partial write error")
			}

			if got := writer.Body.String(); got != payload[:2] {
				t.Errorf("expected only the written prefix %q, got %q", payload[:2], got)
			}
		})
	}
}

type committedWriter struct {
	http.ResponseWriter

	err    error
	writes int
}

func (writer *committedWriter) Write([]byte) (int, error) {
	writer.writes++

	return 0, writer.err
}

func TestWriteDoesNotRetryCommittedResponses(t *testing.T) {
	for _, writeErr := range []error{
		http.ErrBodyNotAllowed, http.ErrHijacked, http.ErrHandlerTimeout, http.ErrContentLength,
	} {
		t.Run(writeErr.Error(), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writer := &committedWriter{
				ResponseWriter: recorder,
				err:            fmt.Errorf("write: %w", writeErr),
			}

			if !Write(t.Context(), writer, []byte("response")) {
				t.Fatal("expected write failure")
			}

			if writer.writes != 1 || recorder.Code == http.StatusInternalServerError {
				t.Error("attempted an error response after commitment")
			}
		})
	}
}

func TestWriteString_ContentLengthError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "2")

		if !WriteString(r.Context(), w, "hello") {
			t.Error("expected true on Content-Length overflow")
		}

		if got := w.Header().Get("Content-Length"); got != "2" {
			t.Errorf("expected original Content-Length of 2, got %q", got)
		}
	}))
	defer server.Close()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodHead, server.URL, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}

	err = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
}
