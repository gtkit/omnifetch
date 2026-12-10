// 示例：演示 Bocha（主源）+ Tavily（备源）的 Failover 聚合搜索调用。
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/plexusone/omniserp"

	"github.com/gtkit/omnifetch"
	"github.com/gtkit/omnifetch/bocha"
	"github.com/gtkit/omnifetch/tavily"
)

func main() {
	bochaCfg := bocha.ConfigFromEnv()
	tavilyCfg := tavily.ConfigFromEnv()

	agg, err := omnifetch.NewAggregator(omnifetch.AggregatorConfig{
		Mode:     omnifetch.ModeFailover,
		Priority: []omnifetch.ProviderName{omnifetch.ProviderBocha, omnifetch.ProviderTavily},
		Bocha:    &bochaCfg,
		Tavily:   &tavilyCfg,
		CacheTTL: 30 * time.Second,
		OnTrace: func(_ context.Context, res omnifetch.AggregateResult) {
			fmt.Printf("trace: cacheHit=%v totalDuration=%s\n", res.CacheHit, res.TotalDuration)
			for _, tr := range res.Traces {
				fmt.Printf("  provider=%s success=%v status=%d count=%d duration=%s\n",
					tr.Provider, tr.Success, tr.StatusCode, tr.ResultCount, tr.Duration)
			}
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "初始化 Aggregator 失败（请确认已设置 %s 与 %s）: %v\n",
			bocha.EnvAPIKey, tavily.EnvAPIKey, err)
		os.Exit(1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	detail, err := agg.SearchDetailed(ctx, omniserp.SearchParams{
		Query:      "Go 1.27 标准库新特性",
		NumResults: 5,
	})
	if err != nil {
		if pErr, ok := errors.AsType[*omnifetch.ProviderError](err); ok {
			fmt.Fprintf(os.Stderr, "搜索失败 provider=%s status=%d msg=%s\n",
				pErr.Provider, pErr.StatusCode, pErr.Message)
		} else {
			fmt.Fprintf(os.Stderr, "搜索失败: %v\n", err)
		}
		os.Exit(1)
	}

	if detail.AnswerBox != nil && detail.AnswerBox.Answer != "" {
		fmt.Printf("\n[AnswerBox]\n%s\n", detail.AnswerBox.Answer)
	}

	fmt.Printf("\n[OrganicResults (%d)]\n", len(detail.Results))
	for _, r := range detail.Results {
		fmt.Printf("%d. %s\n   URL: %s\n   Snippet: %s\n", r.Position, r.Title, r.Link, r.Snippet)
	}
}
