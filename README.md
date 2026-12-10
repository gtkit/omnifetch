# omnifetch

为 [OmniSerp](https://github.com/plexusone/omniserp)（`omniserp.Engine` 接口）补齐四个常用搜索与网页抓取 Provider Adapter：**博查（Bocha）**、**Tavily**、**Jina**、**智谱（Zhipu）**，并提供生产级、并发安全的顶层聚合客户端 `Aggregator`（支持 Failover 故障切换、Fan-Out 并发合并、URL 去重、多策略重排与可选内存 TTL 缓存）。

## 设计特点

- **gtkit 原生基础设施**：仅引入 `github.com/plexusone/omniserp`（接口契约）、`github.com/gtkit/httpc`（零传递依赖的并发安全 HTTP 客户端）与 `github.com/gtkit/json/v2`（默认使用标准库后端，业务方也可按需通过 build tags 切换 `sonic` / `go_json` / `jsoniter` / `jsonv2` 后端），不引入重型配置绑定或依赖注入框架。
- **显式配置**：全部参数通过显式 `Config` 结构体或 `FromEnv()` / `ConfigFromEnv()` 环境变量函数注入。
- **生产级 HTTP 防护**：
  - 绑定 `context.Context` 超时控制与默认连接池参数；
  - 指数退避 + 全抖动重试：仅对 `429`（支持解析 `Retry-After`）、`5xx` 与可恢复传输层网络错误重试；`4xx` 业务/鉴权错误立即返回不重试；
  - 请求体与响应体字节数上限检查，防止超大报文引发 OOM；
  - 错误信息统一包装为 `*omnifetch.ProviderError`（含 `Provider`、`StatusCode`、`Message`），严格过滤密钥与鉴权头。
- **并发安全**：所有 `Engine` 与 `Aggregator` 构造后配置只读，`http.Client` 跨协程复用，内存 TTL 缓存使用 `sync.RWMutex` 保护并返回防御性副本。

---

## 安装

要求 **Go 1.27+**（最低兼容 Go 1.22+ 思路，本仓库 `go.mod` 基线为 `go 1.27.0`）：

```bash
go get github.com/gtkit/omnifetch
```

---

## Provider 能力矩阵

| 能力 / `omniserp.Engine` 方法 | Bocha（博查） | Tavily | Jina | Zhipu（智谱） |
|---|---|---|---|---|
| Web 搜索 (`Search`) | ✅ `/v1/web-search` | ✅ `/search` (`topic=general`) | ✅ `s.jina.ai` | ✅ `/api/paas/v4/web_search` |
| 新闻搜索 (`SearchNews`) | ❌ `ErrOperationNotSupported` | ✅ `/search` (`topic=news`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 网页正文转 Markdown (`ScrapeWebpage`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ✅ `r.jina.ai` | ❌ `ErrOperationNotSupported` |
| LLM 摘要回答 (`AnswerBox`) | ❌ | ✅ (`include_answer=true`) | ❌ | ❌ |
| 图片搜索 (`SearchImages`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 视频搜索 (`SearchVideos`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 地点搜索 (`SearchPlaces`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 地图搜索 (`SearchMaps`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 评价搜索 (`SearchReviews`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 购物搜索 (`SearchShopping`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 学术搜索 (`SearchScholar`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 视觉识图 (`SearchLens`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |
| 搜索建议 (`SearchAutocomplete`) | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` | ❌ `ErrOperationNotSupported` |

---

## 环境变量对照表

| 搜索源 | 环境变量 | 必填 | 默认值 | 说明 |
|---|---|---|---|---|
| **Bocha** | `BOCHA_API_KEY` | ✅ | - | 博查 Bearer API Key |
| **Bocha** | `BOCHA_BASE_URL` | ❌ | `https://api.bocha.cn` | 可覆盖为 `https://api.bochaai.com` 或内网代理 |
| **Tavily** | `TAVILY_API_KEY` | ✅ | - | Tavily Bearer API Key |
| **Tavily** | `TAVILY_BASE_URL` | ❌ | `https://api.tavily.com` | 自定义 Tavily 端点 |
| **Tavily** | `TAVILY_SEARCH_DEPTH` | ❌ | `basic` | `basic`（1 credit）或 `advanced`（2 credits） |
| **Jina** | `JINA_API_KEY` | ✅ | - | Jina Bearer API Key（无 Key 会被 `s.jina.ai` 拦截） |
| **Jina** | `JINA_BASE_URL` | ❌ | `https://s.jina.ai` | 搜索接口基础地址 |
| **Jina** | `JINA_READER_BASE_URL` | ❌ | `https://r.jina.ai` | 网页正文抓取（Reader）基础地址 |
| **Zhipu** | `ZHIPU_API_KEY` | ✅ | - | 智谱开放平台 Bearer API Key |
| **Zhipu** | `ZHIPU_BASE_URL` | ❌ | `https://open.bigmodel.cn` | 自定义智谱端点（或内网网关地址） |
| **Zhipu** | `ZHIPU_SEARCH_ENGINE` | ❌ | `search_std` | `search_std` / `search_pro` / `search_pro_sogou` / `search_pro_quark` |
| **Zhipu** | `ZHIPU_CONTENT_SIZE` | ❌ | `medium` | `medium`（摘要）或 `high`（详细正文） |

---

## 快速上手

### 1. 单独使用某个 Provider Adapter

```go
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/plexusone/omniserp"

	"github.com/gtkit/omnifetch/bocha"
)

func main() {
	eng, err := bocha.New(bocha.Config{
		APIKey:    os.Getenv(bocha.EnvAPIKey),
		Freshness: "oneMonth",
	})
	if err != nil {
		panic(err)
	}

	res, err := eng.Search(context.Background(), omniserp.SearchParams{
		Query:      "Go 1.27 新特性",
		NumResults: 10,
	})
	if err != nil {
		panic(err)
	}

	norm := res.Data.(*omniserp.NormalizedSearchResult)
	for _, item := range norm.OrganicResults {
		fmt.Printf("%d. %s (%s)\n", item.Position, item.Title, item.Link)
	}
}
```

### 2. Failover 故障切换（Bocha 主源 + Tavily 备源）

```go
agg, err := omnifetch.NewAggregator(omnifetch.AggregatorConfig{
	Mode:     omnifetch.ModeFailover,
	Priority: []omnifetch.ProviderName{omnifetch.ProviderBocha, omnifetch.ProviderTavily},
	Bocha:    &bocha.Config{APIKey: os.Getenv(bocha.EnvAPIKey)},
	Tavily:   &tavily.Config{APIKey: os.Getenv(tavily.EnvAPIKey), SearchDepth: "basic"},
	CacheTTL: 30 * time.Second, // 可选内存 TTL 缓存（默认关闭）
})
if err != nil {
	// 处理初始化错误
}

results, err := agg.Search(ctx, omniserp.SearchParams{
	Query:      "分布式系统一致性协议",
	NumResults: 8,
})
```

> 也可直接使用 `omnifetch.NewAggregatorFromEnv(omnifetch.ModeFailover, omnifetch.ProviderBocha, omnifetch.ProviderTavily)`（默认优先级 `bocha -> tavily -> jina -> zhipu`）从环境变量自动装配已配置 API Key 的源，或通过 `Zhipu: &zhipu.Config{...}` 配置智谱。完整可运行代码见 [examples/failover/main.go](examples/failover/main.go)。

### 3. Fan-Out 并发搜索与 URL 去重合并

```go
agg, err := omnifetch.NewAggregator(omnifetch.AggregatorConfig{
	Mode:            omnifetch.ModeFanOut,
	Priority:        []omnifetch.ProviderName{omnifetch.ProviderBocha, omnifetch.ProviderTavily, omnifetch.ProviderJina},
	PerProviderTopN: 5,
	RankStrategy:    omnifetch.RankByFrequency, // 或 omnifetch.RankByWeight
	Weights: map[omnifetch.ProviderName]float64{
		omnifetch.ProviderBocha:  1.2,
		omnifetch.ProviderTavily: 1.0,
		omnifetch.ProviderJina:   0.8,
	},
	Bocha:  &bocha.Config{APIKey: os.Getenv(bocha.EnvAPIKey)},
	Tavily: &tavily.Config{APIKey: os.Getenv(tavily.EnvAPIKey)},
	Jina:   &jina.Config{APIKey: os.Getenv(jina.EnvAPIKey)},
})
```

### 4. 使用 Jina 抓取网页为 Markdown

```go
eng, err := jina.FromEnv()
if err != nil {
	// 处理错误
}
res, err := eng.ScrapeWebpage(ctx, omniserp.ScrapeParams{URL: "https://go.dev/doc/"})
if err == nil {
	scraped := res.Data.(*jina.ScrapeResult)
	fmt.Println(scraped.Title)
	fmt.Println(scraped.Content) // Markdown 正文
}
```

---

## 错误处理

- **未支持方法**：调用适配器未支持的方法时返回包装后的 `ErrOperationNotSupported`，可用 `errors.Is(err, omnifetch.ErrOperationNotSupported)` 或 `errors.Is(err, omniserpclient.ErrOperationNotSupported)` 判断。
- **定位失败源与状态码**：聚合器返回的失败信息统一包装为 `*omnifetch.ProviderError`，可通过 Go 1.26+ `errors.AsType[*omnifetch.ProviderError](err)` 提取 `Provider`、`StatusCode` 与上游原始 `Message`。
- **扩展字段读取**：所有适配器均将上游原始 JSON 保留在 `omniserp.SearchResult.Raw`，可通过 `bocha.ParseRaw(raw)`、`tavily.ParseRaw(raw)`、`jina.ParseSearchRaw(raw)`、`zhipu.ParseRaw(raw)` 读取 `siteIcon`、`score`、`tokens`、`icon`/`media`/`refer` 等扩展字段。

---

## 目录结构

```text
omnifetch/
├── go.mod
├── version.go
├── README.md
├── aggregator.go        # Aggregator、failover/fan-out、TTL 缓存、ProviderError
├── aggregator_test.go
├── example_test.go
├── bocha/
│   ├── bocha.go         # 博查 Engine 实现、Config、FromEnv、归一化
│   └── bocha_test.go
├── tavily/
│   ├── tavily.go        # Tavily Engine 实现（Search + SearchNews + AnswerBox）
│   └── tavily_test.go
├── jina/
│   ├── jina.go          # Jina 搜索(s.jina.ai) + 抓取(r.jina.ai)
│   └── jina_test.go
├── zhipu/
│   ├── zhipu.go         # 智谱 Web Search 实现、Config、FromEnv、归一化
│   └── zhipu_test.go
├── internal/
│   ├── httpclient.go    # 超时/重试/退避/字节限制并发安全 HTTP 客户端
│   ├── httpclient_test.go
│   ├── normalize.go     # URL 规范化、去重合并、排序工具
│   └── normalize_test.go
└── examples/
    └── failover/
        └── main.go
```

---

## 测试与质量检查

所有单元测试均基于 `net/http/httptest`，不访问真实外网：

```bash
go test -race -count=1 ./...
go test -bench=. -benchmem -count=3 ./...
go test -coverprofile=coverage.out ./... && go tool cover -func=coverage.out
go vet ./...
go fix -diff ./...
```

## License

MIT
