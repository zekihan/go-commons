package metrics

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func scrape(t *testing.T, registry *Registry) string {
	t.Helper()

	recorder := httptest.NewRecorder()
	registry.Handler().ServeHTTP(
		recorder,
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody),
	)

	if recorder.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", recorder.Code)
	}

	return recorder.Body.String()
}

func TestHandlerIncludesRuntimeAndProcessMetrics(t *testing.T) {
	registry := New()
	registry.Counter("app_jobs_total", Labels{"kind": "sync"}).Inc()

	body := scrape(t, registry)

	for _, want := range []string{
		`app_jobs_total{kind="sync"} 1`,
		"go_goroutines",
		"go_memstats_alloc_bytes",
		"process_resident_memory_bytes",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected scrape to contain %q", want)
		}
	}
}

func TestCounterGaugeHistogram(t *testing.T) {
	registry := New()

	counter := registry.Counter("app_jobs_total", Labels{"kind": "sync"})
	counter.Inc()
	counter.Add(2)

	if got := registry.Counter("app_jobs_total", Labels{"kind": "sync"}).Get(); got != 3 {
		t.Errorf("expected shared counter value 3, got %d", got)
	}

	gauge := registry.Gauge("app_queue_depth", nil)
	gauge.Set(7)
	gauge.Add(-2)

	if got := registry.Gauge("app_queue_depth", nil).Get(); got != 5 {
		t.Errorf("expected shared gauge value 5, got %v", got)
	}

	registry.Histogram("app_job_duration_seconds", nil).Observe(0.25)

	body := scrape(t, registry)
	for _, want := range []string{
		`app_jobs_total{kind="sync"} 3`,
		"app_queue_depth 5",
		"app_job_duration_seconds_bucket",
		"app_job_duration_seconds_count",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected scrape to contain %q, got:\n%s", want, body)
		}
	}
}

func TestCounterRejectsNegativeDelta(t *testing.T) {
	counter := New().Counter("jobs_total", nil)
	counter.Add(0)

	defer func() {
		if recover() == nil {
			t.Error("expected Add(-1) to panic")
		}

		if got := counter.Get(); got != 0 {
			t.Errorf("counter changed to %d after Add(-1)", got)
		}
	}()

	counter.Add(-1)
}

func TestPrometheusLabelEscaping(t *testing.T) {
	const prefix = "night\tshift\u00a0"

	registry := New()
	registry.Counter("jobs_total", Labels{"kind": prefix + "\"batch\"\n\\archive"}).Inc()

	var output strings.Builder
	registry.WritePrometheus(&output)

	want := `jobs_total{kind="` + prefix + `\"batch\"\n\\archive"} 1` + "\n"
	if got := output.String(); got != want {
		t.Fatalf("metrics output = %q, want %q", got, want)
	}
}

func TestInvalidNamesPanic(t *testing.T) {
	registry := New()

	for _, call := range []func(){
		func() { registry.Counter("bad-name", nil) },
		func() { registry.Counter("ok_total", Labels{"bad-label": "x"}) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("expected panic for invalid name")
				}
			}()

			call()
		}()
	}
}

func TestMiddlewareUsesServeMuxPattern(t *testing.T) {
	registry := New()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusCreated)
	})
	handler := registry.Middleware(mux)

	for range 2 {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequestWithContext(
			t.Context(), http.MethodGet, "/users/12345", http.NoBody,
		))

		if recorder.Code != http.StatusCreated {
			t.Fatalf("expected status 201, got %d", recorder.Code)
		}
	}

	body := scrape(t, registry)
	for _, want := range []string{
		`http_requests_total{method="GET",route="/users/{id}",status="201"} 2`,
		`http_request_duration_seconds_bucket{method="GET",route="/users/{id}",status="201"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected scrape to contain %q, got:\n%s", want, body)
		}
	}

	if strings.Contains(body, "/users/12345") {
		t.Error("raw path leaked into labels; cardinality is not bounded")
	}
}

func TestMiddlewareStripsServeMuxMethodWhitespace(t *testing.T) {
	for _, pattern := range []string{"GET   /users/{id}", "GET\t/users/{id}"} {
		t.Run(pattern, func(t *testing.T) {
			registry := New()
			mux := http.NewServeMux()
			mux.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) {})

			req := httptest.NewRequestWithContext(
				t.Context(),
				http.MethodGet,
				"/users/7",
				http.NoBody,
			)
			registry.Middleware(mux).ServeHTTP(httptest.NewRecorder(), req)

			labels := Labels{"method": http.MethodGet, "route": "/users/{id}", "status": "200"}
			if got := registry.Counter("http_requests_total", labels).Get(); got != 1 {
				t.Errorf("pattern %q: count for %v = %d, want 1", pattern, labels, got)
			}
		})
	}
}

func TestMiddlewareStatusCapture(t *testing.T) {
	registry := New()
	handler := registry.Middleware(http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			_, _ = writer.Write([]byte("ok")) // Implicit 200.
		},
	))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(
		t.Context(), http.MethodPost, "/anything/at/all", http.NoBody,
	))

	body := scrape(t, registry)

	want := `http_requests_total{method="POST",route="unknown",status="200"} 1`
	if !strings.Contains(body, want) {
		t.Errorf("expected scrape to contain %q, got:\n%s", want, body)
	}

	if strings.Contains(body, "/anything/at/all") {
		t.Error("unrouted raw path leaked into labels")
	}
}

func TestMiddlewareWithRoute(t *testing.T) {
	registry := New()
	handler := registry.MiddlewareWithRoute("/report/{id}", http.HandlerFunc(
		func(writer http.ResponseWriter, _ *http.Request) {
			writer.WriteHeader(http.StatusTeapot)
		},
	))

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequestWithContext(
		t.Context(), http.MethodGet, "/report/999", http.NoBody,
	))

	body := scrape(t, registry)

	want := `http_requests_total{method="GET",route="/report/{id}",status="418"} 1`
	if !strings.Contains(body, want) {
		t.Errorf("expected scrape to contain %q, got:\n%s", want, body)
	}
}

func TestListenAndServeStartupFailure(t *testing.T) {
	// A startup failure must release every goroutine even if the caller never cancels.
	synctest.Test(t, func(t *testing.T) {
		err := New().ListenAndServe(context.WithoutCancel(t.Context()), "missing-port")
		if err == nil {
			t.Fatal("expected a listen error")
		}
	})
}

func TestRunServerWaitsForShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		stopped := make(chan struct{})
		listen := func() error {
			cancel()
			<-stopped

			return http.ErrServerClosed
		}
		shutdown := func(ctx context.Context) error {
			close(stopped)
			<-ctx.Done()

			return ctx.Err()
		}

		start := time.Now()

		err := runServer(ctx, listen, shutdown)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("runServer error = %v, want shutdown timeout", err)
		}

		if elapsed := time.Since(start); elapsed != shutdownTimeout {
			t.Errorf("returned after %s, want %s", elapsed, shutdownTimeout)
		}
	})
}

func TestListenAndServe(t *testing.T) {
	registry := New()
	registry.Counter("app_ready_total", nil).Inc()

	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}

	addr := listener.Addr().String()
	_ = listener.Close()

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)

	go func() { done <- registry.ListenAndServe(ctx, addr) }()

	deadline := time.Now().Add(5 * time.Second)

	for {
		//nolint:noctx // Test probe; the client has no request-scoped context to reuse.
		response, getErr := http.Get("http://" + addr + "/metrics")
		if getErr == nil {
			body := make([]byte, 4096)
			count, _ := response.Body.Read(body)
			_ = response.Body.Close()

			if !strings.Contains(string(body[:count]), "app_ready_total 1") {
				t.Error("separate server did not serve registry metrics")
			}

			break
		}

		if time.Now().After(deadline) {
			t.Fatalf("metrics server never came up: %v", getErr)
		}

		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // Poll test server startup.
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Errorf("expected nil after cancel, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("server did not shut down after context cancellation")
	}
}

func TestMiddlewareBoundsUnknownMethods(t *testing.T) {
	registry := New()
	handler := registry.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

	request := httptest.NewRequestWithContext(t.Context(), "BREW", "/", http.NoBody)
	handler.ServeHTTP(httptest.NewRecorder(), request)

	var output strings.Builder
	registry.WritePrometheus(&output)

	want := `http_requests_total{method="other",route="unknown",status="200"} 1`
	if !strings.Contains(output.String(), want) {
		t.Fatalf("output missing %q:\n%s", want, output.String())
	}
}

type cloneKey struct{}

func TestCapturePatternSurvivesRequestCopies(t *testing.T) {
	registry := New()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/{id}", func(http.ResponseWriter, *http.Request) {})

	copying := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			next.ServeHTTP(
				writer,
				request.WithContext(context.WithValue(request.Context(), cloneKey{}, true)),
			)
		})
	}

	registry.Middleware(copying(CapturePattern(mux))).ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/users/7", http.NoBody),
	)
	registry.Middleware(copying(mux)).ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/users/7", http.NoBody),
	)

	body := scrape(t, registry)
	for _, want := range []string{
		`http_requests_total{method="GET",route="/users/{id}",status="200"} 1`,
		`http_requests_total{method="POST",route="unknown",status="405"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("expected scrape to contain %q, got:\n%s", want, body)
		}
	}
}

func TestRouteReportingDuringTimeout(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /report", func(http.ResponseWriter, *http.Request) {})

	for name, reporter := range map[string]http.Handler{
		"explicit": http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
			_ = WithRoute(request, "/report")
		}),
		"pattern": CapturePattern(mux),
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				registry := New()

				release := make(chan struct{})
				defer close(release)

				next := http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
					<-request.Context().Done()
					reporter.ServeHTTP(w, request)
					<-release
				})
				handler := registry.Middleware(http.TimeoutHandler(next, time.Second, "timeout"))
				recorder := httptest.NewRecorder()
				req := httptest.NewRequestWithContext(
					t.Context(),
					http.MethodGet,
					"/report",
					http.NoBody,
				)
				handler.ServeHTTP(recorder, req)

				if recorder.Code != http.StatusServiceUnavailable {
					t.Fatalf("status = %d, want timeout", recorder.Code)
				}

				// The timeout may be recorded before or after the route is available.
				var count uint64

				for _, route := range []string{"unknown", "/report"} {
					labels := Labels{"method": http.MethodGet, "route": route, "status": "503"}
					count += registry.Counter("http_requests_total", labels).Get()
				}

				if count != 1 {
					t.Fatalf("count for timed out request = %d, want 1", count)
				}
			})
		})
	}
}

func TestWithRouteInsideCopiesReachesMiddleware(t *testing.T) {
	registry := New()
	inner := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_ = WithRoute(request, "/report")
	})
	copying := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		inner.ServeHTTP(
			writer,
			request.WithContext(context.WithValue(request.Context(), cloneKey{}, true)),
		)
	})

	registry.Middleware(copying).ServeHTTP(
		httptest.NewRecorder(),
		httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/report?x=1", http.NoBody),
	)

	want := `http_requests_total{method="GET",route="/report",status="200"} 1`
	if body := scrape(t, registry); !strings.Contains(body, want) {
		t.Errorf("expected scrape to contain %q, got:\n%s", want, body)
	}
}
