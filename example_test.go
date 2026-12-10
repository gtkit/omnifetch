package omnifetch_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	"github.com/plexusone/omniserp"

	"github.com/gtkit/omnifetch"
	"github.com/gtkit/omnifetch/bocha"
	"github.com/gtkit/omnifetch/tavily"
)

func ExampleNewAggregator_failover() {
	bochaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"msg":"bocha temporarily unavailable"}`))
	}))
	defer bochaSrv.Close()

	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"query":"Go 1.27","answer":"Go 1.27 released.","results":[{"title":"Go 1.27","url":"https://go.dev/doc/go1.27","content":"Release notes","score":0.95}]}`))
	}))
	defer tavilySrv.Close()

	agg, err := omnifetch.NewAggregator(omnifetch.AggregatorConfig{
		Mode:     omnifetch.ModeFailover,
		Priority: []omnifetch.ProviderName{omnifetch.ProviderBocha, omnifetch.ProviderTavily},
		Bocha:    &bocha.Config{APIKey: "demo-bocha-key", BaseURL: bochaSrv.URL, MaxRetries: -1},
		Tavily:   &tavily.Config{APIKey: "demo-tavily-key", BaseURL: tavilySrv.URL},
	})
	if err != nil {
		fmt.Println("init error:", err)
		return
	}

	detail, err := agg.SearchDetailed(context.Background(), omniserp.SearchParams{Query: "Go 1.27", NumResults: 5})
	if err != nil {
		fmt.Println("search error:", err)
		return
	}

	fmt.Printf("results=%d title=%s answer=%s\n", len(detail.Results), detail.Results[0].Title, detail.AnswerBox.Answer)
	// Output: results=1 title=Go 1.27 answer=Go 1.27 released.
}

func ExampleNewAggregator_fanOut() {
	bochaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"code":200,"data":{"webPages":{"value":[{"name":"Go Dev","url":"https://go.dev/","summary":"Official Go site"}]}}}`))
	}))
	defer bochaSrv.Close()

	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"query":"Go","results":[{"title":"Go Dev","url":"https://go.dev/#main","content":"Official Go site","score":0.9},{"title":"Go Pkg","url":"https://pkg.go.dev","content":"Go packages","score":0.8}]}`))
	}))
	defer tavilySrv.Close()

	agg, err := omnifetch.NewAggregator(omnifetch.AggregatorConfig{
		Mode:         omnifetch.ModeFanOut,
		Priority:     []omnifetch.ProviderName{omnifetch.ProviderBocha, omnifetch.ProviderTavily},
		RankStrategy: omnifetch.RankByFrequency,
		Bocha:        &bocha.Config{APIKey: "demo-bocha-key", BaseURL: bochaSrv.URL},
		Tavily:       &tavily.Config{APIKey: "demo-tavily-key", BaseURL: tavilySrv.URL},
	})
	if err != nil {
		fmt.Println("init error:", err)
		return
	}

	results, err := agg.Search(context.Background(), omniserp.SearchParams{Query: "Go"})
	if err != nil {
		fmt.Println("search error:", err)
		return
	}

	fmt.Printf("deduped=%d first=%s\n", len(results), results[0].Link)
	// Output: deduped=2 first=https://go.dev/
}
