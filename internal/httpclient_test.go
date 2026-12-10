package internal

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClient_DoJSON_SuccessAndHeaders(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("unexpected Authorization: %q", got)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	srv.Start()

	client := NewClient(HTTPConfig{
		Provider: "test",
		Timeout:  2 * time.Second,
	})

	body, status, err := client.DoJSON(
		t.Context(),
		http.MethodPost,
		srv.URL,
		map[string]string{"Authorization": "Bearer secret"},
		[]byte(`{"query":"go"}`),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("want status 200, got %d", status)
	}
	if string(body) != `{"ok":true}` {
		t.Fatalf("unexpected body: %s", body)
	}
}

func TestClient_DoJSON_RetryAndNoRetry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		statuses     []int
		retryAfter   string
		maxRetries   int
		wantErr      bool
		wantAttempts int32
		wantStatus   int
	}{
		{
			name:         "5xx retries and succeeds",
			statuses:     []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusOK},
			maxRetries:   2,
			wantErr:      false,
			wantAttempts: 3,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "429 retries with Retry-After and succeeds",
			statuses:     []int{http.StatusTooManyRequests, http.StatusOK},
			retryAfter:   "0",
			maxRetries:   2,
			wantErr:      false,
			wantAttempts: 2,
			wantStatus:   http.StatusOK,
		},
		{
			name:         "401 does not retry",
			statuses:     []int{http.StatusUnauthorized, http.StatusOK},
			maxRetries:   3,
			wantErr:      true,
			wantAttempts: 1,
			wantStatus:   http.StatusUnauthorized,
		},
		{
			name:         "400 does not retry",
			statuses:     []int{http.StatusBadRequest},
			maxRetries:   2,
			wantErr:      true,
			wantAttempts: 1,
			wantStatus:   http.StatusBadRequest,
		},
		{
			name:         "5xx exhausts retries",
			statuses:     []int{http.StatusInternalServerError, http.StatusInternalServerError, http.StatusInternalServerError},
			maxRetries:   2,
			wantErr:      true,
			wantAttempts: 3,
			wantStatus:   http.StatusInternalServerError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			var attempts atomic.Int32
			srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				idx := int(attempts.Add(1)) - 1
				status := tt.statuses[min(idx, len(tt.statuses)-1)]
				if status == http.StatusTooManyRequests && tt.retryAfter != "" {
					w.Header().Set("Retry-After", tt.retryAfter)
				}
				w.WriteHeader(status)
				if status >= 400 {
					_, _ = w.Write([]byte(`{"msg":"upstream error"}`))
					return
				}
				_, _ = w.Write([]byte(`{"ok":true}`))
			}))

			client := NewClient(HTTPConfig{
				Provider:       "test",
				Timeout:        5 * time.Second,
				MaxRetries:     tt.maxRetries,
				InitialBackoff: 5 * time.Millisecond,
				MaxBackoff:     20 * time.Millisecond,
				HTTPClient:     srv.Client(),
			})

			_, status, err := client.DoJSON(t.Context(), http.MethodGet, srv.URL, nil, nil)
			if (err != nil) != tt.wantErr {
				t.Fatalf("wantErr=%v, got err=%v", tt.wantErr, err)
			}
			if got := attempts.Load(); got != tt.wantAttempts {
				t.Fatalf("want attempts=%d, got %d", tt.wantAttempts, got)
			}
			if status != tt.wantStatus {
				t.Fatalf("want status=%d, got %d", tt.wantStatus, status)
			}
			if tt.wantErr && StatusCodeFromError(err) != tt.wantStatus {
				t.Fatalf("StatusCodeFromError=%d, want %d", StatusCodeFromError(err), tt.wantStatus)
			}
		})
	}
}

func TestClient_DoJSON_SizeLimits(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(strings.Repeat("a", 128)))
	}))

	client := NewClient(HTTPConfig{
		Provider:         "test",
		MaxRequestBytes:  16,
		MaxResponseBytes: 64,
		MaxRetries:       2,
		HTTPClient:       srv.Client(),
	})

	_, _, err := client.DoJSON(t.Context(), http.MethodPost, srv.URL, nil, []byte(strings.Repeat("x", 32)))
	if !errors.Is(err, ErrRequestTooLarge) {
		t.Fatalf("want ErrRequestTooLarge, got %v", err)
	}

	_, _, err = client.DoJSON(t.Context(), http.MethodGet, srv.URL, nil, nil)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("want ErrResponseTooLarge, got %v", err)
	}
}

func TestClient_DoJSON_ContextCancelDuringBackoff(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"message":"rate limited"}`))
	}))

	client := NewClient(HTTPConfig{
		Provider:       "jina",
		Timeout:        5 * time.Second,
		MaxRetries:     3,
		InitialBackoff: time.Second,
		MaxBackoff:     5 * time.Second,
		HTTPClient:     srv.Client(),
	})

	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, status, err := client.DoJSON(ctx, http.MethodGet, srv.URL, nil, nil)
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("want status 429, got %d", status)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("backoff did not abort promptly on context cancel: %s", time.Since(start))
	}
}

func TestClient_DoJSON_Concurrent(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))

	client := NewClient(HTTPConfig{Provider: "concurrent", Timeout: 2 * time.Second, HTTPClient: srv.Client()})
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			body, status, err := client.DoJSON(t.Context(), http.MethodGet, srv.URL, nil, nil)
			if err != nil {
				t.Errorf("concurrent request failed: %v", err)
				return
			}
			if status != http.StatusOK || string(body) != `{"ok":true}` {
				t.Errorf("unexpected response: status=%d body=%s", status, body)
			}
		})
	}
	wg.Wait()
}

func TestExtractErrorMessage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "empty", body: "", want: ""},
		{name: "bocha msg", body: `{"code":400,"msg":"invalid query"}`, want: "invalid query"},
		{name: "tavily detail error", body: `{"detail":{"error":"Invalid API key"}}`, want: "Invalid API key"},
		{name: "plain text", body: "  bad gateway  ", want: "bad gateway"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := ExtractErrorMessage([]byte(tt.body)); got != tt.want {
				t.Errorf("want %q, got %q", tt.want, got)
			}
		})
	}
}

func TestAPIError_AndRetryAfter(t *testing.T) {
	t.Parallel()

	rootErr := errors.New("root cause")
	apiErr := &APIError{
		Provider:   "bocha",
		StatusCode: http.StatusBadRequest,
		Code:       "40001",
		Message:    "invalid param",
		Err:        rootErr,
	}
	if !errors.Is(apiErr, rootErr) {
		t.Fatal("APIError.Unwrap did not expose rootErr")
	}
	if got := apiErr.Error(); got != "bocha: HTTP 400 (code=40001): invalid param: root cause" {
		t.Fatalf("unexpected Error(): %q", got)
	}
	if got := MessageFromError(apiErr); got != "invalid param" {
		t.Fatalf("unexpected MessageFromError: %q", got)
	}
	if got := (&APIError{}).Error(); got != "omnifetch: unknown error" {
		t.Fatalf("unexpected zero APIError.Error(): %q", got)
	}
	if StatusCodeFromError(rootErr) != 0 || MessageFromError(rootErr) != "" {
		t.Fatal("expected zero values for non-APIError")
	}

	if d := parseRetryAfter("3"); d != 3*time.Second {
		t.Fatalf("want 3s, got %s", d)
	}
	future := time.Now().Add(2 * time.Second).UTC().Format(http.TimeFormat)
	if d := parseRetryAfter(future); d <= 0 || d > 3*time.Second {
		t.Fatalf("unexpected http time Retry-After: %s", d)
	}
	if d := parseRetryAfter("invalid"); d != 0 {
		t.Fatalf("want 0 for invalid Retry-After, got %s", d)
	}
}
