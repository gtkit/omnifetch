package internal

import (
	"cmp"
	"net"
	"net/url"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/plexusone/omniserp"
)

// RankStrategy 定义 fan-out 聚合模式下的多源结果排序策略。
type RankStrategy string

const (
	// RankByWeight 按来源权重与倒数排名（RRF 风格）加权排序。
	RankByWeight RankStrategy = "weight"
	// RankByFrequency 按 URL 在多个搜索源中出现的频次降序排序，频次相同时再按加权分排序。
	RankByFrequency RankStrategy = "frequency"
)

// RankedResult 承载带来源权重与原始排名的归一化单条结果，供多源去重合并使用。
type RankedResult struct {
	Provider string
	Weight   float64
	Position int // 1-based 原始排名
	Score    float64
	Result   omniserp.OrganicResult
}

// NormalizeURL 对 URL 做去重级别的规范化：
//   - 统一小写 scheme 与 host；
//   - 去除默认端口（http:80 / https:443）；
//   - 清理 path 中的冗余斜杠并去除非根路径末尾斜杠；
//   - 忽略 fragment（#...），并对 query 参数按键排序；
//   - 若无法解析则回退返回去空白后的原始字符串。
func NormalizeURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}

	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return trimmed
	}

	u.Scheme = strings.ToLower(u.Scheme)
	hostname := strings.ToLower(u.Hostname())
	port := u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		u.Host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		u.Host = "[" + hostname + "]"
	} else {
		u.Host = hostname
	}

	if u.Path == "" {
		u.Path = "/"
	} else {
		cleaned := path.Clean(u.Path)
		if !strings.HasPrefix(cleaned, "/") {
			cleaned = "/" + cleaned
		}
		if len(cleaned) > 1 {
			cleaned = strings.TrimRight(cleaned, "/")
		}
		u.Path = cleaned
	}
	u.RawPath = ""

	if u.RawQuery != "" {
		if q, qErr := url.ParseQuery(u.RawQuery); qErr == nil {
			u.RawQuery = q.Encode()
		}
	}

	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// ExtractDomain 从 URL 中提取小写域名（不含端口）；解析失败时返回空字符串。
func ExtractDomain(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// CleanSnippet 规整摘要中的连续空白符，并在超出 maxRunes 时按 UTF-8 字符边界安全截断。
func CleanSnippet(s string, maxRunes int) string {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return ""
	}
	joined := strings.Join(fields, " ")
	if maxRunes <= 0 || utf8.RuneCountInString(joined) <= maxRunes {
		return joined
	}

	var b strings.Builder
	count := 0
	for _, r := range joined {
		if count >= maxRunes {
			break
		}
		b.WriteRune(r)
		count++
	}
	return strings.TrimSpace(b.String()) + "..."
}

// ClampInt 当 val <= 0 时使用 defaultVal，并将其钳制在 [minVal, maxVal] 闭区间内。
func ClampInt(val, defaultVal, minVal, maxVal int) int {
	if val <= 0 {
		val = defaultVal
	}
	if val < minVal {
		return minVal
	}
	if val > maxVal {
		return maxVal
	}
	return val
}

type mergedEntry struct {
	key         string
	firstOrder  int
	count       int
	weightedSum float64
	providers   map[string]struct{}
	result      omniserp.OrganicResult
}

// MergeAndDedup 按规范化 URL 对多源搜索结果去重、合并字段，并按指定策略排序后重编 Position（1..N）。
func MergeAndDedup(items []RankedResult, strategy RankStrategy) []omniserp.OrganicResult {
	if len(items) == 0 {
		return nil
	}

	entries := make([]*mergedEntry, 0, len(items))
	byKey := make(map[string]*mergedEntry, len(items))

	for idx, item := range items {
		link := cmp.Or(strings.TrimSpace(item.Result.Link), strings.TrimSpace(item.Result.URL))
		if link == "" {
			continue
		}

		normKey := NormalizeURL(link)
		pos := item.Position
		if pos <= 0 {
			pos = item.Result.Position
		}
		if pos <= 0 {
			pos = idx + 1
		}

		weight := item.Weight
		if weight <= 0 {
			weight = 1.0
		}

		// 采用 RRF（Reciprocal Rank Fusion）风格加权，对不同来源的排序位次做平滑融合。
		contrib := weight / (60.0 + float64(pos))
		if item.Score > 0 {
			contrib += weight * min(item.Score, 1.0) * 0.01
		}

		res := item.Result
		res.Link = link
		res.URL = link
		if res.Domain == "" {
			res.Domain = ExtractDomain(link)
		}

		if existing, ok := byKey[normKey]; ok {
			existing.weightedSum += contrib
			if item.Provider != "" {
				if _, seen := existing.providers[item.Provider]; !seen {
					existing.providers[item.Provider] = struct{}{}
					existing.count++
				}
			} else {
				existing.count++
			}
			mergeOrganicFields(&existing.result, res)
			continue
		}

		providers := make(map[string]struct{}, 2)
		if item.Provider != "" {
			providers[item.Provider] = struct{}{}
		}
		entry := &mergedEntry{
			key:         normKey,
			firstOrder:  len(entries),
			count:       1,
			weightedSum: contrib,
			providers:   providers,
			result:      res,
		}
		byKey[normKey] = entry
		entries = append(entries, entry)
	}

	slices.SortStableFunc(entries, func(a, b *mergedEntry) int {
		if strategy == RankByFrequency {
			if c := cmp.Compare(b.count, a.count); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(b.weightedSum, a.weightedSum); c != 0 {
			return c
		}
		return cmp.Compare(a.firstOrder, b.firstOrder)
	})

	out := make([]omniserp.OrganicResult, len(entries))
	for i, entry := range entries {
		r := entry.result
		r.Position = i + 1
		out[i] = r
	}
	return out
}

func mergeOrganicFields(dst *omniserp.OrganicResult, src omniserp.OrganicResult) {
	if utf8.RuneCountInString(src.Title) > utf8.RuneCountInString(dst.Title) {
		dst.Title = src.Title
	}
	if utf8.RuneCountInString(src.Snippet) > utf8.RuneCountInString(dst.Snippet) {
		dst.Snippet = src.Snippet
	}
	if dst.Date == "" && src.Date != "" {
		dst.Date = src.Date
	}
	if dst.Domain == "" && src.Domain != "" {
		dst.Domain = src.Domain
	}
}

// ExtractNormalized 从 omniserp.SearchResult 中提取归一化结果结构体。
func ExtractNormalized(res *omniserp.SearchResult) (*omniserp.NormalizedSearchResult, bool) {
	if res == nil || res.Data == nil {
		return nil, false
	}
	switch v := res.Data.(type) {
	case *omniserp.NormalizedSearchResult:
		return v, v != nil
	case omniserp.NormalizedSearchResult:
		copied := v
		return &copied, true
	default:
		return nil, false
	}
}

// CloneOrganicResults 返回 OrganicResult 切片的浅拷贝，隔离缓存内部状态。
func CloneOrganicResults(src []omniserp.OrganicResult) []omniserp.OrganicResult {
	return slices.Clone(src)
}

// CloneAnswerBox 返回 AnswerBox 的值拷贝，防止调用方修改污染缓存。
func CloneAnswerBox(src *omniserp.AnswerBox) *omniserp.AnswerBox {
	if src == nil {
		return nil
	}
	copied := *src
	return &copied
}
