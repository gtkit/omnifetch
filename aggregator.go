// Package omnifetch 为 OmniSerp（github.com/plexusone/omniserp）提供博查（Bocha）、Tavily、Jina、
// 智谱（Zhipu）四个搜索源适配器，以及支持 Failover / Fan-Out、URL 去重和并发安全内存 TTL 缓存的聚合客户端。
package omnifetch

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/plexusone/omniserp"
	omniserpclient "github.com/plexusone/omniserp/client"

	"github.com/gtkit/omnifetch/bocha"
	"github.com/gtkit/omnifetch/internal"
	"github.com/gtkit/omnifetch/jina"
	"github.com/gtkit/omnifetch/tavily"
	"github.com/gtkit/omnifetch/zhipu"
)

// Mode 定义 Aggregator 的多源调度模式。
type Mode string

const (
	// ModeFailover 按配置优先级顺序调用，任一搜索源成功即返回；失败自动切换下一个。
	ModeFailover Mode = "failover"
	// ModeFanOut 并发调用所有已启用的搜索源，按规范化 URL 去重并按权重或出现频次合并排序。
	ModeFanOut Mode = "fanout"
)

// RankStrategy 定义 Fan-Out 模式下的多源结果排序策略。
type RankStrategy = internal.RankStrategy

const (
	// RankByWeight 按来源权重与倒数排名（RRF 风格）加权排序。
	RankByWeight RankStrategy = internal.RankByWeight
	// RankByFrequency 按 URL 在多源中的出现次数降序排序，次数相同时按加权分排序。
	RankByFrequency RankStrategy = internal.RankByFrequency
)

// ProviderName 标识内置支持的搜索源名称。
type ProviderName string

const (
	// ProviderBocha 为博查（Bocha）中文搜索源。
	ProviderBocha ProviderName = bocha.EngineName
	// ProviderTavily 为 Tavily 海外通用搜索与 LLM Answer 搜索源。
	ProviderTavily ProviderName = tavily.EngineName
	// ProviderJina 为 Jina 搜索与网页抓取源。
	ProviderJina ProviderName = jina.EngineName
	// ProviderZhipu 为智谱（Zhipu）Web 搜索源。
	ProviderZhipu ProviderName = zhipu.EngineName
)

const defaultCacheMaxEntries = 1024

var (
	// ErrOperationNotSupported 表示当前引擎不支持该 OmniSerp 操作。
	ErrOperationNotSupported = omniserpclient.ErrOperationNotSupported
	// ErrNoProvidersConfigured 表示未启用或未配置任何有效搜索源。
	ErrNoProvidersConfigured = errors.New("omnifetch: no search providers configured")
	// ErrAllProvidersFailed 表示所有已启用的搜索源均调用失败。
	ErrAllProvidersFailed = errors.New("omnifetch: all search providers failed")
	// ErrEmptyQuery 表示搜索关键词为空。
	ErrEmptyQuery = internal.ErrEmptyQuery
	// ErrInvalidConfig 表示 AggregatorConfig 配置非法。
	ErrInvalidConfig = errors.New("omnifetch: invalid aggregator config")
)

// ProviderError 统一封装单个搜索源的失败详情，便于上层通过 errors.AsType[*ProviderError]
// 定位失败的 provider、HTTP 状态码与原始错误消息。
type ProviderError struct {
	Provider   string
	StatusCode int
	Message    string
	Err        error
}

// Error 返回格式化错误信息，不包含任何密钥或敏感凭据。
func (e *ProviderError) Error() string {
	var b strings.Builder
	b.WriteString(cmp.Or(e.Provider, "unknown"))
	if e.StatusCode > 0 {
		fmt.Fprintf(&b, " (status=%d)", e.StatusCode)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Err != nil {
		errText := e.Err.Error()
		if e.Message == "" || !strings.Contains(e.Message, errText) {
			b.WriteString(": ")
			b.WriteString(errText)
		}
	}
	return b.String()
}

// Unwrap 返回内层根因错误，支持 errors.Is / errors.As 穿透。
func (e *ProviderError) Unwrap() error {
	return e.Err
}

// ProviderTrace 记录单次聚合调用中某个搜索源的执行状态、耗时与 HTTP 状态码。
type ProviderTrace struct {
	Provider    string
	Success     bool
	Duration    time.Duration
	StatusCode  int
	ResultCount int
	Err         error
}

// AggregateResult 承载一次聚合搜索的最终结果、可选 AnswerBox、调用轨迹与缓存命中状态。
type AggregateResult struct {
	Results       []omniserp.OrganicResult
	AnswerBox     *omniserp.AnswerBox
	Traces        []ProviderTrace
	CacheHit      bool
	TotalDuration time.Duration
}

// ProviderSpec 用于显式注入自定义或已构造好的 omniserp.Engine，支持设置权重。
type ProviderSpec struct {
	Name   ProviderName    // 内置名称或自定义标识
	Engine omniserp.Engine // 可选：非 nil 时直接使用该实例，否则按 Name 从对应配置构造
	Weight float64         // fan-out 排序权重，<=0 时默认为 1.0
}

// AggregatorConfig 定义顶层聚合客户端的显式配置，不绑定任何外部配置文件。
type AggregatorConfig struct {
	Mode            Mode                                           // 调度模式：ModeFailover（默认）或 ModeFanOut
	Priority        []ProviderName                                 // 启用的内置源顺序，如 [bocha, tavily, jina, zhipu]
	Bocha           *bocha.Config                                  // 博查显式配置
	Tavily          *tavily.Config                                 // Tavily 显式配置
	Jina            *jina.Config                                   // Jina 显式配置
	Zhipu           *zhipu.Config                                  // 智谱显式配置
	Providers       []ProviderSpec                                 // 可选：按顺序显式指定引擎或混合内置/自定义引擎
	Weights         map[ProviderName]float64                       // 可选：fan-out 下各内置源权重，默认 1.0
	PerProviderTopN int                                            // 可选：fan-out 下每源最多取前 N 条，<=0 不额外截断
	RankStrategy    RankStrategy                                   // 可选：RankByWeight（默认）或 RankByFrequency
	CacheTTL        time.Duration                                  // 可选：内存缓存 TTL，<=0 默认关闭缓存
	CacheMaxEntries int                                            // 可选：缓存最大条目数，默认 1024
	OnTrace         func(ctx context.Context, res AggregateResult) // 可选：每次调用结束后的可观测回调
}

type configuredProvider struct {
	name   string
	engine omniserp.Engine
	weight float64
}

type cacheEntry struct {
	expiresAt time.Time
	results   []omniserp.OrganicResult
	answerBox *omniserp.AnswerBox
}

type ttlCache struct {
	mu         sync.RWMutex
	ttl        time.Duration
	maxEntries int
	items      map[string]cacheEntry
}

func newTTLCache(ttl time.Duration, maxEntries int) *ttlCache {
	if maxEntries <= 0 {
		maxEntries = defaultCacheMaxEntries
	}
	return &ttlCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		items:      make(map[string]cacheEntry),
	}
}

func (c *ttlCache) get(key string, now time.Time) ([]omniserp.OrganicResult, *omniserp.AnswerBox, bool) {
	c.mu.RLock()
	entry, ok := c.items[key]
	c.mu.RUnlock()
	if !ok {
		return nil, nil, false
	}
	if now.After(entry.expiresAt) {
		c.mu.Lock()
		if cur, exists := c.items[key]; exists && now.After(cur.expiresAt) {
			delete(c.items, key)
		}
		c.mu.Unlock()
		return nil, nil, false
	}
	return internal.CloneOrganicResults(entry.results), internal.CloneAnswerBox(entry.answerBox), true
}

func (c *ttlCache) set(key string, results []omniserp.OrganicResult, answerBox *omniserp.AnswerBox, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.items[key]; !exists && len(c.items) >= c.maxEntries {
		for k, v := range c.items {
			if now.After(v.expiresAt) {
				delete(c.items, k)
			}
		}
		// 若无过期条目，按最早过期时间淘汰一条，确保缓存有界
		if len(c.items) >= c.maxEntries {
			var oldestKey string
			var oldestTime time.Time
			first := true
			for k, v := range c.items {
				if first || v.expiresAt.Before(oldestTime) {
					oldestKey = k
					oldestTime = v.expiresAt
					first = false
				}
			}
			if oldestKey != "" {
				delete(c.items, oldestKey)
			}
		}
	}

	c.items[key] = cacheEntry{
		expiresAt: now.Add(c.ttl),
		results:   internal.CloneOrganicResults(results),
		answerBox: internal.CloneAnswerBox(answerBox),
	}
}

// Aggregator 是支持多搜索源 Failover 与 Fan-Out 并发合并的顶层聚合客户端。
// Aggregator 构造后内部引擎列表只读，内存缓存由 sync.RWMutex 保护并返回防御性副本，
// 可安全在多个 goroutine 间并发调用。
type Aggregator struct {
	mode            Mode
	rankStrategy    RankStrategy
	perProviderTopN int
	providers       []configuredProvider
	cache           *ttlCache
	onTrace         func(ctx context.Context, res AggregateResult)
}

// NewAggregator 根据显式配置构造 Aggregator 实例。
//
// 当 Mode 为空时默认使用 ModeFailover；当 RankStrategy 为空时默认使用 RankByWeight。
// 若配置非法或未启用任何搜索源，返回 ErrInvalidConfig 或 ErrNoProvidersConfigured。
func NewAggregator(cfg AggregatorConfig) (*Aggregator, error) {
	mode := cfg.Mode
	if mode == "" {
		mode = ModeFailover
	}
	if mode != ModeFailover && mode != ModeFanOut {
		return nil, fmt.Errorf("%w: unknown Mode %q", ErrInvalidConfig, mode)
	}

	strategy := cfg.RankStrategy
	if strategy == "" {
		strategy = RankByWeight
	}
	if strategy != RankByWeight && strategy != RankByFrequency {
		return nil, fmt.Errorf("%w: unknown RankStrategy %q", ErrInvalidConfig, strategy)
	}

	providers, err := buildProviders(cfg)
	if err != nil {
		return nil, err
	}
	if len(providers) == 0 {
		return nil, ErrNoProvidersConfigured
	}

	var cache *ttlCache
	if cfg.CacheTTL > 0 {
		cache = newTTLCache(cfg.CacheTTL, cfg.CacheMaxEntries)
	}

	return &Aggregator{
		mode:            mode,
		rankStrategy:    strategy,
		perProviderTopN: cfg.PerProviderTopN,
		providers:       providers,
		cache:           cache,
		onTrace:         cfg.OnTrace,
	}, nil
}

// NewAggregatorFromEnv 按给定优先级顺序从环境变量加载已配置的搜索源，构造 Aggregator。
// 若未传 priority，默认优先级为 bocha -> tavily -> jina -> zhipu。未设置对应 API Key 的搜索源会被自动跳过；
// 若全部搜索源均未配置，返回 ErrNoProvidersConfigured。
func NewAggregatorFromEnv(mode Mode, priority ...ProviderName) (*Aggregator, error) {
	if len(priority) == 0 {
		priority = []ProviderName{ProviderBocha, ProviderTavily, ProviderJina, ProviderZhipu}
	}

	var cfg AggregatorConfig
	cfg.Mode = mode

	var active []ProviderName
	for _, name := range priority {
		switch name {
		case ProviderBocha:
			if strings.TrimSpace(os.Getenv(bocha.EnvAPIKey)) != "" {
				c := bocha.ConfigFromEnv()
				cfg.Bocha = &c
				active = append(active, ProviderBocha)
			}
		case ProviderTavily:
			if strings.TrimSpace(os.Getenv(tavily.EnvAPIKey)) != "" {
				c := tavily.ConfigFromEnv()
				cfg.Tavily = &c
				active = append(active, ProviderTavily)
			}
		case ProviderJina:
			if strings.TrimSpace(os.Getenv(jina.EnvAPIKey)) != "" {
				c := jina.ConfigFromEnv()
				cfg.Jina = &c
				active = append(active, ProviderJina)
			}
		case ProviderZhipu:
			if strings.TrimSpace(os.Getenv(zhipu.EnvAPIKey)) != "" {
				c := zhipu.ConfigFromEnv()
				cfg.Zhipu = &c
				active = append(active, ProviderZhipu)
			}
		default:
			return nil, fmt.Errorf("%w: unknown provider %q", ErrInvalidConfig, name)
		}
	}

	if len(active) == 0 {
		return nil, fmt.Errorf("%w: set at least one of %s, %s, %s, %s",
			ErrNoProvidersConfigured, bocha.EnvAPIKey, tavily.EnvAPIKey, jina.EnvAPIKey, zhipu.EnvAPIKey)
	}
	cfg.Priority = active
	return NewAggregator(cfg)
}

func buildProviders(cfg AggregatorConfig) ([]configuredProvider, error) {
	if len(cfg.Providers) > 0 {
		out := make([]configuredProvider, 0, len(cfg.Providers))
		for i, spec := range cfg.Providers {
			weight := spec.Weight
			if weight <= 0 && cfg.Weights != nil {
				weight = cfg.Weights[spec.Name]
			}
			if weight <= 0 {
				weight = 1.0
			}

			if spec.Engine != nil {
				name := string(spec.Name)
				if name == "" {
					name = spec.Engine.GetName()
				}
				if name == "" {
					name = fmt.Sprintf("provider-%d", i+1)
				}
				out = append(out, configuredProvider{
					name:   name,
					engine: spec.Engine,
					weight: weight,
				})
				continue
			}

			eng, err := buildBuiltinEngine(spec.Name, cfg)
			if err != nil {
				return nil, err
			}
			out = append(out, configuredProvider{
				name:   string(spec.Name),
				engine: eng,
				weight: weight,
			})
		}
		return out, nil
	}

	order := cfg.Priority
	if len(order) == 0 {
		if cfg.Bocha != nil {
			order = append(order, ProviderBocha)
		}
		if cfg.Tavily != nil {
			order = append(order, ProviderTavily)
		}
		if cfg.Jina != nil {
			order = append(order, ProviderJina)
		}
		if cfg.Zhipu != nil {
			order = append(order, ProviderZhipu)
		}
	}

	out := make([]configuredProvider, 0, len(order))
	seen := make(map[ProviderName]struct{}, len(order))
	for _, name := range order {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}

		eng, err := buildBuiltinEngine(name, cfg)
		if err != nil {
			return nil, err
		}
		weight := 1.0
		if cfg.Weights != nil && cfg.Weights[name] > 0 {
			weight = cfg.Weights[name]
		}
		out = append(out, configuredProvider{
			name:   string(name),
			engine: eng,
			weight: weight,
		})
	}
	return out, nil
}

func buildBuiltinEngine(name ProviderName, cfg AggregatorConfig) (omniserp.Engine, error) {
	switch name {
	case ProviderBocha:
		if cfg.Bocha == nil {
			return nil, fmt.Errorf("%w: bocha enabled in Priority/Providers without Bocha config", ErrInvalidConfig)
		}
		return bocha.New(*cfg.Bocha)
	case ProviderTavily:
		if cfg.Tavily == nil {
			return nil, fmt.Errorf("%w: tavily enabled in Priority/Providers without Tavily config", ErrInvalidConfig)
		}
		return tavily.New(*cfg.Tavily)
	case ProviderJina:
		if cfg.Jina == nil {
			return nil, fmt.Errorf("%w: jina enabled in Priority/Providers without Jina config", ErrInvalidConfig)
		}
		return jina.New(*cfg.Jina)
	case ProviderZhipu:
		if cfg.Zhipu == nil {
			return nil, fmt.Errorf("%w: zhipu enabled in Priority/Providers without Zhipu config", ErrInvalidConfig)
		}
		return zhipu.New(*cfg.Zhipu)
	default:
		return nil, fmt.Errorf("%w: unknown builtin provider %q", ErrInvalidConfig, name)
	}
}

// Search 执行聚合搜索并返回归一化后的 OrganicResult 切片。
//
// 行为：
//   - Failover 模式下按配置优先级顺序调用，成功即返回，失败切下一个；
//   - Fan-Out 模式下并发调用全部已启用搜索源，按规范化 URL 去重并合并排序；
//   - 全部源均失败时返回包装 ErrAllProvidersFailed 的聚合错误，可通过 errors.AsType[*ProviderError] 定位具体失败源。
func (a *Aggregator) Search(ctx context.Context, params omniserp.SearchParams) ([]omniserp.OrganicResult, error) {
	res, err := a.SearchDetailed(ctx, params)
	if err != nil {
		return nil, err
	}
	return res.Results, nil
}

// SearchDetailed 执行聚合搜索并返回完整观测信息，包括各搜索源耗时、状态码、是否命中缓存及可选 AnswerBox。
func (a *Aggregator) SearchDetailed(ctx context.Context, params omniserp.SearchParams) (*AggregateResult, error) {
	if ctx == nil {
		return nil, fmt.Errorf("omnifetch: nil context")
	}

	query := strings.TrimSpace(params.Query)
	if query == "" {
		return nil, ErrEmptyQuery
	}
	params.Query = query

	start := time.Now()
	cacheKey := buildCacheKey(params)
	if a.cache != nil {
		if results, answerBox, hit := a.cache.get(cacheKey, start); hit {
			agg := &AggregateResult{
				Results:       results,
				AnswerBox:     answerBox,
				CacheHit:      true,
				TotalDuration: time.Since(start),
			}
			a.emitTrace(ctx, *agg)
			return agg, nil
		}
	}

	var (
		agg *AggregateResult
		err error
	)
	switch a.mode {
	case ModeFanOut:
		agg, err = a.searchFanOut(ctx, params, start)
	default:
		agg, err = a.searchFailover(ctx, params, start)
	}

	if err == nil && a.cache != nil {
		a.cache.set(cacheKey, agg.Results, agg.AnswerBox, time.Now())
	}
	if agg != nil {
		a.emitTrace(ctx, *agg)
	}
	return agg, err
}

func (a *Aggregator) emitTrace(ctx context.Context, res AggregateResult) {
	if a.onTrace != nil {
		a.onTrace(ctx, res)
	}
}

func (a *Aggregator) searchFailover(ctx context.Context, params omniserp.SearchParams, start time.Time) (*AggregateResult, error) {
	traces := make([]ProviderTrace, 0, len(a.providers))
	providerErrs := make([]error, 0, len(a.providers))

	for _, p := range a.providers {
		if ctxErr := ctx.Err(); ctxErr != nil {
			pErr := wrapProviderError(p.name, cmp.Or(context.Cause(ctx), ctxErr))
			providerErrs = append(providerErrs, pErr)
			break
		}

		pStart := time.Now()
		res, err := p.engine.Search(ctx, params)
		dur := time.Since(pStart)

		if err != nil {
			pErr := wrapProviderError(p.name, err)
			traces = append(traces, ProviderTrace{
				Provider:   p.name,
				Success:    false,
				Duration:   dur,
				StatusCode: pErr.StatusCode,
				Err:        pErr,
			})
			providerErrs = append(providerErrs, pErr)
			continue
		}

		organic, answerBox, _ := extractProviderOutput(p.name, res)
		traces = append(traces, ProviderTrace{
			Provider:    p.name,
			Success:     true,
			Duration:    dur,
			ResultCount: len(organic),
		})
		return &AggregateResult{
			Results:       organic,
			AnswerBox:     answerBox,
			Traces:        traces,
			TotalDuration: time.Since(start),
		}, nil
	}

	agg := &AggregateResult{
		Traces:        traces,
		TotalDuration: time.Since(start),
	}
	return agg, fmt.Errorf("%w: %w", ErrAllProvidersFailed, errors.Join(providerErrs...))
}

type fanOutOutcome struct {
	provider  string
	weight    float64
	trace     ProviderTrace
	organic   []omniserp.OrganicResult
	answerBox *omniserp.AnswerBox
	scores    map[string]float64
	err       error
}

func (a *Aggregator) searchFanOut(ctx context.Context, params omniserp.SearchParams, start time.Time) (*AggregateResult, error) {
	outcomes := make([]fanOutOutcome, len(a.providers))
	var wg sync.WaitGroup

	for i, p := range a.providers {
		wg.Go(func() {
			pStart := time.Now()
			res, err := p.engine.Search(ctx, params)
			dur := time.Since(pStart)

			if err != nil {
				pErr := wrapProviderError(p.name, err)
				outcomes[i] = fanOutOutcome{
					provider: p.name,
					weight:   p.weight,
					trace: ProviderTrace{
						Provider:   p.name,
						Success:    false,
						Duration:   dur,
						StatusCode: pErr.StatusCode,
						Err:        pErr,
					},
					err: pErr,
				}
				return
			}

			organic, answerBox, scores := extractProviderOutput(p.name, res)
			if a.perProviderTopN > 0 && len(organic) > a.perProviderTopN {
				organic = organic[:a.perProviderTopN]
			}
			outcomes[i] = fanOutOutcome{
				provider:  p.name,
				weight:    p.weight,
				organic:   organic,
				answerBox: answerBox,
				scores:    scores,
				trace: ProviderTrace{
					Provider:    p.name,
					Success:     true,
					Duration:    dur,
					ResultCount: len(organic),
				},
			}
		})
	}
	wg.Wait()

	traces := make([]ProviderTrace, 0, len(outcomes))
	providerErrs := make([]error, 0, len(outcomes))
	ranked := make([]internal.RankedResult, 0, len(outcomes)*10)
	var answerBox *omniserp.AnswerBox
	anySuccess := false

	for _, out := range outcomes {
		traces = append(traces, out.trace)
		if out.err != nil {
			providerErrs = append(providerErrs, out.err)
			continue
		}
		anySuccess = true
		if answerBox == nil && out.answerBox != nil {
			answerBox = internal.CloneAnswerBox(out.answerBox)
		}
		for posIdx, r := range out.organic {
			pos := r.Position
			if pos <= 0 {
				pos = posIdx + 1
			}
			ranked = append(ranked, internal.RankedResult{
				Provider: out.provider,
				Weight:   out.weight,
				Position: pos,
				Score:    out.scores[r.Link],
				Result:   r,
			})
		}
	}

	if !anySuccess {
		agg := &AggregateResult{
			Traces:        traces,
			TotalDuration: time.Since(start),
		}
		return agg, fmt.Errorf("%w: %w", ErrAllProvidersFailed, errors.Join(providerErrs...))
	}

	merged := internal.MergeAndDedup(ranked, a.rankStrategy)
	return &AggregateResult{
		Results:       merged,
		AnswerBox:     answerBox,
		Traces:        traces,
		TotalDuration: time.Since(start),
	}, nil
}

func extractProviderOutput(provider string, res *omniserp.SearchResult) ([]omniserp.OrganicResult, *omniserp.AnswerBox, map[string]float64) {
	if res == nil {
		return nil, nil, nil
	}
	norm, ok := internal.ExtractNormalized(res)
	if !ok {
		return nil, nil, nil
	}
	organic := make([]omniserp.OrganicResult, len(norm.OrganicResults))
	for i, r := range norm.OrganicResults {
		if r.Link == "" && r.URL != "" {
			r.Link = r.URL
		}
		if r.URL == "" && r.Link != "" {
			r.URL = r.Link
		}
		if r.Domain == "" && r.Link != "" {
			r.Domain = internal.ExtractDomain(r.Link)
		}
		if r.Position <= 0 {
			r.Position = i + 1
		}
		organic[i] = r
	}

	var scores map[string]float64
	if provider == string(ProviderTavily) && res.Raw != "" {
		if parsed, err := tavily.ParseRaw(res.Raw); err == nil && len(parsed.Results) > 0 {
			scores = make(map[string]float64, len(parsed.Results))
			for _, item := range parsed.Results {
				scores[item.URL] = item.Score
			}
		}
	}

	return organic, internal.CloneAnswerBox(norm.AnswerBox), scores
}

func wrapProviderError(provider string, err error) *ProviderError {
	if existing, ok := errors.AsType[*ProviderError](err); ok {
		return existing
	}
	if apiErr, ok := errors.AsType[*internal.APIError](err); ok {
		return &ProviderError{
			Provider:   cmp.Or(apiErr.Provider, provider),
			StatusCode: apiErr.StatusCode,
			Message:    apiErr.Message,
			Err:        err,
		}
	}
	return &ProviderError{
		Provider: provider,
		Message:  err.Error(),
		Err:      err,
	}
}

func buildCacheKey(params omniserp.SearchParams) string {
	return strings.Join([]string{
		params.Query,
		strconv.Itoa(params.NumResults),
		params.Language,
		params.Country,
		params.Location,
	}, "|")
}

// GetSupportedProviders 返回已启用的搜索源名称切片副本。
func (a *Aggregator) GetSupportedProviders() []string {
	names := make([]string, len(a.providers))
	for i, p := range a.providers {
		names[i] = p.name
	}
	return slices.Clone(names)
}
