package zhipu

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
	"unicode/utf8"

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
			cfg:     Config{APIKey: "k", BaseURL: "ftp://open.bigmodel.cn"},
			wantErr: "Config.BaseURL",
		},
		{
			name:    "invalid search engine",
			cfg:     Config{APIKey: "k", SearchEngine: "search_unknown"},
			wantErr: "Config.SearchEngine",
		},
		{
			name:    "invalid recency filter",
			cfg:     Config{APIKey: "k", SearchRecencyFilter: "lastHour"},
			wantErr: "Config.SearchRecencyFilter",
		},
		{
			name:    "invalid content size",
			cfg:     Config{APIKey: "k", ContentSize: "ultra"},
			wantErr: "Config.ContentSize",
		},
		{
			name:    "invalid request id too short",
			cfg:     Config{APIKey: "k", RequestID: "abc"},
			wantErr: "Config.RequestID",
		},
		{
			name:    "invalid user id too short",
			cfg:     Config{APIKey: "k", UserID: "u1"},
			wantErr: "Config.UserID",
		},
		{
			name: "valid config with full path",
			cfg: Config{
				APIKey:              "k",
				BaseURL:             "https://open.bigmodel.cn/api/paas/v4/web_search",
				SearchEngine:        "search_pro_quark",
				SearchRecencyFilter: "oneWeek",
				SearchDomainFilter:  "go.dev",
				ContentSize:         "high",
				RequestID:           "req-123456",
				UserID:              "user-123456",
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
			if !slices.Equal(eng.GetSupportedTools(), []string{omniserpclient.OpSearch}) {
				t.Fatalf("unexpected supported tools: %v", eng.GetSupportedTools())
			}
		})
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv(EnvAPIKey, "")
	t.Setenv(EnvBaseURL, "")
	t.Setenv(EnvSearchEngine, "")
	t.Setenv(EnvContentSize, "")

	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "Config.APIKey") {
		t.Fatalf("expected missing Config.APIKey error, got %v", err)
	}

	t.Setenv(EnvAPIKey, "zhipu-env-key")
	t.Setenv(EnvBaseURL, "https://proxy.bigmodel.example")
	t.Setenv(EnvSearchEngine, "search_pro")
	t.Setenv(EnvContentSize, "high")

	eng, err := FromEnv()
	if err != nil {
		t.Fatalf("unexpected FromEnv error: %v", err)
	}
	if eng.endpoint != "https://proxy.bigmodel.example/api/paas/v4/web_search" ||
		eng.searchEngine != "search_pro" || eng.contentSize != "high" {
		t.Fatalf("unexpected env engine config: endpoint=%s engine=%s size=%s",
			eng.endpoint, eng.searchEngine, eng.contentSize)
	}
}

func TestEngine_Search_NormalizationAndRequestMapping(t *testing.T) {
	t.Parallel()

	var gotReq searchRequest
	var gotPath string
	var gotAuth string
	var gotContentType string

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&gotReq); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{
			"id": "task-001",
			"created": 1760000000,
			"request_id": "req-123456",
			"search_intent": [{"query":"Go 1.27","intent":"SEARCH_ALL","keywords":"Go 1.27"}],
			"search_result": [
				{
					"title": "Go 1.27 发布说明",
					"content": "Go 1.27 引入泛型方法与标准库 uuid 包。",
					"link": "https://go.dev/doc/go1.27",
					"media": "Go Official",
					"icon": "https://go.dev/favicon.ico",
					"refer": "ref-1",
					"publish_date": "2026-08-12"
				},
				{
					"title": "标准库指南",
					"content": "标准库使用最佳实践。",
					"link": "https://pkg.go.dev/std"
				}
			]
		}`))
	}))

	eng, err := New(Config{
		APIKey:              "zhipu-secret",
		BaseURL:             "http://example.com",
		SearchEngine:        "search_pro",
		SearchRecencyFilter: "oneMonth",
		SearchDomainFilter:  "go.dev",
		ContentSize:         "high",
		RequestID:           "req-123456",
		UserID:              "user-123456",
		HTTPClient:          srv.Client(),
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	// 验证超过 70 字符的中文查询按 rune 边界截断，且同时配置 domain 与 recency 时原样透传
	longQuery := strings.Repeat("智谱网络搜索测试", 15)
	res, err := eng.Search(t.Context(), omniserp.SearchParams{
		Query:      longQuery,
		NumResults: 99,
	})
	if err != nil {
		t.Fatalf("Search failed: %v", err)
	}

	if gotPath != "/api/paas/v4/web_search" {
		t.Fatalf("want path /api/paas/v4/web_search, got %s", gotPath)
	}
	if gotAuth != "Bearer zhipu-secret" || gotContentType != "application/json" {
		t.Fatalf("unexpected headers: auth=%q content-type=%q", gotAuth, gotContentType)
	}
	if utf8.RuneCountInString(gotReq.SearchQuery) != MaxQueryRunes {
		t.Fatalf("want truncated query rune len %d, got %d", MaxQueryRunes, utf8.RuneCountInString(gotReq.SearchQuery))
	}
	if gotReq.Count != MaxCount || gotReq.SearchEngine != "search_pro" || gotReq.SearchIntent ||
		gotReq.SearchRecencyFilter != "oneMonth" || gotReq.SearchDomainFilter != "go.dev" ||
		gotReq.ContentSize != "high" || gotReq.RequestID != "req-123456" || gotReq.UserID != "user-123456" {
		t.Fatalf("unexpected request payload: %+v", gotReq)
	}

	norm, ok := res.Data.(*omniserp.NormalizedSearchResult)
	if !ok {
		t.Fatalf("want *omniserp.NormalizedSearchResult, got %T", res.Data)
	}
	if len(norm.OrganicResults) != 2 {
		t.Fatalf("want 2 organic results, got %d", len(norm.OrganicResults))
	}
	first := norm.OrganicResults[0]
	if first.Position != 1 || first.Title != "Go 1.27 发布说明" || first.Link != "https://go.dev/doc/go1.27" ||
		first.Snippet != "Go 1.27 引入泛型方法与标准库 uuid 包。" || first.Date != "2026-08-12" || first.Domain != "go.dev" {
		t.Fatalf("unexpected first normalized result: %+v", first)
	}

	rawResp, err := ParseRaw(res.Raw)
	if err != nil {
		t.Fatalf("ParseRaw failed: %v", err)
	}
	if rawResp.SearchResult[0].Icon != "https://go.dev/favicon.ico" ||
		rawResp.SearchResult[0].Media != "Go Official" ||
		rawResp.SearchResult[0].Refer != "ref-1" ||
		len(rawResp.SearchIntent) != 1 {
		t.Fatalf("extended fields lost in Raw: %+v", rawResp)
	}
}

func TestEngine_SogouCountAlignment(t *testing.T) {
	t.Parallel()

	var counts []int
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req searchRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode body: %v", err)
		}
		counts = append(counts, req.Count)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"1","search_result":[]}`))
	}))

	eng, err := New(Config{
		APIKey:       "k",
		BaseURL:      "http://example.com",
		SearchEngine: searchEngineSogou,
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	inputs := []int{1, 10, 11, 25, 41, 100}
	want := []int{10, 10, 20, 30, 50, 50}
	for _, n := range inputs {
		if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "sogou", NumResults: n}); err != nil {
			t.Fatalf("search num=%d failed: %v", n, err)
		}
	}
	if !slices.Equal(counts, want) {
		t.Fatalf("sogou count alignment got %v, want %v", counts, want)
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

	t.Run("non-200 error response does not retry 4xx and surfaces code/message", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"1214","message":"参数非法: search_query"}}`))
		}))

		eng, err := New(Config{
			APIKey:         "k",
			BaseURL:        "http://example.com",
			MaxRetries:     2,
			InitialBackoff: 5 * time.Millisecond,
			HTTPClient:     srv.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = eng.Search(t.Context(), omniserp.SearchParams{Query: "test"})
		if err == nil {
			t.Fatal("expected API error")
		}
		if calls.Load() != 1 {
			t.Fatalf("want 1 attempt for 400, got %d", calls.Load())
		}
		apiErr, ok := errors.AsType[*internal.APIError](err)
		if !ok || apiErr.Provider != EngineName || apiErr.StatusCode != http.StatusBadRequest ||
			apiErr.Code != "1214" || !strings.Contains(apiErr.Message, "参数非法") {
			t.Fatalf("unexpected APIError: %+v", apiErr)
		}
	})

	t.Run("200 payload with numeric error code", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"error":{"code":1301,"message":"内容安全拦截"}}`))
		}))

		eng, err := New(Config{APIKey: "k", BaseURL: "http://example.com", HTTPClient: srv.Client()})
		if err != nil {
			t.Fatal(err)
		}

		_, err = eng.Search(t.Context(), omniserp.SearchParams{Query: "test"})
		apiErr, ok := errors.AsType[*internal.APIError](err)
		if !ok || apiErr.Code != "1301" || !strings.Contains(apiErr.Message, "内容安全拦截") {
			t.Fatalf("unexpected APIError for 200 error payload: %+v, err=%v", apiErr, err)
		}
	})

	t.Run("500 retries and succeeds", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":"500","message":"temporary unavailable"}}`))
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"ok","search_result":[{"title":"Recovered","content":"ok","link":"https://example.com"}]}`))
		}))

		eng, err := New(Config{
			APIKey:         "k",
			BaseURL:        "http://example.com",
			MaxRetries:     2,
			InitialBackoff: 5 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
			HTTPClient:     srv.Client(),
		})
		if err != nil {
			t.Fatal(err)
		}

		res, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "retry"})
		if err != nil {
			t.Fatalf("expected 500 retry to succeed, got %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("want 2 attempts, got %d", calls.Load())
		}
		norm := res.Data.(*omniserp.NormalizedSearchResult)
		if len(norm.OrganicResults) != 1 || norm.OrganicResults[0].Title != "Recovered" {
			t.Fatalf("unexpected recovered result: %+v", norm.OrganicResults)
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
		_, _ = w.Write([]byte(`{"id":"1","search_result":[{"title":"OK","content":"ok","link":"https://example.com"}]}`))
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
	for range 20 {
		wg.Go(func() {
			if _, err := eng.Search(t.Context(), omniserp.SearchParams{Query: "concurrent"}); err != nil {
				t.Errorf("concurrent search error: %v", err)
			}
		})
	}
	wg.Wait()
}
