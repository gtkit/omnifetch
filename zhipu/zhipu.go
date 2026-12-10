// Package zhipu 提供基于智谱开放平台（BigModel）Web Search API 的 omniserp.Engine 适配器实现。
//
// 官方接口文档：https://docs.bigmodel.cn/api-reference/工具-api/网络搜索
package zhipu

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/plexusone/omniserp"
	omniserpclient "github.com/plexusone/omniserp/client"

	json "github.com/gtkit/json/v2"
	"github.com/gtkit/omnifetch/internal"
)

const (
	// DefaultBaseURL 为智谱开放平台默认基础地址。
	DefaultBaseURL = "https://open.bigmodel.cn"
	// DefaultSearchEngine 为智谱默认搜索引擎版本（search_std）。
	DefaultSearchEngine = "search_std"
	// DefaultRecencyFilter 为默认时间范围过滤（不限制发布时间）。
	DefaultRecencyFilter = "noLimit"
	// DefaultContentSize 为默认内容摘要长度档位（medium）。
	DefaultContentSize = "medium"
	// EngineName 为智谱引擎在 OmniSerp 注册表中的名称。
	EngineName = "zhipu"
	// EngineVersion 为本适配器的语义版本号。
	EngineVersion = "1.0.0"

	// DefaultCount 为智谱搜索默认返回条数。
	DefaultCount = 10
	// MinCount 为智谱搜索允许的最小返回条数。
	MinCount = 1
	// MaxCount 为智谱搜索允许的最大返回条数。
	MaxCount = 50
	// MaxQueryRunes 为智谱 search_query 建议的最大字符长度（超长按 rune 截断）。
	MaxQueryRunes = 70

	// EnvAPIKey 为智谱 API Key 环境变量名。
	EnvAPIKey = "ZHIPU_API_KEY"
	// EnvBaseURL 为智谱自定义 Base URL 环境变量名。
	EnvBaseURL = "ZHIPU_BASE_URL"
	// EnvSearchEngine 为智谱搜索引擎版本环境变量名（search_std/search_pro/search_pro_sogou/search_pro_quark）。
	EnvSearchEngine = "ZHIPU_SEARCH_ENGINE"
	// EnvContentSize 为智谱内容摘要长度环境变量名（medium/high）。
	EnvContentSize = "ZHIPU_CONTENT_SIZE"

	webSearchPath      = "/api/paas/v4/web_search"
	searchEngineSogou  = "search_pro_sogou"
	minRequestIDRunes  = 6
	maxRequestIDRunes  = 64
	minUserIDRunes     = 6
	maxUserIDRunes     = 128
	sogouCountStepSize = 10
)

// ErrOperationNotSupported 表示当前引擎不支持该 OmniSerp 操作。
var ErrOperationNotSupported = omniserpclient.ErrOperationNotSupported

// Config 定义智谱 Web Search 适配器的显式配置项，不依赖任何外部配置文件。
type Config struct {
	APIKey              string        // 必填，智谱 API Key（环境变量 ZHIPU_API_KEY）
	BaseURL             string        // 可选，默认 https://open.bigmodel.cn（环境变量 ZHIPU_BASE_URL）
	SearchEngine        string        // 可选，默认 search_std，可选 search_pro / search_pro_sogou / search_pro_quark（环境变量 ZHIPU_SEARCH_ENGINE）
	SearchIntent        bool          // 可选，默认 false 直接搜索，不经过意图识别改写
	SearchRecencyFilter string        // 可选，默认 noLimit（noLimit | oneDay | oneWeek | oneMonth | oneYear）
	SearchDomainFilter  string        // 可选，白名单域名过滤，原样透传（与 SearchRecencyFilter 同时设置时不覆盖）
	ContentSize         string        // 可选，默认 medium，可选 high（环境变量 ZHIPU_CONTENT_SIZE）
	RequestID           string        // 可选，6-64 字符唯一请求标识；为空时由平台自动生成
	UserID              string        // 可选，6-128 字符终端用户标识
	Timeout             time.Duration // 可选，单次搜索超时，默认 15s
	MaxRetries          int           // 可选，最大重试次数；0 使用默认值(2)，负数表示禁用重试
	InitialBackoff      time.Duration // 可选，初始退避时长，默认 200ms
	MaxBackoff          time.Duration // 可选，最大退避时长，默认 5s
	MaxRequestBytes     int64         // 可选，请求体最大字节数，默认 1 MiB
	MaxResponseBytes    int64         // 可选，响应体最大字节数，默认 4 MiB
	HTTPClient          *http.Client  // 可选，自定义底层 HTTP 客户端
}

// ConfigFromEnv 从环境变量读取智谱配置（ZHIPU_API_KEY、ZHIPU_BASE_URL、ZHIPU_SEARCH_ENGINE、ZHIPU_CONTENT_SIZE）。
func ConfigFromEnv() Config {
	return Config{
		APIKey:       strings.TrimSpace(os.Getenv(EnvAPIKey)),
		BaseURL:      strings.TrimSpace(os.Getenv(EnvBaseURL)),
		SearchEngine: strings.TrimSpace(os.Getenv(EnvSearchEngine)),
		ContentSize:  strings.TrimSpace(os.Getenv(EnvContentSize)),
	}
}

// FromEnv 使用环境变量中的配置构造智谱 Engine 实例。
// 当 ZHIPU_API_KEY 缺失或环境变量中的选项非法时返回带字段名的错误。
func FromEnv() (*Engine, error) {
	return New(ConfigFromEnv())
}

type searchRequest struct {
	SearchQuery         string `json:"search_query"`
	SearchEngine        string `json:"search_engine"`
	SearchIntent        bool   `json:"search_intent"`
	Count               int    `json:"count"`
	SearchRecencyFilter string `json:"search_recency_filter"`
	SearchDomainFilter  string `json:"search_domain_filter,omitzero"`
	ContentSize         string `json:"content_size"`
	RequestID           string `json:"request_id,omitzero"`
	UserID              string `json:"user_id,omitzero"`
}

// APIErrorBody 表示智谱接口返回的错误详情结构。
type APIErrorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// UnmarshalJSON 兼容智谱不同网关可能返回字符串或数字类型的 error.code。
func (e *APIErrorBody) UnmarshalJSON(data []byte) error {
	var raw struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	e.Message = raw.Message
	trimmed := bytes.TrimSpace(raw.Code)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var strCode string
	if err := json.Unmarshal(trimmed, &strCode); err == nil {
		e.Code = strings.TrimSpace(strCode)
		return nil
	}
	var numCode int64
	if err := json.Unmarshal(trimmed, &numCode); err == nil {
		e.Code = strconv.FormatInt(numCode, 10)
		return nil
	}
	e.Code = strings.Trim(string(trimmed), `"`)
	return nil
}

// SearchIntentItem 表示智谱返回的查询意图识别明细。
type SearchIntentItem struct {
	Query    string `json:"query"`
	Intent   string `json:"intent"`
	Keywords string `json:"keywords"`
}

// SearchResultItem 表示智谱单条网页搜索结果，保留 icon、media、refer 与 publish_date 等扩展字段。
type SearchResultItem struct {
	Title       string `json:"title"`
	Content     string `json:"content"`
	Link        string `json:"link"`
	Media       string `json:"media,omitzero"`
	Icon        string `json:"icon,omitzero"`
	Refer       string `json:"refer,omitzero"`
	PublishDate string `json:"publish_date,omitzero"`
}

// Response 表示智谱 /api/paas/v4/web_search 接口的完整原始响应结构。
type Response struct {
	ID           string             `json:"id,omitzero"`
	Created      int64              `json:"created,omitzero"`
	RequestID    string             `json:"request_id,omitzero"`
	SearchIntent []SearchIntentItem `json:"search_intent,omitzero"`
	SearchResult []SearchResultItem `json:"search_result,omitzero"`
	Error        *APIErrorBody      `json:"error,omitzero"`
}

// ParseRaw 将 SearchResult.Raw 解析为强类型智谱响应结构体，用于读取 icon、media、refer、publish_date 等字段。
func ParseRaw(raw string) (*Response, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("zhipu: raw response is empty")
	}
	var resp Response
	if err := json.Unmarshal([]byte(raw), &resp); err != nil {
		return nil, fmt.Errorf("zhipu: parse raw response: %w", err)
	}
	return &resp, nil
}

// Engine 实现智谱 Web Search 的 omniserp.Engine 接口。
// Engine 构造后所有字段只读，可安全在多个 goroutine 间并发调用。
type Engine struct {
	apiKey              string
	endpoint            string
	searchEngine        string
	searchIntent        bool
	searchRecencyFilter string
	searchDomainFilter  string
	contentSize         string
	requestID           string
	userID              string
	client              *internal.Client
}

// 编译期接口合规断言。
var _ omniserp.Engine = (*Engine)(nil)

// New 根据显式 Config 构造智谱 Engine 实例。
//
// 入参校验：
//   - Config.APIKey 为必填项，缺失时返回包含字段名与环境变量名的错误；
//   - Config.BaseURL 必须为合法 http/https URL；
//   - Config.SearchEngine 仅允许 search_std / search_pro / search_pro_sogou / search_pro_quark；
//   - Config.SearchRecencyFilter 仅允许 noLimit / oneDay / oneWeek / oneMonth / oneYear；
//   - Config.ContentSize 仅允许 medium / high；
//   - Config.RequestID 非空时长度需在 [6, 64] 字符之间；
//   - Config.UserID 非空时长度需在 [6, 128] 字符之间。
func New(cfg Config) (*Engine, error) {
	apiKey := strings.TrimSpace(cfg.APIKey)
	if apiKey == "" {
		return nil, fmt.Errorf("zhipu: Config.APIKey is required (env %s)", EnvAPIKey)
	}

	endpoint, err := resolveEndpoint(cfg.BaseURL)
	if err != nil {
		return nil, err
	}

	searchEngine := strings.TrimSpace(cfg.SearchEngine)
	if searchEngine == "" {
		searchEngine = DefaultSearchEngine
	}
	switch searchEngine {
	case "search_std", "search_pro", searchEngineSogou, "search_pro_quark":
	default:
		return nil, fmt.Errorf("zhipu: invalid Config.SearchEngine %q", cfg.SearchEngine)
	}

	recency := strings.TrimSpace(cfg.SearchRecencyFilter)
	if recency == "" {
		recency = DefaultRecencyFilter
	}
	switch recency {
	case "noLimit", "oneDay", "oneWeek", "oneMonth", "oneYear":
	default:
		return nil, fmt.Errorf("zhipu: invalid Config.SearchRecencyFilter %q", cfg.SearchRecencyFilter)
	}

	contentSize := strings.ToLower(strings.TrimSpace(cfg.ContentSize))
	if contentSize == "" {
		contentSize = DefaultContentSize
	}
	if contentSize != "medium" && contentSize != "high" {
		return nil, fmt.Errorf("zhipu: invalid Config.ContentSize %q (must be medium or high)", cfg.ContentSize)
	}

	requestID := strings.TrimSpace(cfg.RequestID)
	if requestID != "" {
		n := utf8.RuneCountInString(requestID)
		if n < minRequestIDRunes || n > maxRequestIDRunes {
			return nil, fmt.Errorf("zhipu: invalid Config.RequestID length %d (must be %d-%d)", n, minRequestIDRunes, maxRequestIDRunes)
		}
	}

	userID := strings.TrimSpace(cfg.UserID)
	if userID != "" {
		n := utf8.RuneCountInString(userID)
		if n < minUserIDRunes || n > maxUserIDRunes {
			return nil, fmt.Errorf("zhipu: invalid Config.UserID length %d (must be %d-%d)", n, minUserIDRunes, maxUserIDRunes)
		}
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
		apiKey:              apiKey,
		endpoint:            endpoint,
		searchEngine:        searchEngine,
		searchIntent:        cfg.SearchIntent,
		searchRecencyFilter: recency,
		searchDomainFilter:  strings.TrimSpace(cfg.SearchDomainFilter),
		contentSize:         contentSize,
		requestID:           requestID,
		userID:              userID,
		client:              client,
	}, nil
}

func resolveEndpoint(rawBase string) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(rawBase), "/")
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("zhipu: invalid Config.BaseURL %q", rawBase)
	}
	if strings.HasSuffix(u.Path, webSearchPath) {
		return u.String(), nil
	}
	return base + webSearchPath, nil
}

// GetName 返回引擎名称 "zhipu"。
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

// Search 调用智谱 /api/paas/v4/web_search 执行网页搜索，并归一化为 omniserp.NormalizedSearchResult。
//
// 行为说明：
//   - search_query 若为空返回 ErrEmptyQuery，超过 70 字符时按 UTF-8 字符边界截断；
//   - count 钳制到 [1, 50]，选择 search_pro_sogou 时向上对齐到 10/20/30/40/50；
//   - search_domain_filter 与 search_recency_filter 按配置原样透传，不做强行覆盖；
//   - 错误分支：HTTP 非 200 或响应体含 error 字段时返回包含 provider、HTTP 状态码、业务 code 与 message 的 *internal.APIError。
func (e *Engine) Search(ctx context.Context, params omniserp.SearchParams) (*omniserp.SearchResult, error) {
	query := truncateQueryRunes(strings.TrimSpace(params.Query), MaxQueryRunes)
	if query == "" {
		return nil, fmt.Errorf("zhipu: %w", internal.ErrEmptyQuery)
	}

	count := internal.ClampInt(params.NumResults, DefaultCount, MinCount, MaxCount)
	if e.searchEngine == searchEngineSogou {
		count = alignSogouCount(count)
	}

	reqBody, err := json.Marshal(searchRequest{
		SearchQuery:         query,
		SearchEngine:        e.searchEngine,
		SearchIntent:        e.searchIntent,
		Count:               count,
		SearchRecencyFilter: e.searchRecencyFilter,
		SearchDomainFilter:  e.searchDomainFilter,
		ContentSize:         e.contentSize,
		RequestID:           e.requestID,
		UserID:              e.userID,
	})
	if err != nil {
		return nil, fmt.Errorf("zhipu: marshal request: %w", err)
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

	// 部分网关场景可能在 HTTP 200 载荷中携带 error 字段
	if parsed.Error != nil && (parsed.Error.Code != "" || strings.TrimSpace(parsed.Error.Message) != "") {
		return nil, &internal.APIError{
			Provider:   EngineName,
			StatusCode: statusCode,
			Code:       parsed.Error.Code,
			Message:    cmp.Or(strings.TrimSpace(parsed.Error.Message), "zhipu API returned error"),
		}
	}

	normalized := normalizeResponse(query, params, &parsed, string(rawBody))
	return &omniserp.SearchResult{
		Data: normalized,
		Raw:  string(rawBody),
	}, nil
}

func truncateQueryRunes(s string, maxRunes int) string {
	if s == "" || maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	b.Grow(maxRunes * 3)
	count := 0
	for _, r := range s {
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String())
}

func alignSogouCount(count int) int {
	aligned := ((count + sogouCountStepSize - 1) / sogouCountStepSize) * sogouCountStepSize
	return min(max(aligned, sogouCountStepSize), MaxCount)
}

func normalizeResponse(query string, params omniserp.SearchParams, resp *Response, raw string) *omniserp.NormalizedSearchResult {
	organic := make([]omniserp.OrganicResult, 0, len(resp.SearchResult))
	for i, item := range resp.SearchResult {
		organic = append(organic, omniserp.OrganicResult{
			Position: i + 1,
			Title:    strings.TrimSpace(item.Title),
			Link:     item.Link,
			URL:      item.Link,
			Snippet:  strings.TrimSpace(item.Content),
			Domain:   internal.ExtractDomain(item.Link),
			Date:     strings.TrimSpace(item.PublishDate),
		})
	}

	return &omniserp.NormalizedSearchResult{
		OrganicResults: organic,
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
}

// SearchNews 智谱 Web Search 适配器仅支持通用网页搜索，调用此方法返回 ErrOperationNotSupported。
func (e *Engine) SearchNews(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchNews: %w", ErrOperationNotSupported)
}

// SearchImages 智谱 Web Search 不支持图片搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchImages(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchImages: %w", ErrOperationNotSupported)
}

// SearchVideos 智谱 Web Search 不支持视频搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchVideos(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchVideos: %w", ErrOperationNotSupported)
}

// SearchPlaces 智谱 Web Search 不支持地点搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchPlaces(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchPlaces: %w", ErrOperationNotSupported)
}

// SearchMaps 智谱 Web Search 不支持地图搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchMaps(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchMaps: %w", ErrOperationNotSupported)
}

// SearchReviews 智谱 Web Search 不支持评价搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchReviews(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchReviews: %w", ErrOperationNotSupported)
}

// SearchShopping 智谱 Web Search 不支持购物搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchShopping(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchShopping: %w", ErrOperationNotSupported)
}

// SearchScholar 智谱 Web Search 不支持学术搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchScholar(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchScholar: %w", ErrOperationNotSupported)
}

// SearchLens 智谱 Web Search 不支持视觉识图搜索，返回 ErrOperationNotSupported。
func (e *Engine) SearchLens(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchLens: %w", ErrOperationNotSupported)
}

// SearchAutocomplete 智谱 Web Search 不支持搜索补全建议，返回 ErrOperationNotSupported。
func (e *Engine) SearchAutocomplete(context.Context, omniserp.SearchParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: SearchAutocomplete: %w", ErrOperationNotSupported)
}

// ScrapeWebpage 智谱 Web Search 不支持单页正文抓取，返回 ErrOperationNotSupported。
func (e *Engine) ScrapeWebpage(context.Context, omniserp.ScrapeParams) (*omniserp.SearchResult, error) {
	return nil, fmt.Errorf("zhipu: ScrapeWebpage: %w", ErrOperationNotSupported)
}
