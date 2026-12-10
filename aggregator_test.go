package omnifetch

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/plexusone/omniserp"

	"github.com/gtkit/omnifetch/bocha"
	"github.com/gtkit/omnifetch/jina"
	"github.com/gtkit/omnifetch/tavily"
	"github.com/gtkit/omnifetch/zhipu"
)

func newMockBochaServer(t *testing.T, status int, body string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func newMockTavilyServer(t *testing.T, status int, body string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func newMockJinaServer(t *testing.T, status int, body string, hits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func TestNewAggregator_Validation(t *testing.T) {
	t.Parallel()

	if _, err := NewAggregator(AggregatorConfig{}); !errors.Is(err, ErrNoProvidersConfigured) {
		t.Fatalf("want ErrNoProvidersConfigured, got %v", err)
	}
	if _, err := NewAggregator(AggregatorConfig{Mode: "invalid"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("want ErrInvalidConfig, got %v", err)
	}
	if _, err := NewAggregator(AggregatorConfig{RankStrategy: "invalid"}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("want ErrInvalidConfig, got %v", err)
	}
	if _, err := NewAggregator(AggregatorConfig{Priority: []ProviderName{ProviderBocha}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("want ErrInvalidConfig when priority lacks config, got %v", err)
	}
	if _, err := NewAggregator(AggregatorConfig{Priority: []ProviderName{ProviderZhipu}}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("want ErrInvalidConfig when zhipu lacks config, got %v", err)
	}
}

func TestNewAggregatorFromEnv(t *testing.T) {
	t.Setenv(bocha.EnvAPIKey, "")
	t.Setenv(tavily.EnvAPIKey, "")
	t.Setenv(jina.EnvAPIKey, "")
	t.Setenv(zhipu.EnvAPIKey, "")

	if _, err := NewAggregatorFromEnv(ModeFailover); !errors.Is(err, ErrNoProvidersConfigured) {
		t.Fatalf("want ErrNoProvidersConfigured, got %v", err)
	}

	t.Setenv(bocha.EnvAPIKey, "bocha-env-key")
	t.Setenv(jina.EnvAPIKey, "jina-env-key")
	t.Setenv(zhipu.EnvAPIKey, "zhipu-env-key")
	agg, err := NewAggregatorFromEnv(ModeFailover)
	if err != nil {
		t.Fatalf("NewAggregatorFromEnv failed: %v", err)
	}
	if got := agg.GetSupportedProviders(); !slices.Equal(got, []string{"bocha", "jina", "zhipu"}) {
		t.Fatalf("want [bocha jina zhipu], got %v", got)
	}
}

func TestAggregator_Failover(t *testing.T) {
	t.Parallel()

	t.Run("primary succeeds without calling secondary", func(t *testing.T) {
		t.Parallel()
		var bochaHits, tavilyHits atomic.Int32
		bochaSrv := newMockBochaServer(t, http.StatusOK, `{"code":200,"data":{"webPages":{"value":[{"name":"Bocha Hit","url":"https://bocha.cn/1","summary":"主源命中"}]}}}`, &bochaHits)
		tavilySrv := newMockTavilyServer(t, http.StatusOK, `{"query":"go","results":[{"title":"Tavily Hit","url":"https://tavily.com/1","content":"备源","score":0.9}]}`, &tavilyHits)

		var traceCount atomic.Int32
		agg, err := NewAggregator(AggregatorConfig{
			Mode:     ModeFailover,
			Priority: []ProviderName{ProviderBocha, ProviderTavily},
			Bocha: &bocha.Config{
				APIKey:     "bk",
				BaseURL:    "https://example.com",
				HTTPClient: bochaSrv.Client(),
			},
			Tavily: &tavily.Config{
				APIKey:     "tk",
				BaseURL:    "https://example.com",
				HTTPClient: tavilySrv.Client(),
			},
			OnTrace: func(ctx context.Context, res AggregateResult) {
				traceCount.Add(1)
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		results, err := agg.Search(t.Context(), omniserp.SearchParams{Query: "Go 语言"})
		if err != nil {
			t.Fatalf("Search failed: %v", err)
		}
		if len(results) != 1 || results[0].Title != "Bocha Hit" {
			t.Fatalf("unexpected results: %+v", results)
		}
		if bochaHits.Load() != 1 || tavilyHits.Load() != 0 || traceCount.Load() != 1 {
			t.Fatalf("unexpected hit counts: bocha=%d tavily=%d traces=%d", bochaHits.Load(), tavilyHits.Load(), traceCount.Load())
		}
	})

	t.Run("primary fails switches to secondary", func(t *testing.T) {
		t.Parallel()
		bochaSrv := newMockBochaServer(t, http.StatusUnauthorized, `{"code":401,"msg":"bad bocha key"}`, nil)
		tavilySrv := newMockTavilyServer(t, http.StatusOK, `{"query":"go","answer":"LLM Summary","results":[{"title":"Tavily Fallback","url":"https://go.dev","content":"备源成功","score":0.95}]}`, nil)

		agg, err := NewAggregator(AggregatorConfig{
			Mode:     ModeFailover,
			Priority: []ProviderName{ProviderBocha, ProviderTavily},
			Bocha: &bocha.Config{
				APIKey:     "bk",
				BaseURL:    "https://example.com",
				MaxRetries: -1,
				HTTPClient: bochaSrv.Client(),
			},
			Tavily: &tavily.Config{
				APIKey:     "tk",
				BaseURL:    "https://example.com",
				HTTPClient: tavilySrv.Client(),
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		detail, err := agg.SearchDetailed(t.Context(), omniserp.SearchParams{Query: "Go"})
		if err != nil {
			t.Fatalf("SearchDetailed failed: %v", err)
		}
		if len(detail.Traces) != 2 || detail.Traces[0].Success || detail.Traces[0].StatusCode != http.StatusUnauthorized || !detail.Traces[1].Success {
			t.Fatalf("unexpected traces: %+v", detail.Traces)
		}
		if detail.AnswerBox == nil || detail.AnswerBox.Answer != "LLM Summary" {
			t.Fatalf("expected AnswerBox from Tavily fallback, got %+v", detail.AnswerBox)
		}
		if len(detail.Results) != 1 || detail.Results[0].Title != "Tavily Fallback" {
			t.Fatalf("unexpected results: %+v", detail.Results)
		}
	})

	t.Run("all providers fail returns aggregated ProviderError", func(t *testing.T) {
		t.Parallel()
		bochaSrv := newMockBochaServer(t, http.StatusBadRequest, `{"msg":"bocha bad request"}`, nil)
		tavilySrv := newMockTavilyServer(t, http.StatusInternalServerError, `{"detail":{"error":"tavily down"}}`, nil)

		agg, err := NewAggregator(AggregatorConfig{
			Mode:     ModeFailover,
			Priority: []ProviderName{ProviderBocha, ProviderTavily},
			Bocha: &bocha.Config{
				APIKey:     "bk",
				BaseURL:    "https://example.com",
				MaxRetries: -1,
				HTTPClient: bochaSrv.Client(),
			},
			Tavily: &tavily.Config{
				APIKey:         "tk",
				BaseURL:        "https://example.com",
				MaxRetries:     -1,
				InitialBackoff: time.Millisecond,
				HTTPClient:     tavilySrv.Client(),
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		_, err = agg.Search(t.Context(), omniserp.SearchParams{Query: "Go"})
		if !errors.Is(err, ErrAllProvidersFailed) {
			t.Fatalf("want ErrAllProvidersFailed, got %v", err)
		}
		pErr, ok := errors.AsType[*ProviderError](err)
		if !ok || pErr.Provider != "bocha" || pErr.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected ProviderError details, got %+v", pErr)
		}
	})

	t.Run("builtin zhipu fallback succeeds", func(t *testing.T) {
		t.Parallel()
		bochaSrv := newMockBochaServer(t, http.StatusServiceUnavailable, `{"msg":"bocha unavailable"}`, nil)
		zhipuSrv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"id":"z-1","search_result":[{"title":"Zhipu Fallback","content":"智谱备源命中","link":"https://open.bigmodel.cn"}]}`))
		}))

		agg, err := NewAggregator(AggregatorConfig{
			Mode: ModeFailover,
			Bocha: &bocha.Config{
				APIKey:     "bk",
				BaseURL:    "https://example.com",
				MaxRetries: -1,
				HTTPClient: bochaSrv.Client(),
			},
			Zhipu: &zhipu.Config{
				APIKey:     "zk",
				BaseURL:    "http://example.com",
				HTTPClient: zhipuSrv.Client(),
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		detail, err := agg.SearchDetailed(t.Context(), omniserp.SearchParams{Query: "Go"})
		if err != nil {
			t.Fatalf("SearchDetailed failed: %v", err)
		}
		if len(detail.Traces) != 2 || detail.Traces[1].Provider != "zhipu" || !detail.Traces[1].Success {
			t.Fatalf("unexpected traces: %+v", detail.Traces)
		}
		if len(detail.Results) != 1 || detail.Results[0].Title != "Zhipu Fallback" {
			t.Fatalf("unexpected results: %+v", detail.Results)
		}
	})
}

func TestAggregator_FanOut_DedupRankAndPartialFailure(t *testing.T) {
	t.Parallel()

	bochaSrv := newMockBochaServer(t, http.StatusOK, `{
		"code":200,
		"data":{"webPages":{"value":[
			{"name":"Go","url":"https://go.dev/doc/#top","snippet":"短"},
			{"name":"Bocha Only","url":"https://bocha.example.com/2","summary":"博查独有"}
		]}}
	}`, nil)
	tavilySrv := newMockTavilyServer(t, http.StatusOK, `{
		"query":"go",
		"answer":"Tavily Answer",
		"results":[
			{"title":"Tavily Only","url":"https://tavily.example.com/1","content":"Tavily first","score":0.99},
			{"title":"Go Documentation","url":"https://go.dev/doc","content":"更完整的 Go 官方文档摘要","score":0.85}
		]
	}`, nil)
	jinaSrv := newMockJinaServer(t, http.StatusServiceUnavailable, `{"message":"jina overloaded"}`, nil)

	agg, err := NewAggregator(AggregatorConfig{
		Mode:            ModeFanOut,
		Priority:        []ProviderName{ProviderBocha, ProviderTavily, ProviderJina},
		PerProviderTopN: 2,
		RankStrategy:    RankByFrequency,
		Weights: map[ProviderName]float64{
			ProviderBocha:  1.0,
			ProviderTavily: 1.5,
		},
		Bocha: &bocha.Config{
			APIKey:     "bk",
			BaseURL:    "https://example.com",
			HTTPClient: bochaSrv.Client(),
		},
		Tavily: &tavily.Config{
			APIKey:     "tk",
			BaseURL:    "https://example.com",
			HTTPClient: tavilySrv.Client(),
		},
		Jina: &jina.Config{
			APIKey:     "jk",
			BaseURL:    "https://example.com",
			MaxRetries: -1,
			HTTPClient: jinaSrv.Client(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	detail, err := agg.SearchDetailed(t.Context(), omniserp.SearchParams{Query: "Go"})
	if err != nil {
		t.Fatalf("fan-out partial failure should succeed, got %v", err)
	}

	if len(detail.Traces) != 3 {
		t.Fatalf("want 3 traces, got %d", len(detail.Traces))
	}
	if detail.Traces[2].Provider != "jina" || detail.Traces[2].Success || detail.Traces[2].StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected failed jina trace, got %+v", detail.Traces[2])
	}
	if detail.AnswerBox == nil || detail.AnswerBox.Answer != "Tavily Answer" {
		t.Fatalf("expected AnswerBox, got %+v", detail.AnswerBox)
	}

	// https://go.dev/doc/#top 与 https://go.dev/doc 应合并为一条，且在 RankByFrequency 下排第 1
	if len(detail.Results) != 3 {
		t.Fatalf("want 3 deduped results, got %d: %+v", len(detail.Results), detail.Results)
	}
	if detail.Results[0].Title != "Go Documentation" || detail.Results[0].Position != 1 {
		t.Fatalf("expected deduped go.dev result ranked first, got %+v", detail.Results[0])
	}
}

func TestAggregator_CacheAndConcurrency(t *testing.T) {
	t.Parallel()

	var hits atomic.Int32
	bochaSrv := newMockBochaServer(t, http.StatusOK, `{"code":200,"data":{"webPages":{"value":[{"name":"Cached","url":"https://go.dev","summary":"summary"}]}}}`, &hits)

	agg, err := NewAggregator(AggregatorConfig{
		Mode:            ModeFailover,
		Priority:        []ProviderName{ProviderBocha},
		CacheTTL:        80 * time.Millisecond,
		CacheMaxEntries: 2,
		Bocha: &bocha.Config{
			APIKey:     "bk",
			BaseURL:    "https://example.com",
			HTTPClient: bochaSrv.Client(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 并发同参数查询 + 不同参数淘汰校验
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			res, err := agg.SearchDetailed(t.Context(), omniserp.SearchParams{Query: "cache-key", NumResults: 5})
			if err != nil {
				t.Errorf("concurrent search error: %v", err)
				return
			}
			if len(res.Results) > 0 {
				// 修改返回值确认缓存内部不被污染
				res.Results[0].Title = "mutated-by-caller"
			}
		})
	}
	wg.Wait()

	second, err := agg.SearchDetailed(t.Context(), omniserp.SearchParams{Query: "cache-key", NumResults: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !second.CacheHit || second.Results[0].Title != "Cached" {
		t.Fatalf("expected isolated cache hit, got CacheHit=%v title=%q", second.CacheHit, second.Results[0].Title)
	}

	// 写入超过 CacheMaxEntries 的新 key 验证容量上限
	_, _ = agg.Search(t.Context(), omniserp.SearchParams{Query: "k2"})
	_, _ = agg.Search(t.Context(), omniserp.SearchParams{Query: "k3"})
	if len(agg.cache.items) > 2 {
		t.Fatalf("cache size exceeded maxEntries: %d", len(agg.cache.items))
	}

	// 等待 TTL 过期后应穿透缓存重新请求上游
	time.Sleep(100 * time.Millisecond)
	before := hits.Load()
	third, err := agg.SearchDetailed(t.Context(), omniserp.SearchParams{Query: "cache-key", NumResults: 5})
	if err != nil {
		t.Fatal(err)
	}
	if third.CacheHit || hits.Load() != before+1 {
		t.Fatalf("expected cache miss after TTL expiry, CacheHit=%v hits=%d->%d", third.CacheHit, before, hits.Load())
	}
}

func TestAggregator_CustomProvidersAndEmptyQuery(t *testing.T) {
	t.Parallel()

	srv := newMockBochaServer(t, http.StatusOK, `{"code":200,"data":{"webPages":{"value":[{"name":"Custom","url":"https://example.com","summary":"ok"}]}}}`, nil)
	eng, err := bocha.New(bocha.Config{APIKey: "k", BaseURL: "https://example.com", HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}

	agg, err := NewAggregator(AggregatorConfig{
		Providers: []ProviderSpec{
			{Name: ProviderBocha, Engine: eng, Weight: 2.0},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := agg.Search(t.Context(), omniserp.SearchParams{Query: "  "}); !errors.Is(err, ErrEmptyQuery) {
		t.Fatalf("want ErrEmptyQuery, got %v", err)
	}

	results, err := agg.Search(t.Context(), omniserp.SearchParams{Query: "ok"})
	if err != nil || len(results) != 1 || results[0].Title != "Custom" {
		t.Fatalf("unexpected custom provider search result: %+v err=%v", results, err)
	}
}

func BenchmarkAggregator_Failover(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"data":{"webPages":{"value":[{"name":"Go","url":"https://go.dev","summary":"ok"}]}}}`))
	}))
	defer srv.Close()

	agg, err := NewAggregator(AggregatorConfig{
		Mode:     ModeFailover,
		Priority: []ProviderName{ProviderBocha},
		Bocha:    &bocha.Config{APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client()},
	})
	if err != nil {
		b.Fatal(err)
	}

	ctx := b.Context()
	params := omniserp.SearchParams{Query: "go"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := agg.Search(ctx, params); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAggregator_FanOut(b *testing.B) {
	bochaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"data":{"webPages":{"value":[{"name":"Go","url":"https://go.dev","summary":"ok"}]}}}`))
	}))
	defer bochaSrv.Close()

	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"query":"go","results":[{"title":"Go","url":"https://go.dev","content":"ok","score":0.9}]}`))
	}))
	defer tavilySrv.Close()

	agg, err := NewAggregator(AggregatorConfig{
		Mode:     ModeFanOut,
		Priority: []ProviderName{ProviderBocha, ProviderTavily},
		Bocha:    &bocha.Config{APIKey: "k", BaseURL: bochaSrv.URL, HTTPClient: bochaSrv.Client()},
		Tavily:   &tavily.Config{APIKey: "k", BaseURL: tavilySrv.URL, HTTPClient: tavilySrv.Client()},
	})
	if err != nil {
		b.Fatal(err)
	}

	ctx := b.Context()
	params := omniserp.SearchParams{Query: "go"}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := agg.Search(ctx, params); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAggregator_CacheHit(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"data":{"webPages":{"value":[{"name":"Go","url":"https://go.dev","summary":"ok"}]}}}`))
	}))
	defer srv.Close()

	agg, err := NewAggregator(AggregatorConfig{
		Mode:     ModeFailover,
		Priority: []ProviderName{ProviderBocha},
		CacheTTL: time.Minute,
		Bocha:    &bocha.Config{APIKey: "k", BaseURL: srv.URL, HTTPClient: srv.Client()},
	})
	if err != nil {
		b.Fatal(err)
	}

	ctx := b.Context()
	params := omniserp.SearchParams{Query: "go"}
	if _, err := agg.Search(ctx, params); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	for b.Loop() {
		if _, err := agg.Search(ctx, params); err != nil {
			b.Fatal(err)
		}
	}
}
