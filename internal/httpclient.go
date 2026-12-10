// Package internal 提供 omnifetch 各搜索源适配器共用的 HTTP 客户端、重试退避与结果归一化工具。
package internal

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gtkit/httpc"
	json "github.com/gtkit/json/v2"
)

const (
	// DefaultTimeout 为单次外部搜索调用的默认整体超时时间。
	DefaultTimeout = 15 * time.Second
	// DefaultMaxRetries 为默认最大重试次数（不含首次请求）。
	DefaultMaxRetries = 2
	// DefaultInitialBackoff 为默认指数退避初始等待时间。
	DefaultInitialBackoff = 200 * time.Millisecond
	// DefaultMaxBackoff 为默认指数退避单次最大等待时间。
	DefaultMaxBackoff = 5 * time.Second
	// DefaultMaxRequestBytes 为默认允许发送的最大请求体字节数（1 MiB）。
	DefaultMaxRequestBytes int64 = 1 << 20
	// DefaultMaxResponseBytes 为默认允许读取的最大响应体字节数（4 MiB），防止 OOM。
	DefaultMaxResponseBytes int64 = 4 << 20

	maxErrorMessageRunes = 512
)

var (
	// ErrEmptyQuery 表示调用方传入的搜索关键词为空。
	ErrEmptyQuery = errors.New("omnifetch: query is empty")
	// ErrRequestTooLarge 表示序列化的请求体超过配置的最大字节限制。
	ErrRequestTooLarge = errors.New("omnifetch: request body exceeds max bytes")
	// ErrResponseTooLarge 表示上游返回的响应体超过配置的最大字节限制，直接复用 httpc.ErrResponseTooLarge。
	ErrResponseTooLarge = httpc.ErrResponseTooLarge
)

// APIError 统一承载单个搜索源的调用失败详情，便于定位 provider、HTTP 状态码与原始错误消息。
type APIError struct {
	Provider   string
	StatusCode int
	Code       string
	Message    string
	Err        error
}

// Error 返回格式化的错误描述，确保不包含任何鉴权密钥或敏感请求头。
func (e *APIError) Error() string {
	var b strings.Builder
	provider := cmp.Or(e.Provider, "omnifetch")
	b.WriteString(provider)

	if e.StatusCode > 0 {
		fmt.Fprintf(&b, ": HTTP %d", e.StatusCode)
	}
	if e.Code != "" {
		fmt.Fprintf(&b, " (code=%s)", e.Code)
	}
	if e.Message != "" {
		b.WriteString(": ")
		b.WriteString(e.Message)
	}
	if e.Err != nil {
		if e.Message == "" || !strings.Contains(e.Message, e.Err.Error()) {
			b.WriteString(": ")
			b.WriteString(e.Err.Error())
		}
	}
	if e.StatusCode == 0 && e.Code == "" && e.Message == "" && e.Err == nil {
		b.WriteString(": unknown error")
	}
	return b.String()
}

// Unwrap 返回内层根因错误，支持 errors.Is 与 errors.As 穿透。
func (e *APIError) Unwrap() error {
	return e.Err
}

// StatusCodeFromError 从错误链中提取 *APIError 的 HTTP 状态码；未匹配时返回 0。
func StatusCodeFromError(err error) int {
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr.StatusCode
	}
	return 0
}

// MessageFromError 从错误链中提取 *APIError 的原始消息；未匹配时返回空字符串。
func MessageFromError(err error) string {
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		return apiErr.Message
	}
	return ""
}

// ExtractErrorMessage 从上游错误响应体中提取可读的错误消息。
// 优先解析 JSON 中的 msg/message/error/detail 字段（含嵌套结构），若非 JSON 则返回清理截断后的文本。
func ExtractErrorMessage(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}

	var payload map[string]any
	if err := json.Unmarshal(trimmed, &payload); err == nil {
		if msg := extractMessageFromMap(payload); msg != "" {
			return CleanSnippet(msg, maxErrorMessageRunes)
		}
	}

	return CleanSnippet(string(trimmed), maxErrorMessageRunes)
}

func extractMessageFromMap(m map[string]any) string {
	keys := []string{"msg", "message", "error", "detail"}
	for _, key := range keys {
		val, ok := m[key]
		if !ok || val == nil {
			continue
		}
		switch v := val.(type) {
		case string:
			if strings.TrimSpace(v) != "" {
				return v
			}
		case map[string]any:
			if nested := extractMessageFromMap(v); nested != "" {
				return nested
			}
		}
	}
	return ""
}

func extractErrorCode(body []byte) string {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return ""
	}
	return extractCodeFromMap(payload)
}

func extractCodeFromMap(m map[string]any) string {
	if val, ok := m["code"]; ok && val != nil {
		if s := formatCodeValue(val); s != "" {
			return s
		}
	}
	if errObj, ok := m["error"].(map[string]any); ok {
		return extractCodeFromMap(errObj)
	}
	return ""
}

func formatCodeValue(val any) string {
	switch v := val.(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case int64:
		return strconv.FormatInt(v, 10)
	case json.Number:
		return strings.TrimSpace(v.String())
	default:
		return ""
	}
}

// HTTPConfig 定义共享 HTTP 客户端的超时、重试退避与报文尺寸防护参数。
type HTTPConfig struct {
	Provider         string        // 搜索源名称，用于构造 APIError
	Timeout          time.Duration // 单次完整请求（含重试）超时，默认 15s
	MaxRetries       int           // 最大重试次数（不含首次），<0 按 0 处理
	InitialBackoff   time.Duration // 初始退避时长，默认 200ms
	MaxBackoff       time.Duration // 最大退避时长，默认 5s
	MaxRequestBytes  int64         // 请求体最大字节数，默认 1 MiB
	MaxResponseBytes int64         // 响应体最大字节数，默认 4 MiB
	HTTPClient       *http.Client  // 可选自定义客户端；为 nil 时创建独立连接池客户端
}

// Client 是带超时、指数退避重试与字节限制的并发安全 HTTP 客户端。
// Client 所有字段构造后只读，可安全在多个 goroutine 间共享复用。
type Client struct {
	provider         string
	timeout          time.Duration
	maxRetries       int
	initialBackoff   time.Duration
	maxBackoff       time.Duration
	maxRequestBytes  int64
	maxResponseBytes int64
	httpClient       *httpc.Client
}

// NewClient 根据配置构造基于 github.com/gtkit/httpc 与 github.com/gtkit/json/v2 的并发安全 HTTP 客户端。
// 当未传入自定义 HTTPClient 时，会创建带有显式拨号、TLS、响应头超时及连接池上限的独立实例。
func NewClient(cfg HTTPConfig) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	maxRetries := max(cfg.MaxRetries, 0)

	initialBackoff := cfg.InitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = DefaultInitialBackoff
	}

	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultMaxBackoff
	}
	if maxBackoff < initialBackoff {
		maxBackoff = initialBackoff
	}

	maxReq := cfg.MaxRequestBytes
	if maxReq <= 0 {
		maxReq = DefaultMaxRequestBytes
	}

	maxResp := cfg.MaxResponseBytes
	if maxResp <= 0 {
		maxResp = DefaultMaxResponseBytes
	}

	opts := make([]httpc.Option, 0, 5)
	if cfg.HTTPClient != nil {
		opts = append(opts, httpc.WithHTTPClient(cfg.HTTPClient))
	} else {
		opts = append(opts, httpc.WithTransport(&http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: (&net.Dialer{
				Timeout:   10 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: timeout,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   20,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		}))
	}
	opts = append(opts,
		httpc.WithTimeout(timeout),
		httpc.WithMaxResponseBytes(maxResp),
		httpc.WithJSONCodec(json.API),
	)

	return &Client{
		provider:         cfg.Provider,
		timeout:          timeout,
		maxRetries:       maxRetries,
		initialBackoff:   initialBackoff,
		maxBackoff:       maxBackoff,
		maxRequestBytes:  maxReq,
		maxResponseBytes: maxResp,
		httpClient:       httpc.New(opts...),
	}
}

// DoJSON 发送 HTTP 请求并读取响应体，内置超时控制、指数退避重试与请求/响应体上限校验。
//
// 重试策略：
//   - 仅对 HTTP 429、5xx 以及非取消/非超时的传输层网络错误重试；
//   - 其他 4xx（如 400/401/403/404）与请求/响应体积超限立即返回，不重试。
func (c *Client) DoJSON(ctx context.Context, method, endpoint string, headers map[string]string, reqBody []byte) ([]byte, int, error) {
	if ctx == nil {
		return nil, 0, &APIError{
			Provider: c.provider,
			Message:  "nil context",
			Err:      errors.New("omnifetch: nil context"),
		}
	}

	if int64(len(reqBody)) > c.maxRequestBytes {
		return nil, 0, &APIError{
			Provider: c.provider,
			Message:  fmt.Sprintf("request size %d exceeds limit %d", len(reqBody), c.maxRequestBytes),
			Err:      ErrRequestTooLarge,
		}
	}

	callCtx := ctx
	var cancel context.CancelFunc
	if c.timeout > 0 {
		callCtx, cancel = context.WithTimeoutCause(ctx, c.timeout, fmt.Errorf("%s: request timeout (%s)", c.provider, c.timeout))
		defer cancel()
	}

	var lastErr error
	var lastStatus int

	for attempt := range c.maxRetries + 1 {
		if err := callCtx.Err(); err != nil {
			if lastErr != nil {
				return nil, lastStatus, lastErr
			}
			return nil, 0, &APIError{
				Provider: c.provider,
				Message:  "request cancelled or timed out",
				Err:      cmp.Or(context.Cause(callCtx), err),
			}
		}

		body, status, retryAfter, retryable, err := c.doOnce(callCtx, method, endpoint, headers, reqBody)
		if err == nil {
			return body, status, nil
		}

		lastErr = err
		lastStatus = status

		if !retryable || attempt >= c.maxRetries {
			return nil, status, err
		}

		wait := c.computeBackoff(attempt, retryAfter)
		if sleepErr := sleepWithContext(callCtx, wait); sleepErr != nil {
			return nil, status, &APIError{
				Provider:   c.provider,
				StatusCode: status,
				Message:    MessageFromError(err),
				Err:        fmt.Errorf("%w: %w", err, sleepErr),
			}
		}
	}

	return nil, lastStatus, lastErr
}

func (c *Client) doOnce(ctx context.Context, method, endpoint string, headers map[string]string, reqBody []byte) (body []byte, status int, retryAfter time.Duration, retryable bool, err error) {
	var bodyArg any
	if len(reqBody) > 0 {
		// 使用 httpc.RawBody 原样发送已序列化字节，避免被 JSONCodec 当作 []byte 二次编码为 base64
		bodyArg = httpc.RawBody(reqBody)
	}

	respHeaders, raw, statusCode, reqErr := c.httpClient.RequestRawWithHeader(ctx, method, endpoint, headers, bodyArg)
	if reqErr != nil {
		if errors.Is(reqErr, httpc.ErrResponseTooLarge) {
			return nil, statusCode, 0, false, &APIError{
				Provider:   c.provider,
				StatusCode: statusCode,
				Message:    fmt.Sprintf("response size exceeds limit %d bytes", c.maxResponseBytes),
				Err:        reqErr,
			}
		}
		if statusCode > 0 {
			return nil, statusCode, 0, isRetryableTransportError(ctx, reqErr), &APIError{
				Provider:   c.provider,
				StatusCode: statusCode,
				Message:    "read response failed",
				Err:        reqErr,
			}
		}
		retry := !strings.Contains(reqErr.Error(), "httpc: create request:") && isRetryableTransportError(ctx, reqErr)
		return nil, 0, 0, retry, &APIError{
			Provider: c.provider,
			Message:  "http request failed",
			Err:      reqErr,
		}
	}

	if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
		return raw, statusCode, 0, false, nil
	}

	msg := ExtractErrorMessage(raw)
	if msg == "" {
		msg = http.StatusText(statusCode)
	}

	retry := statusCode == http.StatusTooManyRequests || (statusCode >= http.StatusInternalServerError && statusCode <= 599)
	var after time.Duration
	if statusCode == http.StatusTooManyRequests && respHeaders != nil {
		after = parseRetryAfter(respHeaders.Get("Retry-After"))
	}

	return nil, statusCode, after, retry, &APIError{
		Provider:   c.provider,
		StatusCode: statusCode,
		Code:       extractErrorCode(raw),
		Message:    msg,
	}
}

func isRetryableTransportError(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		// 无效 URL / 不支持协议等配置问题不重试
		if strings.Contains(urlErr.Err.Error(), "unsupported protocol scheme") {
			return false
		}
	}
	return true
}

func (c *Client) computeBackoff(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return min(retryAfter, c.maxBackoff)
	}

	// 指数退避 + 全抖动（full jitter），避免多并发请求同时重试产生惊群
	backoff := c.initialBackoff
	for range attempt {
		if backoff >= c.maxBackoff {
			backoff = c.maxBackoff
			break
		}
		backoff *= 2
	}
	backoff = min(backoff, c.maxBackoff)
	if backoff <= 0 {
		return 0
	}
	half := backoff / 2
	if half <= 0 {
		return backoff
	}
	// 在 [0.5*backoff, backoff] 之间随机抖动，保证既有避让又有分散
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

func parseRetryAfter(raw string) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := time.Until(t)
		if d > 0 {
			return d
		}
	}
	return 0
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return cmp.Or(context.Cause(ctx), ctx.Err())
	case <-timer.C:
		return nil
	}
}
