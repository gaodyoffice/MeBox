package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/truewhile/MeBox/internal/config"
)

// fanartStubTransport 让 FanartProvider 在不联网的情况下拿到固定 JSON。
type fanartStubTransport struct {
	body string
}

func (t fanartStubTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(t.body)),
	}, nil
}

// newFanartTestProvider 返回一个走 stub transport 的 provider，外加它能被
// 断言的结构化日志。
func newFanartTestProvider(t *testing.T, fillOnly *bool, body string) (*FanartProvider, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	cfg := &config.Config{}
	cfg.Secrets.FanartAPIKey = "test-key"
	cfg.Fanart.FillOnly = fillOnly
	provider := &FanartProvider{
		cfg:    cfg,
		log:    zap.New(core),
		client: &http.Client{Transport: fanartStubTransport{body: body}},
	}
	return provider, logs
}

func boolPtr(v bool) *bool { return &v }

// TestFanartPickArtworkPrefersConfiguredLanguage 覆盖「语言优先于 likes」：
// 英文图点赞更高，但配置 zh,en 时仍选中文图。
func TestFanartPickArtworkPrefersConfiguredLanguage(t *testing.T) {
	entries := []fanartImageEntry{
		{URL: "https://assets.fanart.tv/en.jpg", Lang: "en", Likes: "900"},
		{URL: "https://assets.fanart.tv/zh.jpg", Lang: "zh", Likes: "1"},
	}
	got, ok := pickArtwork(entries, fanartLangPriority("zh,en"))
	if !ok {
		t.Fatal("expected an artwork pick")
	}
	if got.URL != "https://assets.fanart.tv/zh.jpg" || got.Lang != "zh" {
		t.Fatalf("expected zh entry despite lower likes, got %q/%q", got.URL, got.Lang)
	}
}

// TestFanartPickArtworkLikesWithinSameLang 同语言层内按 likes 降序。
func TestFanartPickArtworkLikesWithinSameLang(t *testing.T) {
	entries := []fanartImageEntry{
		{URL: "https://assets.fanart.tv/zh-low.jpg", Lang: "zh", Likes: "5"},
		{URL: "https://assets.fanart.tv/zh-high.jpg", Lang: "zh", Likes: "99"},
	}
	got, ok := pickArtwork(entries, fanartLangPriority("zh,en"))
	if !ok {
		t.Fatal("expected an artwork pick")
	}
	if got.URL != "https://assets.fanart.tv/zh-high.jpg" {
		t.Fatalf("expected highest-likes zh entry, got %q", got.URL)
	}
}

// TestFanartPickArtworkFallsBackToEnglish 没有中文图时退到 en 层，层内取
// likes 最高的那张；不相关语言（ja）不当首选。
func TestFanartPickArtworkFallsBackToEnglish(t *testing.T) {
	entries := []fanartImageEntry{
		{URL: "https://assets.fanart.tv/ja.jpg", Lang: "ja", Likes: "999"},
		{URL: "https://assets.fanart.tv/en-3.jpg", Lang: "en", Likes: "3"},
		{URL: "https://assets.fanart.tv/en-42.jpg", Lang: "en", Likes: "42"},
	}
	got, ok := pickArtwork(entries, fanartLangPriority("zh,en"))
	if !ok {
		t.Fatal("expected an artwork pick")
	}
	if got.URL != "https://assets.fanart.tv/en-42.jpg" || got.Lang != "en" {
		t.Fatalf("expected en entry with likes 42, got %q/%q", got.URL, got.Lang)
	}
}

// TestFanartPickArtworkNonNumericLikes likes 不是数字时按 0 处理，不 panic。
func TestFanartPickArtworkNonNumericLikes(t *testing.T) {
	entries := []fanartImageEntry{
		{URL: "https://assets.fanart.tv/zh-garbage.jpg", Lang: "zh", Likes: "not-a-number"},
		{URL: "https://assets.fanart.tv/zh-seven.jpg", Lang: "zh", Likes: "7"},
	}
	got, ok := pickArtwork(entries, fanartLangPriority("zh,en"))
	if !ok {
		t.Fatal("expected an artwork pick")
	}
	if got.URL != "https://assets.fanart.tv/zh-seven.jpg" {
		t.Fatalf("expected garbage likes to count as 0, got %q", got.URL)
	}
	if fanartLikes(fanartImageEntry{Likes: "  "}) != 0 || fanartLikes(fanartImageEntry{Likes: "abc"}) != 0 {
		t.Fatal("expected unparsable likes to be 0")
	}
}

const fanartMovieBody = `{
  "movieposter": [
    {"url": "https://assets.fanart.tv/fanart/movies/550/poster-en.jpg", "lang": "en", "likes": "50"},
    {"url": "https://assets.fanart.tv/fanart/movies/550/poster-zh.jpg", "lang": "zh", "likes": "3"}
  ],
  "moviebackground": [
    {"url": "https://assets.fanart.tv/fanart/movies/550/backdrop-zh.jpg", "lang": "zh", "likes": "8"}
  ]
}`

// TestFanartFillOnlySkipsExistingPoster fill_only=true（默认）时 TMDb 已有的
// poster 不被覆盖，只有空的 backdrop 用 fanart 补，日志记 fill_only_skip。
func TestFanartFillOnlySkipsExistingPoster(t *testing.T) {
	provider, logs := newFanartTestProvider(t, boolPtr(true), fanartMovieBody)
	scraper := &ScraperService{
		cfg:    provider.cfg,
		log:    provider.log,
		fanart: provider,
	}
	match := &Match{
		TMDbID:      550,
		PosterURL:   "https://image.tmdb.org/t/p/w500/tmdb-poster.jpg",
		BackdropURL: "",
	}
	scraper.applyFanartArtwork(context.Background(), match)

	if match.PosterURL != "https://image.tmdb.org/t/p/w500/tmdb-poster.jpg" {
		t.Fatalf("fill_only must not overwrite the TMDb poster, got %q", match.PosterURL)
	}
	if match.BackdropURL != "https://assets.fanart.tv/fanart/movies/550/backdrop-zh.jpg" {
		t.Fatalf("expected empty backdrop to be filled, got %q", match.BackdropURL)
	}

	var sawSkip, sawFill bool
	for _, entry := range logs.FilterMessage("fanart artwork picked").All() {
		fields := entry.ContextMap()
		reason, _ := fields["reason"].(string)
		kind, _ := fields["kind"].(string)
		image, _ := fields["image"].(string)
		if strings.Contains(image, "://") || strings.Contains(image, "?") {
			t.Fatalf("image field must be host+path only, got %q", image)
		}
		if kind == "poster" && reason == "fill_only_skip" {
			sawSkip = true
			if lang, _ := fields["lang"].(string); lang != "zh" {
				t.Fatalf("expected picked lang zh for poster, got %q", lang)
			}
		}
		if kind == "backdrop" && reason == "lang_priority" {
			sawFill = true
		}
	}
	if !sawSkip {
		t.Fatalf("expected a fill_only_skip log for poster, got %v", logs.All())
	}
	if !sawFill {
		t.Fatalf("expected a lang_priority log for backdrop, got %v", logs.All())
	}
}

// TestFanartFillOnlyDisabledOverwrites fill_only=false 回到旧行为：无条件覆盖。
func TestFanartFillOnlyDisabledOverwrites(t *testing.T) {
	provider, logs := newFanartTestProvider(t, boolPtr(false), fanartMovieBody)
	scraper := &ScraperService{
		cfg:    provider.cfg,
		log:    provider.log,
		fanart: provider,
	}
	match := &Match{
		TMDbID:      550,
		PosterURL:   "https://image.tmdb.org/t/p/w500/tmdb-poster.jpg",
		BackdropURL: "https://image.tmdb.org/t/p/original/tmdb-backdrop.jpg",
	}
	scraper.applyFanartArtwork(context.Background(), match)

	if match.PosterURL != "https://assets.fanart.tv/fanart/movies/550/poster-zh.jpg" {
		t.Fatalf("fill_only=false must overwrite poster, got %q", match.PosterURL)
	}
	if match.BackdropURL != "https://assets.fanart.tv/fanart/movies/550/backdrop-zh.jpg" {
		t.Fatalf("fill_only=false must overwrite backdrop, got %q", match.BackdropURL)
	}
	for _, entry := range logs.FilterMessage("fanart artwork picked").All() {
		if reason, _ := entry.ContextMap()["reason"].(string); reason != "lang_priority" {
			t.Fatalf("expected lang_priority when overwriting, got %q", reason)
		}
	}
}
