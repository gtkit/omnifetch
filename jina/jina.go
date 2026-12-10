// Package jina 提供基于 Jina Search（s.jina.ai）与 Jina Reader（r.jina.ai）的 omniserp.Engine 适配器实现。
package jina

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/plexusone/omniserp"
	omniserpclient "github.com/plexusone/omniserp/client"

	json "github.com/gtkit/json/v2"
	"github.com/gtkit/omnifetch/internal"
)

const (
	// DefaultBaseURL 为 Jina 搜索端点基础地址。
	DefaultBaseURL = "https://s.jina.ai"
	// DefaultReaderBaseURL 为 Jina 网页正文转 Markdown 抓取端点基础地址。
	DefaultReaderBaseURL = "https://r.jina.ai"
	// EngineName 为 Jina 引擎在 OmniSerp 注册表中的名称。
	EngineName = "jina"
	// EngineVersion 为本适配器的语义版本号。
	EngineVersion = "1.0.0"

	// DefaultMaxSnippetChars 为 Jina 归一化 Snippet 的默认字符上限。
	DefaultMaxSnippetChars = 500
	// DefaultTimeout 为 Jina 搜索与抓取的默认超时时间（网页抓取通常较搜索略久）。
	DefaultTimeout = 20 * time.Second
	// DefaultMaxRetries 为 Jina 默认最大重试次数（针对 100 RPM 限流的 429 退避）。
	DefaultMaxRetries = 3
	// DefaultInitialBackoff 为 Jina 429/5xx 初始退避时长。
	DefaultInitialBackoff = 500 * time.Millisecond
	// DefaultMaxBackoff 为 Jina 最大退避时长。
	DefaultMaxBackoff = 10 * time.Second
	// DefaultMaxResponseBytes 为 Jina 默认最大响应体限制（8 MiB，适配长网页 Markdown 正文）。
	DefaultMaxResponseBytes int64 = 8 << 20

	// EnvAPIKey 为 Jina API Key 环境变量名。
	EnvAPIKey = "JINA_API_KEY"
	// EnvBaseURL 为 Jina 搜索 Base URL 环境变量名。
	EnvBaseURL = "JINA_BASE_URL"
	// EnvReaderBaseURL 为 Jina 抓取 Reader Base URL 环境变量名。
	EnvReaderBaseURL = "JINA_READER_BASE_URL"

	shortDescriptionThreshold = 80
)

// ErrOperationNotSupported 表示当前引擎不支持该 OmniSerp 操作。
var ErrOperationNotSupported = omniserpclient.ErrOperationNotSupported

// Config 定义 Jina 搜索与网页抓取适配器的显式配置项，禁止依赖隐式外部配置文件。
type Config struct {
	APIKey           string        // 必填，Jina API Key（s.jina.ai 无 Key 会被拦截，环境变量 JINA_API_KEY）
	BaseURL          string        // 可选，搜索基础地址，默认 https://s.jina.ai（环境变量 JINA_BASE_URL）
	ReaderBaseURL    string        // 可选，抓取基础地址，默认 https://r.jina.ai（环境变量 JINA_READER_BASE_URL）
	MaxSnippetChars  int           // 可选，摘要最大字符数，默认 500
	Timeout          time.Duration // 可选，默认 20s
	MaxRetries       int           // 可选，默认 3（支持 429 退避）；负数表示禁用重试
	InitialBackoff   time.Duration // 可选，默认 500ms
	MaxBackoff       time.Duration // 可选，默认 10s
	MaxRequestBytes  int64         // 可选，默认 1 MiB
	MaxResponseBytes int64         // 可选，默认 8 MiB
	HTTPClient       *http.Client  // 可选，自定义底层 HTTP 客户端
}

// ConfigFromEnv 从环境变量读取 Jina 配置（JINA_API_KEY、JINA_BASE_URL、JINA_READER_BASE_URL）。
func ConfigFromEnv() Config {
	return Config{
		APIKey:        strings.TrimSpace(os.Getenv(EnvAPIKey)),
		BaseURL:       strings.TrimSpace(os.Getenv(EnvBaseURL)),
		ReaderBaseURL: strings.TrimSpace(os.Getenv(EnvReaderBaseURL)),
	}
}

// FromEnv 使用环境变量中的配置构造 Jina Engine 实例。
// 当 JINA_API_KEY 缺失时返回带字段名的校验错误。
func FromEnv() (*Engine, error) {
	return New(ConfigFromEnv())
}

// Usage 表示 Jina 接口返回的 token 用量统计。
type Usage struct {
	Tokens int `json:"tokens,omitzero"`
}

// SearchItem 表示 s.jina.ai 返回的单条搜索结果。
type SearchItem struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description,omitzero"`
	Content     string `json:"content,omitzero"`
	Usage       *Usage `json:"usage,omitzero"`
}

// SearchData 表示 s.jina.ai 响应中的 data 对象。
type SearchData struct {
	Results []SearchItem `json:"results,omitzero"`
}

// SearchResponse 表示 s.jina.ai 搜索接口的完整结构化响应。
type SearchResponse struct {
	Code   int         `json:"code,omitzero"`
	Status int         `json:"status,omitzero"`
	Data   *SearchData `json:"data,omitzero"`
	Usage  *Usage      `json:"usage,omitzero"`
}

// ScrapeResult 表示 r.jina.ai 网页抓取的结构化结果，作为 ScrapeWebpage 返回的 SearchResult.Data。
type ScrapeResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description,omitzero"`
	Content     string `json:"content"`
	Usage       *Usage `json:"usage,omitzero"`
}

// ScrapeResponse 表示 r.jina.ai 抓取接口的完整原始 JSON 响应。
type ScrapeResponse struct {
	Code   int           `json:"code,omitzero"`
	Status int           `json:"status,omitzero"`
	Data   *ScrapeResult `json:"data,omitzero"`
	Usage  *Usage        `json:"usage,omitzero"`
}

type rawSearchEnvelope struct {
	Code   int             `json:"code,omitzero"`
	Status int             `json:"status,omitzero"`
	Data   json.RawMessage `json:"data,omitzero"`
	Usage  *Usage          `json:"usage,omitzero"`
}

// ParseSearchRaw 将搜索接口的 SearchResult.Raw 解析为强类型 SearchResponse，便于读取完整正文与 tokens 用量。
func ParseSearchRaw(raw string) (*SearchResponse, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("jina: raw search response is empty")
	}
	var env rawSearchEnvelope
	if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
		return nil, fmt.Errorf("jina: parse raw search response: %w", err)
	}
	resp := &SearchResponse{
		Code:   env.Code,
		Status: env.Status,
		Usage:  env.Usage,
	}

	rawData := bytes.TrimSpace(env.Data)
	if len(rawData) == 0 || bytes.Equal(rawData, []byte("null")) {
		return resp, nil
	}
	// 兼容 data.results[] 对象格式及部分端点直接返回 data: [...] 数组格式。
	if rawData[0] == '[' {
		var items []SearchItem
		if err := json.Unmarshal(rawData, &items); err != nil {
			return nil, fmt.Errorf("jina: parse search data array: %w", err)
		}
		resp.Data = &SearchData{Results: items}
		return resp, nil
	}

	var data SearchData
	if err := json.Unmarshal(rawData, &data); err != nil {
		return nil, fmt.Errorf("jina: parse search data object: %w", err)
	}
	resp.Data = &data
	return resp, nil
}

// ParseScrapeRaw 将 ScrapeWebpage 返回的 SearchResult.Raw 解析为强类型 ScrapeResponse。
func ParseScrapeRaw(raw string) (*ScrapeResponse, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, fmt.Errorf("jina: raw scrape response is empty")
	}
	var resp ScrapeResponse
	if err := json.Unmarshal([]byte(trimmed), &resp); err != nil {
		return nil, fmt.Errorf("jina: parse raw scrape response: %w", err)
	}
	return &resp, nil
}

// Engine 实现 Jina Search 与 Jina Reader 的 omniserp.Engine 接口。
// Engine 构造后所有字段只读，可安全在多个 goroutine 间并发调用。
type Engine struct {
	apiKey          string
	searchBaseURL   string
	readerBaseURL   string
	maxSnippetChars int
	client          *internal.Client
}

// 编译期接口合规断言。
var _ omniserp.Engine = (*Engine)(nil)

// New 根据显式 Config 构造 Jina Engine 实例。
//
// 入参校验：
//   - Config.APIKey 为必填项，无 key 调用 s.jina.ai 会被阻断；
//   - Config.BaseURL 与 Config.ReaderBaseURL 必须为合法 http/https URL。
func New(cfg Config) (*Engine, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("jina: Config.APIKey is required (env %s)", EnvAPIKey)
	}

	searchBase, err := normalizeBaseURL(cfg.BaseURL, DefaultBaseURL, "Config.BaseURL")
	if err != nil {
		return nil, err
	}
	readerBase, err := normalizeBaseURL(cfg.ReaderBaseURL, DefaultReaderBaseURL, "Config.ReaderBaseURL")
	if err != nil {
		return nil, err
	}

	maxSnippetChars := cfg.MaxSnippetChars
	if maxSnippetChars <= 0 {
		maxSnippetChars = DefaultMaxSnippetChars
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxRetries := cfg.MaxRetries
	if maxRetries == 0 {
		maxRetries = DefaultMaxRetries
	}
	initialBackoff := cfg.InitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = DefaultInitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}
	maxRespBytes := cfg.MaxResponseBytes
	if maxRespBytes <= 0 {
		maxRespBytes = DefaultMaxResponseBytes
	}

	client := internal.NewClient(internal.HTTPConfig{
		Provider:         EngineName,
		Timeout:          timeout,
		MaxRetries:       maxRetries,
		InitialBackoff:   initialBackoff,
		MaxBackoff:       maxBackoff,
		MaxRequestBytes:  cfg.MaxRequestBytes,
		MaxResponseBytes: maxRespBytes,
		HTTPClient:       cfg.HTTPClient,
	})

	return &Engine{
		apiKey:          apiKey,
		searchBaseURL:   searchBase,
		readerBaseURL:   readerBase,
		maxSnippetChars: maxSnippetChars,
		client:          client,
	}, nil
}

func normalizeBaseURL(raw, fallback, field string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	if base == "" {
		base = fallback
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("jina: invalid %s %q", field, raw)
	}
	return base, nil
}

// GetName 返回引擎名称 "jina"。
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
		omniserpclient.OpScrapeWebpage,
	}
}

// Search 调用 Jina 搜索端点（GET <BaseURL>/<urlencoded query>）执行网页搜索。
// 强制携带 Authorization: Bearer <key> 与 Accept: application/json 请求头，内置 429 指数退避重试。
func (e *Engine) Search(ctx context.Context, params omniserp.SearchParams) (*omniserp.SearchResult, error) {
	query := strings.TrimSpace(params.Query)
	if query == "" {
		return nil, fmt.Errorf("jina: %w", internal.ErrEmptyQuery)
	}

	endpoint := e.searchBaseURL + "/" + url.PathEscape(query)
	rawBody, statusCode, err := e.client.DoJSON(ctx, http.MethodGet, endpoint, e.authHeaders(), nil)
	if err != nil {
		return nil, err
	}

	parsed, err := ParseSearchRaw(string(rawBody))
	if err != nil {
		return nil, &internal.APIError{
			Provider:   EngineName,
			StatusCode: statusCode,
			Message:    "decode search response JSON failed",
			Err:        err,
		}
	}

	normalized := e.normalizeSearchResponse(query, params, parsed, string(rawBody))
	return &omniserp.SearchResult{
		Data: normalized,
		Raw:  string(rawBody),
	}, nil
}

func (e *Engine) normalizeSearchResponse(query string, params omniserp.SearchParams, resp *SearchResponse, raw string) *omniserp.NormalizedSearchResult {
	normalized := &omniserp.NormalizedSearchResult{
		SearchMetadata: omniserp.SearchMetadata{
			Engine:   EngineName,
			Query:    query,
			Location: params.Location,
			Language: params.Language,
			Country:  params.Country,
		},
		Raw: &omniserp.SearchResult{
			Data: resp,
			Raw:  raw,
		},
	}

	if resp.Data == nil || len(resp.Data.Results) == 0 {
		return normalized
	}

	items := resp.Data.Results
	if params.NumResults > 0 && params.NumResults < len(items) {
		items = items[:params.NumResults]
	}

	organic := make([]omniserp.OrganicResult, 0, len(items))
	for i, item := range items {
		snippet := e.buildSnippet(item.Description, item.Content)
		organic = append(organic, omniserp.OrganicResult{
			Position: i + 1,
			Title:    strings.TrimSpace(item.Title),
			Link:     item.URL,
			URL:      item.URL,
			Snippet:  snippet,
			Domain:   internal.ExtractDomain(item.URL),
		})
	}
	normalized.OrganicResults = organic
	return normalized
}

func (e *Engine) buildSnippet(description, content string) string {
	desc := internal.CleanSnippet(description, e.maxSnippetChars)
	body := internal.CleanSnippet(content, e.maxSnippetChars)
	if desc == "" {
		return body
	}
	// description 较短且有正文时，使用 content 做补充以提升摘要信息密度
	if body != "" && utf8.RuneCountInString(desc) < shortDescriptionThreshold {
		return internal.CleanSnippet(desc+" - "+body, e.maxSnippetChars)
	}
	return desc
}

// ScrapeWebpage 调用 Jina Reader（GET <ReaderBaseURL>/<target-url>）将指定网页转为 Markdown 正文。
// 返回的 *omniserp.SearchResult 中 Data 为 *ScrapeResult，Raw 为原始 JSON 字符串。
func (e *Engine) ScrapeWebpage(ctx context.Context, params omniserp.ScrapeParams) (*omniserp.SearchResult, error) {
	targetURL := strings.TrimSpace(params.URL)
	u, err := url.Parse(targetURL)
	if targetURL == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, &internal.APIError{
			Provider: EngineName,
			Message:  fmt.Sprintf("invalid ScrapeParams.URL %q", params.URL),
			Err:      fmt.Errorf("omnifetch: invalid scrape url"),
		}
	}

	endpoint := e.readerBaseURL + "/" + targetURL
	rawBody, statusCode, err := e.client.DoJSON(ctx, http.MethodGet, endpoint, e.authHeaders(), nil)
	if err != nil {
		return nil, err
	}

	parsed, err := ParseScrapeRaw(string(rawBody))
	if err != nil {
		return nil, &internal.APIError{
			Provider:   EngineName,
			StatusCode: statusCode,
			Message:    "decode scrape response JSON failed",
			Err:        err,
		}
	}

	result := &ScrapeResult{URL: targetURL}
	if parsed.Data != nil {
		result.Title = strings.TrimSpace(parsed.Data.Title)
		result.URL = cmp.Or(strings.TrimSpace(parsed.Data.URL), targetURL)
		result.Description = strings.TrimSpace(parsed.Data.Description)
		result.Content = parsed.Data.Content
		result.Usage = cmp.Or(parsed.Data.Usage, parsed.Usage)
	} else {
		result.Usage = parsed.Usage
	}

	return &omniserp.SearchResult{
		Data: result,
		Raw:  string(rawBody),
	}, nil
}

func (e *Engine) authHeaders() map[string]string {
	return map[string]string{
		"Authorization": "Bearer " + e.apiKey,
		"Accept":        "application/json",
	}
}

// SearchNews Jina 不支持专门的新闻搜索端点，返回 ErrOperationNotSupported。
func (e *Engine) SearchNews(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchNews: %w", ErrOperationNotSupported)
}

// SearchImages Jina 不支持图片搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchImages(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchImages: %w", ErrOperationNotSupported)
}

// SearchVideos Jina 不支持视频搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchVideos(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchVideos: %w", ErrOperationNotSupported)
}

// SearchPlaces Jina 不支持地点搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchPlaces(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchPlaces: %w", ErrOperationNotSupported)
}

// SearchMaps Jina 不支持地图搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchMaps(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchMaps: %w", ErrOperationNotSupported)
}

// SearchReviews Jina 不支持评价搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchReviews(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchReviews: %w", ErrOperationNotSupported)
}

// SearchShopping Jina 不支持购物搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchShopping(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchShopping: %w", ErrOperationNotSupported)
}

// SearchScholar Jina 不支持学术搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchScholar(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchScholar: %w", ErrOperationNotSupported)
}

// SearchLens Jina 不支持视觉识图搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchLens(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchLens: %w", ErrOperationNotSupported)
}

// SearchAutocomplete Jina 不支持搜索补全建议，返回 ErrOperationNotSupported。
func (e *Engine) SearchAutocomplete(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("jina: SearchAutocomplete: %w", ErrOperationNotSupported)
}
