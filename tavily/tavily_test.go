package tavily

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
			cfg:     Config{APIKey: "k", BaseURL: "invalid-url"},
			wantErr: "Config.BaseURL",
		},
		{
			name:    "invalid search depth",
			cfg:     Config{APIKey: "k", SearchDepth: "deep"},
			wantErr: "Config.SearchDepth",
		},
		{
			name:    "invalid time range",
			cfg:     Config{APIKey: "k", TimeRange: "hour"},
			wantErr: "Config.TimeRange",
		},
		{
			name: "valid advanced config",
			cfg: Config{
				APIKey:         "k",
				BaseURL:        "https://api.tavily.com/search",
				SearchDepth:    "advanced",
				TimeRange:      "week",
				IncludeDomains: []string{"go.dev"},
				ExcludeDomains: []string{"spam.example"},
			},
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
			if eng.GetName() != EngineName || eng.GetVersion() != EngineVersion {
				t.Fatalf("unexpected name/version: %s %s", eng.GetName(), eng.GetVersion())
			}
			wantTools := []string{omniserpclient.OpSearch, omniserpclient.OpSearchNews}
			if !slices.Equal(eng.GetSupportedTools(), wantTools) {
				t.Fatalf("unexpected supported tools: %v", eng.GetSupportedTools())
			}
		})
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvBaseURL, "")
	t.Setenv(EnvSearchDepth, "")
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "Config.APIKey") {
		t.Fatalf("expected missing Config.APIKey error, got %v", err)
	}

	t.Setenv(EnvAPIKey, "tvly-key")
	t.Setenv(EnvBaseURL, "https://proxy.example.com")
	t.Setenv(EnvSearchDepth, "advanced")

	eng, err := FromEnv()
	if err != nil {
		t.Fatalf("unexpected FromEnv error: %v", err)
	}
	if eng.endpoint != "https://proxy.example.com/search" || eng.searchDepth != "advanced" {
		t.Fatalf("unexpected env config: endpoint=%s depth=%s", eng.endpoint, eng.searchDepth)
	}
}

func TestEngine_SearchAndSearchNews(t *testing.T) {
	t.Parallel()

	var gotPayload map[string]any
	var gotAuth string

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotPayload); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"query": "Go 1.27",
			"answer": "Go 1.27 introduces generic methods and stdlib uuid.",
			"response_time": 0.42,
			"results": [
				{
					"title": "Go 1.27 Release Notes",
					"url": "https://go.dev/doc/go1.27",
					"content": "Release summary of Go 1.27.",
					"score": 0.98,
					"published_date": "2026-08-01"
				}
			]
		}`))
	}))

	eng, err := New(Config{
		APIKey:         "tvly-secret",
		BaseURL:        "https://example.com",
		SearchDepth:    "advanced",
		TimeRange:      "month",
		IncludeDomains: []string{"go.dev"},
		HTTPClient:     srv.Client(),
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	// 1. 测试 Search（general）
	res, err := eng.Search(t.Context(), omniserp.SearchParams{
		Query:      "Go 1.27",
		NumResults: 50, // clamp 到 19（0 < x < 20）
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}
	if gotAuth != "Bearer tvly-secret" {
		t.Fatalf("unexpected Authorization: %q", gotAuth)
	}
	if gotPayload["topic"] != "general" || gotPayload["search_depth"] != "advanced" ||
		gotPayload["time_range"] != "month" || gotPayload["include_answer"] != true {
		t.Fatalf("unexpected request payload: %+v", gotPayload)
	}
	if maxRes, ok := gotPayload["max_results"].(float64); !ok || int(maxRes) != MaxResults {
		t.Fatalf("want max_results=%d, got %v", MaxResults, gotPayload["max_results"])
	}

	norm, ok := res.Data.(*omniserp.NormalizedSearchResult)
	if !ok {
		t.Fatalf("want *omniserp.NormalizedSearchResult, got %T", res.Data)
	}
	if norm.AnswerBox == nil || !strings.Contains(norm.AnswerBox.Answer, "Go 1.27") {
		t.Fatalf("expected AnswerBox, got %+v", norm.AnswerBox)
	}
	if len(norm.OrganicResults) != 1 || norm.OrganicResults[0].Title != "Go 1.27 Release Notes" {
		t.Fatalf("unexpected organic results: %+v", norm.OrganicResults)
	}

	parsedRaw, err := ParseRaw(res.Raw)
	if err != nil || len(parsedRaw.Results) != 1 || parsedRaw.Results[0].Score != 0.98 {
		t.Fatalf("ParseRaw failed: %+v, err=%v", parsedRaw, err)
	}

	// 2. 测试 SearchNews（topic=news）
	newsRes, err := eng.SearchNews(t.Context(), omniserp.SearchParams{
		Query:      "Go 1.27 news",
		NumResults: 5,
	})
	if err != nil {
		t.Fatalf("SearchNews failed: %v", err)
	}
	if gotPayload["topic"] != "news" {
		t.Fatalf("want topic=news, got %v", gotPayload["topic"])
	}
	newsNorm, ok := newsRes.Data.(*omniserp.NormalizedSearchResult)
	if !ok || len(newsNorm.NewsResults) != 1 || newsNorm.NewsResults[0].Source != "go.dev" {
		t.Fatalf("unexpected NewsResults: %+v", newsNorm)
	}
}

func TestEngine_ErrorsAndRetries(t *testing.T) {
	t.Parallel()

	t.Run("429 retries and 400 stops", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"detail":{"error":"rate limit exceeded"}}`))
				return
			}
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"detail":{"error":"invalid query"}}`))
		}))

		eng, err := New(Config{
			APIKey:         "k",
			BaseURL:        "https://example.com",
			MaxRetries:     2,
			InitialBackoff: 5 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
			HTTPClient:     srv.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = eng.Search(t.Context(), omniserp.SearchParams{Query: "test"})
		if err == nil {
			t.Fatal("expected error")
		}
		if calls.Load() != 2 {
			t.Fatalf("want 2 attempts (429 retry then 400 stop), got %d", calls.Load())
		}
		if internal.StatusCodeFromError(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "invalid query") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("empty query", func(t *testing.T) {
		t.Parallel()
		eng, err := New(Config{APIKey: "k"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Search(t.Context(), omniserp.SearchParams{}); !errors.Is(err, internal.ErrEmptyQuery) {
			t.Fatalf("want ErrEmptyQuery, got %v", err)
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

func TestEngine_Concurrent(t *testing.T) {
	t.Parallel()

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"query":"go","results":[{"title":"Go","url":"https://go.dev","content":"ok","score":0.9}]}`))
	}))

	eng, err := New(Config{APIKey: "k", BaseURL: "https://example.com", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "go"}); err != nil {
				t.Errorf("concurrent search failed: %v", err)
			}
		})
	}
	wg.Wait()
}
