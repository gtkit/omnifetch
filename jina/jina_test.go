package jina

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

	"github.com/gtkit/omnifetch/internal"
)

func TestNew_Validation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cfg     Config
		wantErr string
	}{
		{name: "missing api key", cfg: Config{}, wantErr: "Config.APIKey"},
		{name: "invalid search base url", cfg: Config{APIKey: "k", BaseURL: "ftp://s.jina.ai"}, wantErr: "Config.BaseURL"},
		{name: "invalid reader base url", cfg: Config{APIKey: "k", ReaderBaseURL: "bad"}, wantErr: "Config.ReaderBaseURL"},
		{name: "valid config", cfg: Config{APIKey: "k"}},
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
			if eng.GetName() != EngineName || eng.GetVersion() != EngineVersion {
				t.Fatalf("unexpected name/version: %s %s", eng.GetName(), eng.GetVersion())
			}
			wantTools := []string{omniserpclient.OpSearch, omniserpclient.OpScrapeWebpage}
			if !slices.Equal(eng.GetSupportedTools(), wantTools) {
				t.Fatalf("unexpected tools: %v", eng.GetSupportedTools())
			}
		})
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv(EnvAPIKey, "")
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "Config.APIKey") {
		t.Fatalf("expected Config.APIKey error, got %v", err)
	}

	t.Setenv(EnvAPIKey, "jina_test_key")
	t.Setenv(EnvBaseURL, "https://s.custom.example")
	t.Setenv(EnvReaderBaseURL, "https://r.custom.example")

	eng, err := FromEnv()
	if err != nil {
		t.Fatalf("unexpected FromEnv error: %v", err)
	}
	if eng.searchBaseURL != "https://s.custom.example" || eng.readerBaseURL != "https://r.custom.example" {
		t.Fatalf("unexpected env urls: %s %s", eng.searchBaseURL, eng.readerBaseURL)
	}
}

func TestEngine_Search_FormatsAndSnippetRules(t *testing.T) {
	t.Parallel()

	t.Run("data.results object format and query escaping", func(t *testing.T) {
		t.Parallel()

		var gotRequestURI string
		var gotAccept string
		var gotAuth string

		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotRequestURI = r.RequestURI
			gotAccept = r.Header.Get("Accept")
			gotAuth = r.Header.Get("Authorization")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"code": 200,
				"data": {
					"results": [
						{
							"title": "短描述补充",
							"url": "https://go.dev/doc",
							"description": "短描述",
							"content": "正文补充内容说明"
						},
						{
							"title": "无描述回退正文",
							"url": "https://pkg.go.dev",
							"description": "",
							"content": "仅正文内容"
						},
						{
							"title": "超额条数应被截断",
							"url": "https://example.com/3",
							"description": "第三条"
						}
					]
				},
				"usage": {"tokens": 350}
			}`))
		}))

		eng, err := New(Config{
			APIKey:     "jina-secret",
			BaseURL:    "http://example.com",
			HTTPClient: srv.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := eng.Search(t.Context(), omniserp.SearchParams{
			Query:      "Go 语言",
			NumResults: 2,
		})
		if err != nil {
			t.Fatalf("Search failed: %v", err)
		}

		if !strings.HasPrefix(gotRequestURI, "/Go%20%E8%AF%AD%E8%A8%80") {
			t.Fatalf("expected URL-escaped RequestURI, got %q", gotRequestURI)
		}
		if gotAccept != "application/json" || gotAuth != "Bearer jina-secret" {
			t.Fatalf("unexpected headers: accept=%q auth=%q", gotAccept, gotAuth)
		}

		norm, ok := res.Data.(*omniserp.NormalizedSearchResult)
		if !ok {
			t.Fatalf("want *omniserp.NormalizedSearchResult, got %T", res.Data)
		}
		if len(norm.OrganicResults) != 2 {
			t.Fatalf("want 2 results after NumResults truncation, got %d", len(norm.OrganicResults))
		}
		if norm.OrganicResults[0].Snippet != "短描述 - 正文补充内容说明" {
			t.Fatalf("unexpected supplemented snippet: %q", norm.OrganicResults[0].Snippet)
		}
		if norm.OrganicResults[1].Snippet != "仅正文内容" {
			t.Fatalf("unexpected fallback snippet: %q", norm.OrganicResults[1].Snippet)
		}

		rawParsed, err := ParseSearchRaw(res.Raw)
		if err != nil || rawParsed.Usage == nil || rawParsed.Usage.Tokens != 350 {
			t.Fatalf("ParseSearchRaw failed: %+v, err=%v", rawParsed, err)
		}
	})

	t.Run("data array compatible format", func(t *testing.T) {
		t.Parallel()

		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{
				"code": 200,
				"data": [
					{"title": "Array Item", "url": "https://example.com/a", "description": "` + strings.Repeat("长描述文本", 20) + `", "content": "不会追加"}
				]
			}`))
		}))

		eng, err := New(Config{APIKey: "k", BaseURL: "https://example.com", HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}
		res, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "array"})
		if err != nil {
			t.Fatalf("Search failed: %v", err)
		}
		norm := res.Data.(*omniserp.NormalizedSearchResult)
		if len(norm.OrganicResults) != 1 || strings.Contains(norm.OrganicResults[0].Snippet, "不会追加") {
			t.Fatalf("unexpected long description behavior: %+v", norm.OrganicResults)
		}
	})
}

func TestEngine_ScrapeWebpage(t *testing.T) {
	t.Parallel()

	var gotPath string
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("missing Accept: application/json")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"code": 200,
			"data": {
				"title": "Example Domain",
				"url": "https://example.org/docs",
				"description": "Example page",
				"content": "# Example Domain\n\nMarkdown body.",
				"usage": {"tokens": 120}
			}
		}`))
	}))

	eng, err := New(Config{
		APIKey:        "k",
		ReaderBaseURL: "https://reader.example.com",
		HTTPClient:    srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := eng.ScrapeWebpage(t.Context(), omniserp.ScrapeParams{URL: "https://example.org/docs"})
	if err != nil {
		t.Fatalf("ScrapeWebpage failed: %v", err)
	}
	if gotPath != "/https://example.org/docs" {
		t.Fatalf("unexpected scrape request path: %q", gotPath)
	}

	scraped, ok := res.Data.(*ScrapeResult)
	if !ok {
		t.Fatalf("want *ScrapeResult, got %T", res.Data)
	}
	if scraped.Title != "Example Domain" || !strings.Contains(scraped.Content, "# Example Domain") ||
		scraped.Usage == nil || scraped.Usage.Tokens != 120 {
		t.Fatalf("unexpected scrape result: %+v", scraped)
	}

	if _, err := eng.ScrapeWebpage(t.Context(), omniserp.ScrapeParams{URL: "not-a-url"}); err == nil {
		t.Fatal("expected invalid scrape URL error")
	}
}

func TestEngine_RateLimitBackoffAndUnsupported(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) < 3 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"rate limit 100 RPM"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"data":{"results":[{"title":"OK","url":"https://go.dev","description":"ok"}]}}`))
	}))

	eng, err := New(Config{
		APIKey:         "k",
		BaseURL:        "http://example.com",
		MaxRetries:     3,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     15 * time.Millisecond,
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "  "}); !errors.Is(err, internal.ErrEmptyQuery) {
		t.Fatalf("want ErrEmptyQuery, got %v", err)
	}

	if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "rate limit"}); err != nil {
		t.Fatalf("expected 429 backoff to succeed, got %v", err)
	}
	if attempts.Load() != 3 {
		t.Fatalf("want 3 attempts, got %d", attempts.Load())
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
		_, _ = w.Write([]byte(`{"code":200,"data":{"results":[{"title":"OK","url":"https://go.dev","description":"ok"}]}}`))
	}))

	eng, err := New(Config{
		APIKey:     "k",
		BaseURL:    "http://example.com",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "concurrent"}); err != nil {
				t.Errorf("concurrent search error: %v", err)
			}
		})
	}
	wg.Wait()
}
