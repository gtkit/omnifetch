// Package tavily 提供基于 Tavily Search API 的 omniserp.Engine 适配器实现。
package tavily

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/plexusone/omniserp"
	omniserpclient "github.com/plexusone/omniserp/client"

	json "github.com/gtkit/json/v2"
	"github.com/gtkit/omnifetch/internal"
)

const (
	// DefaultBaseURL 为 Tavily 官方 Search API 基础地址。
	DefaultBaseURL = "https://api.tavily.com"
	// DefaultSearchDepth 为默认搜索深度（basic 消耗 1 credit，advanced 消耗 2 credits）。
	DefaultSearchDepth = "basic"
	// EngineName 为 Tavily 引擎在 OmniSerp 注册表中的名称。
	EngineName = "tavily"
	// EngineVersion 为本适配器的语义版本号。
	EngineVersion = "1.0.0"

	// DefaultMaxResults 为 Tavily 默认返回条数。
	DefaultMaxResults = 10
	// MinResults 为 Tavily 允许的最小返回条数。
	MinResults = 1
	// MaxResults 为 Tavily 规格允许的最大返回条数（严格满足 0 < x < 20）。
	MaxResults = 19

	// EnvAPIKey 为 Tavily API Key 环境变量名。
	EnvAPIKey = "TAVILY_API_KEY"
	// EnvBaseURL 为 Tavily 自定义 Base URL 环境变量名。
	EnvBaseURL = "TAVILY_BASE_URL"
	// EnvSearchDepth 为 Tavily 搜索深度环境变量名（basic 或 advanced）。
	EnvSearchDepth = "TAVILY_SEARCH_DEPTH"

	searchPath   = "/search"
	topicGeneral = "general"
	topicNews    = "news"
)

// ErrOperationNotSupported 表示当前引擎不支持该 OmniSerp 操作。
var ErrOperationNotSupported = omniserpclient.ErrOperationNotSupported

// Config 定义 Tavily 搜索适配器的显式配置项，禁止依赖隐式外部配置文件。
type Config struct {
	APIKey            string        // 必填，Tavily API Key（环境变量 TAVILY_API_KEY）
	BaseURL           string        // 可选，默认 https://api.tavily.com（环境变量 TAVILY_BASE_URL）
	SearchDepth       string        // 可选，basic | advanced，默认 basic（环境变量 TAVILY_SEARCH_DEPTH）
	TimeRange         string        // 可选，day | week | month | year | ""
	IncludeAnswer     *bool         // 可选，是否返回 LLM answer 映射到 AnswerBox，默认 true
	IncludeRawContent bool          // 可选，是否包含原始网页正文，默认 false
	IncludeDomains    []string      // 可选，限定包含的域名白名单
	ExcludeDomains    []string      // 可选，排除的域名黑名单
	Timeout           time.Duration // 可选，单次搜索超时，默认 15s
	MaxRetries        int           // 可选，最大重试次数；0 使用默认值(2)，负数表示禁用重试
	InitialBackoff    time.Duration // 可选，初始退避时长，默认 200ms
	MaxBackoff        time.Duration // 可选，最大退避时长，默认 5s
	MaxRequestBytes   int64         // 可选，请求体最大字节数，默认 1 MiB
	MaxResponseBytes  int64         // 可选，响应体最大字节数，默认 4 MiB
	HTTPClient        *http.Client  // 可选，自定义底层 HTTP 客户端
}

// ConfigFromEnv 从环境变量读取 Tavily 配置（TAVILY_API_KEY、TAVILY_BASE_URL、TAVILY_SEARCH_DEPTH）。
func ConfigFromEnv() Config {
	return Config{
		APIKey:      strings.TrimSpace(os.Getenv(EnvAPIKey)),
		BaseURL:     strings.TrimSpace(os.Getenv(EnvBaseURL)),
		SearchDepth: strings.TrimSpace(os.Getenv(EnvSearchDepth)),
	}
}

// FromEnv 使用环境变量中的配置构造 Tavily Engine 实例。
// 当 TAVILY_API_KEY 缺失或 TAVILY_SEARCH_DEPTH 非法时返回带字段名的错误。
func FromEnv() (*Engine, error) {
	return New(ConfigFromEnv())
}

type searchRequest struct {
	Query             string   `json:"query"`
	MaxResults        int      `json:"max_results"`
	SearchDepth       string   `json:"search_depth"`
	Topic             string   `json:"topic"`
	TimeRange         *string  `json:"time_range"`
	IncludeAnswer     bool     `json:"include_answer"`
	IncludeRawContent bool     `json:"include_raw_content"`
	IncludeDomains    []string `json:"include_domains"`
	ExcludeDomains    []string `json:"exclude_domains"`
}

// Response 表示 Tavily /search 接口的完整原始响应结构。
type Response struct {
	Query        string       `json:"query"`
	Answer       string       `json:"answer,omitzero"`
	ResponseTime float64      `json:"response_time,omitzero"`
	Results      []ResultItem `json:"results,omitzero"`
}

// ResultItem 表示 Tavily 单条搜索结果，保留相关度 score、原始内容与图标字段。
type ResultItem struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Content       string  `json:"content"`
	Score         float64 `json:"score"`
	RawContent    string  `json:"raw_content,omitzero"`
	Favicon       string  `json:"favicon,omitzero"`
	PublishedDate string  `json:"published_date,omitzero"`
}

// ParseRaw 将 SearchResult.Raw 解析为强类型 Tavily 响应结构体，用于读取 score、raw_content 等字段。
func ParseRaw(raw string) (*Response, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("tavily: raw response is empty")
	}
	var resp Response
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		return nil, fmt.Errorf("tavily: parse raw response: %w", err)
	}
	return &resp, nil
}

// Engine 实现 Tavily 的 omniserp.Engine 接口。
// Engine 构造后所有字段只读，可安全在多个 goroutine 间并发调用。
type Engine struct {
	apiKey            string
	endpoint          string
	searchDepth       string
	timeRange         string
	includeAnswer     bool
	includeRawContent bool
	includeDomains    []string
	excludeDomains    []string
	client            *internal.Client
}

// 编译期接口合规断言。
var _ omniserp.Engine = (*Engine)(nil)

// New 根据显式 Config 构造 Tavily Engine 实例。
//
// 入参校验：
//   - Config.APIKey 为必填项，缺失时返回带字段名与环境变量名的错误；
//   - Config.SearchDepth 仅允许为空、"basic" 或 "advanced"；
//   - Config.TimeRange 仅允许为空、"day"、"week"、"month" 或 "year"。
func New(cfg Config) (*Engine, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("tavily: Config.APIKey is required (env %s)", EnvAPIKey)
	}

	endpoint, err := resolveEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	depth := strings.ToLower(strings.TrimSpace(cfg.SearchDepth))
	if depth == "" {
		depth = DefaultSearchDepth
	}
	if depth != "basic" && depth != "advanced" {
		return nil, fmt.Errorf("tavily: invalid Config.SearchDepth %q (must be basic or advanced)", cfg.SearchDepth)
	}

	timeRange := strings.ToLower(strings.TrimSpace(cfg.TimeRange))
	switch timeRange {
	case "", "day", "week", "month", "year":
	default:
		return nil, fmt.Errorf("tavily: invalid Config.TimeRange %q", cfg.TimeRange)
	}

	includeAnswer := true
	if cfg.IncludeAnswer != nil {
		includeAnswer = *cfg.IncludeAnswer
	}

	maxRetries := cfg.MaxRetries
	if cfg.MaxRetries == 0 {
		maxRetries = internal.DefaultMaxRetries
	}

	client := internal.NewClient(internal.HTTPConfig{
		Provider:         EngineName,
		Timeout:          cfg.Timeout,
		MaxRetries:       maxRetries,
		InitialBackoff:   cfg.InitialBackoff,
		MaxBackoff:       cfg.MaxBackoff,
		MaxRequestBytes:  cfg.MaxRequestBytes,
		MaxResponseBytes: cfg.MaxResponseBytes,
		HTTPClient:       cfg.HTTPClient,
	})

	return &Engine{
		apiKey:            apiKey,
		endpoint:          endpoint,
		searchDepth:       depth,
		timeRange:         timeRange,
		includeAnswer:     includeAnswer,
		includeRawContent: cfg.IncludeRawContent,
		includeDomains:    nonNilSliceCopy(cfg.IncludeDomains),
		excludeDomains:    nonNilSliceCopy(cfg.ExcludeDomains),
		client:            client,
	}, nil
}

func resolveEndpoint(rawBase string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("tavily: invalid Config.BaseURL %q", rawBase)
	}
	if strings.HasSuffix(u.Path, searchPath) {
		return u.String(), nil
	}
	return base + searchPath, nil
}

func nonNilSliceCopy(src []string) []string {
	if len(src) == 0 {
		return []string{}
	}
	return slices.Clone(src)
}

// GetName 返回引擎名称 "tavily"。
func (e *Engine) GetName() string {
	return EngineName
}

// GetVersion 返回引擎适配器版本号。
func (e *Engine) GetVersion() string {
	return EngineVersion
}

// GetSupportedTools 返回本引擎支持的 OmniSerp 标准工具名称列表。
func (e *Engine) GetSupportedTools() []string {
	return []string{
		omniserpclient.OpSearch,
		omniserpclient.OpSearchNews,
	}
}

// Search 调用 Tavily 执行通用网页搜索（topic="general"），返回归一化结果与可选 LLM AnswerBox。
func (e *Engine) Search(ctx context.Context, params omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return e.searchWithTopic(ctx, params, topicGeneral)
}

// SearchNews 调用 Tavily 执行新闻搜索（topic="news"），同时填充 OrganicResults 与 NewsResults。
func (e *Engine) SearchNews(ctx context.Context, params omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return e.searchWithTopic(ctx, params, topicNews)
}

func (e *Engine) searchWithTopic(ctx context.Context, params omniserp.SearchParams, topic string) (*omniserp.SearchResult, error) {
	query := strings.TrimSpace(params.Query)
	if query == "" {
		return nil, fmt.Errorf("tavily: %w", internal.ErrEmptyQuery)
	}

	var timeRangePtr *string
	if e.timeRange != "" {
		timeRangePtr = &e.timeRange
	}

	reqBody, err := json.Marshal(searchRequest{
		Query:             query,
		MaxResults:        internal.ClampInt(params.NumResults, DefaultMaxResults, MinResults, MaxResults),
		SearchDepth:       e.searchDepth,
		Topic:             topic,
		TimeRange:         timeRangePtr,
		IncludeAnswer:     e.includeAnswer,
		IncludeRawContent: e.includeRawContent,
		IncludeDomains:    e.includeDomains,
		ExcludeDomains:    e.excludeDomains,
	})
	if err != nil {
		return nil, fmt.Errorf("tavily: marshal request: %w", err)
	}

	headers := map[string]string{
		"Authorization": "Bearer " + e.apiKey,
		"Content-Type":  "application/json",
	}

	rawBody, statusCode, err := e.client.DoJSON(ctx, http.MethodPost, e.endpoint, headers, reqBody)
	if err != nil {
		return nil, err
	}

	var parsed Response
	if err := json.Unmarshal(rawBody, &parsed); err != nil {
		return nil, &internal.APIError{
			Provider:   EngineName,
			StatusCode: statusCode,
			Message:    "decode response JSON failed",
			Err:        err,
		}
	}

	normalized := normalizeResponse(query, params, topic, &parsed, string(rawBody))
	return &omniserp.SearchResult{
		Data: normalized,
		Raw:  string(rawBody),
	}, nil
}

func normalizeResponse(query string, params omniserp.SearchParams, topic string, resp *Response, raw string) *omniserp.NormalizedSearchResult {
	normalized := &omniserp.NormalizedSearchResult{
		SearchMetadata: omniserp.SearchMetadata{
			Engine:    EngineName,
			Query:     query,
			Location:  params.Location,
			Language:  params.Language,
			Country:   params.Country,
			TimeTaken: resp.ResponseTime,
		},
		Raw: &omniserp.SearchResult{
			Data: resp,
			Raw:  raw,
		},
	}

	if answer := strings.TrimSpace(resp.Answer); answer != "" {
		normalized.AnswerBox = &omniserp.AnswerBox{
			Type:   "llm_answer",
			Answer: answer,
			Source: EngineName,
		}
	}

	organic := make([]omniserp.OrganicResult, 0, len(resp.Results))
	var news []omniserp.NewsResult
	if topic == topicNews {
		news = make([]omniserp.NewsResult, 0, len(resp.Results))
	}

	for i, item := range resp.Results {
		domain := internal.ExtractDomain(item.URL)
		content := strings.TrimSpace(item.Content)
		title := strings.TrimSpace(item.Title)
		date := strings.TrimSpace(item.PublishedDate)

		organic = append(organic, omniserp.OrganicResult{
			Position: i + 1,
			Title:    title,
			Link:     item.URL,
			URL:      item.URL,
			Snippet:  content,
			Domain:   domain,
			Date:     date,
		})

		if topic == topicNews {
			news = append(news, omniserp.NewsResult{
				Position: i + 1,
				Title:    title,
				Link:     item.URL,
				Source:   domain,
				Date:     date,
				Snippet:  content,
			})
		}
	}

	normalized.OrganicResults = organic
	normalized.NewsResults = news
	return normalized
}

// SearchImages Tavily 不支持图片搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchImages(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchImages: %w", ErrOperationNotSupported)
}

// SearchVideos Tavily 不支持视频搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchVideos(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchVideos: %w", ErrOperationNotSupported)
}

// SearchPlaces Tavily 不支持地点搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchPlaces(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchPlaces: %w", ErrOperationNotSupported)
}

// SearchMaps Tavily 不支持地图搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchMaps(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchMaps: %w", ErrOperationNotSupported)
}

// SearchReviews Tavily 不支持评价搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchReviews(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchReviews: %w", ErrOperationNotSupported)
}

// SearchShopping Tavily 不支持购物搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchShopping(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchShopping: %w", ErrOperationNotSupported)
}

// SearchScholar Tavily 不支持学术搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchScholar(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchScholar: %w", ErrOperationNotSupported)
}

// SearchLens Tavily 不支持视觉识图搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchLens(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchLens: %w", ErrOperationNotSupported)
}

// SearchAutocomplete Tavily 不支持搜索补全建议，返回 ErrOperationNotSupported。
func (e *Engine) SearchAutocomplete(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: SearchAutocomplete: %w", ErrOperationNotSupported)
}

// ScrapeWebpage Tavily 搜索适配器未启用单独网页抓取接口，返回 ErrOperationNotSupported。
func (e *Engine) ScrapeWebpage(context.Context, omniserp.ScrapeParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("tavily: ScrapeWebpage: %w", ErrOperationNotSupported)
}
