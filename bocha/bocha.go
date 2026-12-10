// Package bocha 提供基于博查（Bocha）Web Search API 的 omniserp.Engine 适配器实现。
package bocha

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/plexusone/omniserp"
	omniserpclient "github.com/plexusone/omniserp/client"

	json "github.com/gtkit/json/v2"
	"github.com/gtkit/omnifetch/internal"
)

const (
	// DefaultBaseURL 为博查官方 Web Search 基础地址（亦兼容 https://api.bochaai.com）。
	DefaultBaseURL = "https://api.bocha.cn"
	// DefaultFreshness 为默认时间范围，不限制发布时间。
	DefaultFreshness = "noLimit"
	// EngineName 为博查引擎在 OmniSerp 注册表中的名称。
	EngineName = "bocha"
	// EngineVersion 为本适配器的语义版本号。
	EngineVersion = "1.0.0"

	// DefaultCount 为博查默认返回条数。
	DefaultCount = 10
	// MinCount 为博查允许的最小返回条数。
	MinCount = 1
	// MaxCount 为博查允许的最大返回条数。
	MaxCount = 50

	// EnvAPIKey 为博查 API Key 环境变量名。
	EnvAPIKey = "BOCHA_API_KEY"
	// EnvBaseURL 为博查自定义 Base URL 环境变量名。
	EnvBaseURL = "BOCHA_BASE_URL"

	webSearchPath = "/v1/web-search"
)

// ErrOperationNotSupported 表示当前引擎不支持该 OmniSerp 操作。
var ErrOperationNotSupported = omniserpclient.ErrOperationNotSupported

var dateRangePattern = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(\.\.\d{4}-\d{2}-\d{2})?$`)

// Config 定义博查搜索适配器的显式配置项，禁止依赖隐式外部配置文件。
type Config struct {
	APIKey           string        // 必填，博查 API Key（环境变量 BOCHA_API_KEY）
	BaseURL          string        // 可选，默认 https://api.bocha.cn（环境变量 BOCHA_BASE_URL）
	Freshness        string        // 可选，默认 noLimit，支持 oneDay/oneWeek/oneMonth/oneYear/YYYY-MM-DD/YYYY-MM-DD..YYYY-MM-DD
	Timeout          time.Duration // 可选，单次搜索超时，默认 15s
	MaxRetries       int           // 可选，429/5xx/网络错误最大重试次数，默认 2
	InitialBackoff   time.Duration // 可选，初始退避时长，默认 200ms
	MaxBackoff       time.Duration // 可选，最大退避时长，默认 5s
	MaxRequestBytes  int64         // 可选，请求体最大字节数，默认 1 MiB
	MaxResponseBytes int64         // 可选，响应体最大字节数，默认 4 MiB
	HTTPClient       *http.Client  // 可选，自定义底层 HTTP 客户端
}

// ConfigFromEnv 从环境变量读取博查配置（BOCHA_API_KEY、BOCHA_BASE_URL）。
func ConfigFromEnv() Config {
	return Config{
		APIKey:  strings.TrimSpace(os.Getenv(EnvAPIKey)),
		BaseURL: strings.TrimSpace(os.Getenv(EnvBaseURL)),
	}
}

// FromEnv 使用环境变量中的配置构造博查 Engine 实例。
// 当 BOCHA_API_KEY 缺失时返回带字段名的校验错误。
func FromEnv() (*Engine, error) {
	return New(ConfigFromEnv())
}

type searchRequest struct {
	Query     string `json:"query"`
	Count     int    `json:"count"`
	Freshness string `json:"freshness"`
	Summary   bool   `json:"summary"`
}

// Response 表示博查 /v1/web-search 接口的完整原始响应结构。
type Response struct {
	Code  int           `json:"code"`
	LogID string        `json:"log_id,omitzero"`
	Msg   *string       `json:"msg,omitzero"`
	Data  *ResponseData `json:"data,omitzero"`
}

// ResponseData 表示博查响应中的 data 容器。
type ResponseData struct {
	WebPages *WebPages `json:"webPages,omitzero"`
}

// WebPages 表示博查返回的网页结果集合。
type WebPages struct {
	TotalEstimatedMatches int64         `json:"totalEstimatedMatches,omitzero"`
	Value                 []WebPageItem `json:"value,omitzero"`
}

// WebPageItem 表示博查单条网页搜索结果，保留扩展字段供上层按需提取。
type WebPageItem struct {
	ID            string `json:"id,omitzero"`
	Name          string `json:"name"`
	URL           string `json:"url"`
	DisplayURL    string `json:"displayUrl,omitzero"`
	Snippet       string `json:"snippet"`
	Summary       string `json:"summary,omitzero"`
	SiteName      string `json:"siteName,omitzero"`
	SiteIcon      string `json:"siteIcon,omitzero"`
	DatePublished string `json:"datePublished,omitzero"`
}

// ParseRaw 将 SearchResult.Raw 解析为强类型博查响应结构体，用于读取 siteIcon、displayUrl、id 等扩展字段。
func ParseRaw(raw string) (*Response, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("bocha: raw response is empty")
	}
	var resp Response
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		return nil, fmt.Errorf("bocha: parse raw response: %w", err)
	}
	return &resp, nil
}

// Engine 实现博查 Web Search 的 omniserp.Engine 接口。
// Engine 构造后所有字段只读，可安全在多个 goroutine 间并发调用。
type Engine struct {
	apiKey    string
	endpoint  string
	freshness string
	client    *internal.Client
}

// 编译期接口合规断言。
var _ omniserp.Engine = (*Engine)(nil)

// New 根据显式 Config 构造博查 Engine 实例。
//
// 入参校验：
//   - Config.APIKey 为必填项，缺失时返回包含字段名与环境变量名的错误；
//   - Config.BaseURL 若非法（非 http/https）返回校验错误；
//   - Config.Freshness 若非支持枚举或日期格式返回校验错误。
func New(cfg Config) (*Engine, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("bocha: Config.APIKey is required (env %s)", EnvAPIKey)
	}

	endpoint, err := resolveEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	freshness := strings.TrimSpace(cfg.Freshness)
	if freshness == "" {
		freshness = DefaultFreshness
	}
	if !isValidFreshness(freshness) {
		return nil, fmt.Errorf("bocha: invalid Config.Freshness %q", freshness)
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
		apiKey:    apiKey,
		endpoint:  endpoint,
		freshness: freshness,
		client:    client,
	}, nil
}

func resolveEndpoint(rawBase string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("bocha: invalid Config.BaseURL %q", rawBase)
	}
	if strings.HasSuffix(u.Path, webSearchPath) {
		return u.String(), nil
	}
	return base + webSearchPath, nil
}

func isValidFreshness(v string) bool {
	switch v {
	case "noLimit", "oneDay", "oneWeek", "oneMonth", "oneYear":
		return true
	default:
		return dateRangePattern.MatchString(v)
	}
}

// GetName 返回引擎名称 "bocha"。
func (e *Engine) GetName() string {
	return EngineName
}

// GetVersion 返回引擎适配器版本号。
func (e *Engine) GetVersion() string {
	return EngineVersion
}

// GetSupportedTools 返回本引擎支持的 OmniSerp 标准工具名称列表。
func (e *Engine) GetSupportedTools() []string {
	return []string{omniserpclient.OpSearch}
}

// Search 调用博查 /v1/web-search 执行通用网页搜索，并归一化为 omniserp.NormalizedSearchResult。
//
// 返回的 *omniserp.SearchResult 中 Data 为 *omniserp.NormalizedSearchResult，Raw 为上游原始 JSON 字符串。
// 错误分支：空 query 返回 ErrEmptyQuery；HTTP/网络/业务 code 非成功时返回包含状态码与原始 msg 的 *internal.APIError。
func (e *Engine) Search(ctx context.Context, params omniserp.SearchParams) (*omniserp.SearchResult, error) {
	query := strings.TrimSpace(params.Query)
	if query == "" {
		return nil, fmt.Errorf("bocha: %w", internal.ErrEmptyQuery)
	}

	reqBody, err := json.Marshal(searchRequest{
		Query:     query,
		Count:     internal.ClampInt(params.NumResults, DefaultCount, MinCount, MaxCount),
		Freshness: e.freshness,
		Summary:   true,
	})
	if err != nil {
		return nil, fmt.Errorf("bocha: marshal request: %w", err)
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

	// 博查在 HTTP 200 时也可能通过业务 code 返回错误（成功码通常为 200 或 0）
	if parsed.Code != 0 && parsed.Code != http.StatusOK {
		msg := "bocha API returned error"
		if parsed.Msg != nil && strings.TrimSpace(*parsed.Msg) != "" {
			msg = strings.TrimSpace(*parsed.Msg)
		}
		return nil, &internal.APIError{
			Provider:   EngineName,
			StatusCode: statusCode,
			Code:       strconv.Itoa(parsed.Code),
			Message:    msg,
		}
	}

	normalized := normalizeResponse(query, params, &parsed, string(rawBody))
	return &omniserp.SearchResult{
		Data: normalized,
		Raw:  string(rawBody),
	}, nil
}

func normalizeResponse(query string, params omniserp.SearchParams, resp *Response, raw string) *omniserp.NormalizedSearchResult {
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

	if resp.Data == nil || resp.Data.WebPages == nil {
		return normalized
	}

	normalized.SearchMetadata.TotalResults = resp.Data.WebPages.TotalEstimatedMatches
	items := resp.Data.WebPages.Value
	organic := make([]omniserp.OrganicResult, 0, len(items))
	for i, item := range items {
		snippet := cmp.Or(strings.TrimSpace(item.Summary), strings.TrimSpace(item.Snippet))
		domain := cmp.Or(strings.TrimSpace(item.SiteName), internal.ExtractDomain(item.URL))
		organic = append(organic, omniserp.OrganicResult{
			Position: i + 1,
			Title:    strings.TrimSpace(item.Name),
			Link:     item.URL,
			URL:      item.URL,
			Snippet:  snippet,
			Domain:   domain,
			Date:     strings.TrimSpace(item.DatePublished),
		})
	}
	normalized.OrganicResults = organic
	return normalized
}

// SearchNews 博查当前仅支持通用网页搜索，调用此方法返回 ErrOperationNotSupported。
func (e *Engine) SearchNews(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchNews: %w", ErrOperationNotSupported)
}

// SearchImages 博查不支持图片搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchImages(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchImages: %w", ErrOperationNotSupported)
}

// SearchVideos 博查不支持视频搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchVideos(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchVideos: %w", ErrOperationNotSupported)
}

// SearchPlaces 博查不支持地点搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchPlaces(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchPlaces: %w", ErrOperationNotSupported)
}

// SearchMaps 博查不支持地图搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchMaps(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchMaps: %w", ErrOperationNotSupported)
}

// SearchReviews 博查不支持评价搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchReviews(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchReviews: %w", ErrOperationNotSupported)
}

// SearchShopping 博查不支持购物搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchShopping(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchShopping: %w", ErrOperationNotSupported)
}

// SearchScholar 博查不支持学术搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchScholar(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchScholar: %w", ErrOperationNotSupported)
}

// SearchLens 博查不支持视觉识图搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchLens(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchLens: %w", ErrOperationNotSupported)
}

// SearchAutocomplete 博查不支持搜索补全建议，返回 ErrOperationNotSupported。
func (e *Engine) SearchAutocomplete(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: SearchAutocomplete: %w", ErrOperationNotSupported)
}

// ScrapeWebpage 博查不支持单页正文抓取，返回 ErrOperationNotSupported。
func (e *Engine) ScrapeWebpage(context.Context, omniserp.ScrapeParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("bocha: ScrapeWebpage: %w", ErrOperationNotSupported)
}
