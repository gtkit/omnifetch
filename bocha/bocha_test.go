package bocha

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plexusone/omniserp"
	omniserpclient "github.com/plexusone/omniserp/client"

	json "github.com/gtkit/json/v2"
	"github.com/gtkit/omnifetch/internal"
)

func TestNew_Validation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{
			name:    "missing api key",
			cfg:     Config{},
			wantErr: "Config.APIKey",
		},
		{
			name:    "invalid base url",
			cfg:     Config{APIKey: "k", BaseURL: "ftp://api.bocha.cn"},
			wantErr: "Config.BaseURL",
		},
		{
			name:    "invalid freshness",
			cfg:     Config{APIKey: "k", Freshness: "yesterday"},
			wantErr: "Config.Freshness",
		},
		{
			name: "valid custom date range",
			cfg:  Config{APIKey: "k", BaseURL: "https://api.bochaai.com/v1/web-search", Freshness: "2026-01-01..2026-02-01"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			eng, err := New(tt.cfg)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("want error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if eng.GetName() != EngineName {
				t.Fatalf("want engine name %q, got %q", EngineName, eng.GetName())
			}
			if !slices.Equal(eng.GetSupportedTools(), []string{omniserpclient.OpSearch}) {
				t.Fatalf("unexpected supported tools: %v", eng.GetSupportedTools())
			}
		})
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvBaseURL, "")
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "Config.APIKey") {
		t.Fatalf("expected missing Config.APIKey error, got %v", err)
	}

	t.Setenv(EnvAPIKey, "test-bocha-key")
	t.Setenv(EnvBaseURL, "https://api.bochaai.com")
	eng, err := FromEnv()
	if err != nil {
		t.Fatalf("unexpected FromEnv error: %v", err)
	}
	if eng.endpoint != "https://api.bochaai.com/v1/web-search" {
		t.Fatalf("unexpected endpoint: %s", eng.endpoint)
	}
}

func TestEngine_Search_SuccessAndNormalization(t *testing.T) {
	t.Parallel()

	var gotReq searchRequest
	var gotPath string
	var gotAuth string

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"code": 200,
			"log_id": "log-1",
			"msg": null,
			"data": {
				"webPages": {
					"totalEstimatedMatches": 42,
					"value": [
						{
							"id": "item-1",
							"name": "Go 官方文档",
							"url": "https://go.dev/doc/",
							"displayUrl": "go.dev/doc",
							"snippet": "短 snippet",
							"summary": "详细正文摘要",
							"siteName": "Go Dev",
							"siteIcon": "https://go.dev/favicon.ico",
							"datePublished": "2026-02-01T00:00:00Z"
						},
						{
							"id": "item-2",
							"name": "Fallback Snippet",
							"url": "https://pkg.go.dev/net/http",
							"snippet": "无 summary 时回退到 snippet",
							"summary": ""
						}
					]
				}
			}
		}`))
	}))

	eng, err := New(Config{
		APIKey:     "bocha-secret",
		BaseURL:    "https://example.com",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	res, err := eng.Search(t.Context(), omniserp.SearchParams{
		Query:      "Go 并发编程",
		NumResults: 999, // 应当被 clamp 到 50
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}

	if gotPath != "/v1/web-search" {
		t.Fatalf("want path /v1/web-search, got %s", gotPath)
	}
	if gotAuth != "Bearer bocha-secret" {
		t.Fatalf("unexpected auth header: %q", gotAuth)
	}
	if gotReq.Count != MaxCount || !gotReq.Summary || gotReq.Freshness != DefaultFreshness {
		t.Fatalf("unexpected request payload: %+v", gotReq)
	}

	norm, ok := res.Data.(*omniserp.NormalizedSearchResult)
	if !ok {
		t.Fatalf("want *omniserp.NormalizedSearchResult, got %T", res.Data)
	}
	if len(norm.OrganicResults) != 2 {
		t.Fatalf("want 2 results, got %d", len(norm.OrganicResults))
	}

	first := norm.OrganicResults[0]
	if first.Position != 1 || first.Title != "Go 官方文档" || first.Snippet != "详细正文摘要" ||
		first.Domain != "Go Dev" || first.Date != "2026-02-01T00:00:00Z" {
		t.Fatalf("unexpected first normalized result: %+v", first)
	}

	second := norm.OrganicResults[1]
	if second.Position != 2 || second.Snippet != "无 summary 时回退到 snippet" || second.Domain != "pkg.go.dev" {
		t.Fatalf("unexpected second normalized result: %+v", second)
	}

	rawParsed, err := ParseRaw(res.Raw)
	if err != nil || rawParsed.Data.WebPages.Value[0].SiteIcon != "https://go.dev/favicon.ico" {
		t.Fatalf("ParseRaw failed or lost extended fields: %+v, err=%v", rawParsed, err)
	}
}

func TestEngine_Search_ErrorsAndRetries(t *testing.T) {
	t.Parallel()

	t.Run("empty query", func(t *testing.T) {
		t.Parallel()
		eng, err := New(Config{APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "   "}); !errors.Is(err, internal.ErrEmptyQuery) {
			t.Fatalf("want ErrEmptyQuery, got %v", err)
		}
	})

	t.Run("business code non-200", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":40010,"msg":"insufficient balance"}`))
		}))

		eng, err := New(Config{APIKey: "k", BaseURL: "https://example.com", HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		_, err = eng.Search(t.Context(), omniserp.SearchParams{Query: "test"})
		if err == nil {
			t.Fatal("expected business error")
		}
		if internal.StatusCodeFromError(err) != http.StatusOK || !strings.Contains(err.Error(), "insufficient balance") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("401 no retry and 500 retries", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			if r.URL.Query().Get("mode") == "401" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"code":401,"msg":"bad token"}`))
				return
			}
			if n == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"msg":"temp fail"}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"code":200,"data":{"webPages":{"value":[]}}}`))
		}))

		eng, err := New(Config{
			APIKey:         "k",
			BaseURL:        "https://example.com/v1/web-search",
			MaxRetries:     2,
			InitialBackoff: 5 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
			HTTPClient:     srv.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}

		if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "test"}); err != nil {
			t.Fatalf("expected 500 retry to succeed, got %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("want 2 calls, got %d", calls.Load())
		}
	})

	t.Run("4xx does not retry", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"msg":"forbidden"}`))
		}))

		eng, err := New(Config{
			APIKey:         "k",
			BaseURL:        "https://example.com",
			MaxRetries:     3,
			InitialBackoff: 5 * time.Millisecond,
			HTTPClient:     srv.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = eng.Search(t.Context(), omniserp.SearchParams{Query: "test"})
		if internal.StatusCodeFromError(err) != http.StatusForbidden || calls.Load() != 1 {
			t.Fatalf("want 403 with 1 attempt, got err=%v calls=%d", err, calls.Load())
		}
	})
}

func TestEngine_UnsupportedMethods(t *testing.T) {
	t.Parallel()

	eng, err := New(Config{APIKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	params := omniserp.SearchParams{Query: "test"}

	unsupported := []struct {
		name string
		call func() (*omniserp.SearchResult, error)
	}{
		{name: "SearchNews", call: func() (*omniserp.SearchResult, error) { return eng.SearchNews(ctx, params) }},
		{name: "SearchImages", call: func() (*omniserp.SearchResult, error) { return eng.SearchImages(ctx, params) }},
		{name: "SearchVideos", call: func() (*omniserp.SearchResult, error) { return eng.SearchVideos(ctx, params) }},
		{name: "SearchPlaces", call: func() (*omniserp.SearchResult, error) { return eng.SearchPlaces(ctx, params) }},
		{name: "SearchMaps", call: func() (*omniserp.SearchResult, error) { return eng.SearchMaps(ctx, params) }},
		{name: "SearchReviews", call: func() (*omniserp.SearchResult, error) { return eng.SearchReviews(ctx, params) }},
		{name: "SearchShopping", call: func() (*omniserp.SearchResult, error) { return eng.SearchShopping(ctx, params) }},
		{name: "SearchScholar", call: func() (*omniserp.SearchResult, error) { return eng.SearchScholar(ctx, params) }},
		{name: "SearchLens", call: func() (*omniserp.SearchResult, error) { return eng.SearchLens(ctx, params) }},
		{name: "SearchAutocomplete", call: func() (*omniserp.SearchResult, error) { return eng.SearchAutocomplete(ctx, params) }},
		{name: "ScrapeWebpage", call: func() (*omniserp.SearchResult, error) {
			return eng.ScrapeWebpage(ctx, omniserp.ScrapeParams{URL: "https://example.com"})
		}},
	}

	for _, tt := range unsupported {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := tt.call(); !errors.Is(err, ErrOperationNotSupported) {
				t.Fatalf("%s: want ErrOperationNotSupported, got %v", tt.name, err)
			}
		})
	}
}

func TestEngine_ConcurrentSearch(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"data":{"webPages":{"value":[{"name":"OK","url":"https://example.com","summary":"ok"}]}}}`))
	}))

	eng, err := New(Config{APIKey: "k", BaseURL: "https://example.com", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "go"}); err != nil {
				t.Errorf("concurrent search error: %v", err)
			}
		})
	}
	wg.Wait()
}
