package internal

import (
	"testing"

	"github.com/plexusone/omniserp"
)

func TestNormalizeURL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "uppercase scheme host default port and fragment",
			raw:  "HTTPS://Example.COM:443/docs/go/#section-1",
			want: "https://example.com/docs/go",
		},
		{
			name: "http default port and root path",
			raw:  "http://example.com:80",
			want: "http://example.com/",
		},
		{
			name: "non-default port and query sorting",
			raw:  "https://example.com:8443/search/?b=2&a=1#frag",
			want: "https://example.com:8443/search?a=1&b=2",
		},
		{
			name: "invalid url preserves trimmed input",
			raw:  "  not-a-valid-url  ",
			want: "not-a-valid-url",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeURL(tt.raw); got != tt.want {
				t.Errorf("NormalizeURL(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}
}

func TestCleanSnippet(t *testing.T) {
	t.Parallel()

	got := CleanSnippet("  Go 1.27   标准库\n新增特性  ", 7)
	want := "Go 1.27..."
	if got != want {
		t.Fatalf("want %q, got %q", want, got)
	}
}

func TestClampInt(t *testing.T) {
	t.Parallel()

	if got := ClampInt(0, 10, 1, 50); got != 10 {
		t.Fatalf("want 10, got %d", got)
	}
	if got := ClampInt(100, 10, 1, 19); got != 19 {
		t.Fatalf("want 19, got %d", got)
	}
	if got := ClampInt(5, 10, 1, 19); got != 5 {
		t.Fatalf("want 5, got %d", got)
	}
}

func TestMergeAndDedup(t *testing.T) {
	t.Parallel()

	items := []RankedResult{
		{
			Provider: "bocha",
			Weight:   1.0,
			Position: 1,
			Result: omniserp.OrganicResult{
				Title:   "Go",
				Link:    "https://go.dev/doc/",
				Snippet: "短摘要",
			},
		},
		{
			Provider: "tavily",
			Weight:   0.8,
			Position: 1,
			Score:    0.95,
			Result: omniserp.OrganicResult{
				Title:   "Go Documentation",
				Link:    "https://go.dev/doc#intro",
				Snippet: "更完整的官方 Go 文档摘要说明",
				Date:    "2026-01-01",
			},
		},
		{
			Provider: "tavily",
			Weight:   2.0,
			Position: 2,
			Result: omniserp.OrganicResult{
				Title:   "Pkg Go Dev",
				Link:    "https://pkg.go.dev",
				Snippet: "Go packages",
			},
		},
	}

	byFreq := MergeAndDedup(items, RankByFrequency)
	if len(byFreq) != 2 {
		t.Fatalf("want 2 deduped results, got %d", len(byFreq))
	}
	if byFreq[0].Link != "https://go.dev/doc/" || byFreq[0].Position != 1 {
		t.Fatalf("unexpected first result in frequency mode: %+v", byFreq[0])
	}
	if byFreq[0].Snippet != "更完整的官方 Go 文档摘要说明" || byFreq[0].Date != "2026-01-01" {
		t.Fatalf("expected merged snippet and date, got %+v", byFreq[0])
	}

	byWeight := MergeAndDedup(items, RankByWeight)
	if len(byWeight) != 2 {
		t.Fatalf("want 2 results, got %d", len(byWeight))
	}

	if got := ExtractDomain("https://Sub.Example.COM:8080/path"); got != "sub.example.com" {
		t.Fatalf("unexpected ExtractDomain: %q", got)
	}
	if got := ExtractDomain("://bad"); got != "" {
		t.Fatalf("expected empty domain for invalid url, got %q", got)
	}

	norm := &omniserp.NormalizedSearchResult{
		AnswerBox: &omniserp.AnswerBox{Answer: "ans"},
	}
	if got, ok := ExtractNormalized(&omniserp.SearchResult{Data: norm}); !ok || got.AnswerBox.Answer != "ans" {
		t.Fatalf("ExtractNormalized pointer failed: ok=%v", ok)
	}
	if got, ok := ExtractNormalized(&omniserp.SearchResult{Data: *norm}); !ok || got.AnswerBox.Answer != "ans" {
		t.Fatalf("ExtractNormalized value failed: ok=%v", ok)
	}
	if _, ok := ExtractNormalized(nil); ok {
		t.Fatal("expected false for nil SearchResult")
	}

	clonedBox := CloneAnswerBox(norm.AnswerBox)
	clonedBox.Answer = "mutated"
	if norm.AnswerBox.Answer != "ans" {
		t.Fatal("CloneAnswerBox did not isolate copy")
	}
	if CloneAnswerBox(nil) != nil {
		t.Fatal("CloneAnswerBox(nil) should return nil")
	}
}

func BenchmarkMergeAndDedup(b *testing.B) {
	items := make([]RankedResult, 0, 30)
	for i := range 30 {
		items = append(items, RankedResult{
			Provider: "p",
			Weight:   1.0,
			Position: i + 1,
			Result: omniserp.OrganicResult{
				Title:   "Result",
				Link:    "https://example.com/item",
				Snippet: "Snippet text",
			},
		})
	}

	b.ReportAllocs()
	for b.Loop() {
		_ = MergeAndDedup(items, RankByWeight)
	}
}
