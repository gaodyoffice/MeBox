// Package service — Fanart.tv image provider.
//
// Fanart.tv (https://fanart.tv) hosts community-curated artwork. We use
// it to fill poster / backdrop that TMDb could not provide, or — when
// fanart.fill_only is disabled — to upgrade them with a higher-resolution
// alternative once a TMDb / Bangumi match is established.
//
// Endpoints used:
//
//	GET /v3/movies/{tmdb_id}        (artwork keyed by TMDb id)
//	GET /v3/tv/{thetvdb_id}         (artwork keyed by TheTVDB id)
//
// Fanart returns each image bucket as an unordered array where every entry
// carries a `lang` and a `likes` counter. Picking element 0 discards both, so
// selection goes through pickArtwork: configured language priority first,
// then likes descending, then original order.
//
// The provider is enabled iff secrets.fanart_tv_api_key is non-empty.
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/config"
)

// fanartDefaultLangPriority 是 fanart.poster_lang 未配置时使用的优先级。
const fanartDefaultLangPriority = "zh,en"

// fanartImageEntry 是 Fanart.tv 返回的单张图片。Lang 用于语言分层，Likes 是
// 社区点赞数的字符串形式（Fanart.tv 一直以字符串下发，解析失败按 0 处理）。
type fanartImageEntry struct {
	URL   string `json:"url"`
	Lang  string `json:"lang"`
	Likes string `json:"likes"`
}

// FanartProvider talks to https://webservice.fanart.tv.
type FanartProvider struct {
	cfg    *config.Config
	log    *zap.Logger
	client *http.Client
}

// NewFanartProvider is the constructor.
func NewFanartProvider(cfg *config.Config, log *zap.Logger) *FanartProvider {
	return &FanartProvider{
		cfg:    cfg,
		log:    log,
		client: NewExternalHTTPClient(15 * time.Second),
	}
}

// Enabled reports whether an API key is configured.
func (f *FanartProvider) Enabled() bool { return f.cfg.Secrets.FanartAPIKey != "" }

// Artwork is the high-res image set returned by Fanart.tv. The *Lang fields
// describe which language tier the picked image came from, so callers can log
// the decision without re-parsing the response.
type Artwork struct {
	Poster       string `json:"poster"`
	Backdrop     string `json:"backdrop"`
	Logo         string `json:"logo"`
	Thumb        string `json:"thumb"`
	PosterLang   string `json:"poster_lang,omitempty"`
	BackdropLang string `json:"backdrop_lang,omitempty"`
	LogoLang     string `json:"logo_lang,omitempty"`
	ThumbLang    string `json:"thumb_lang,omitempty"`
}

// langPriority 解析 fanart.poster_lang，空值回落到默认 zh,en。
func (f *FanartProvider) langPriority() []string {
	raw := ""
	if f != nil && f.cfg != nil {
		raw = f.cfg.Fanart.PosterLang
	}
	return fanartLangPriority(raw)
}

// fanartLangPriority 把 "zh,en" 解析成有序的小写语言标签列表。
func fanartLangPriority(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		raw = fanartDefaultLangPriority
	}
	out := make([]string, 0, 4)
	seen := make(map[string]bool, 4)
	for _, part := range strings.Split(raw, ",") {
		lang := normalizeArtworkLang(part)
		if lang == "" || seen[lang] {
			continue
		}
		seen[lang] = true
		out = append(out, lang)
	}
	if len(out) == 0 {
		return []string{"zh", "en"}
	}
	return out
}

// normalizeArtworkLang 统一大小写与分隔符，Fanart.tv 下发 "zh" / "zh-CN" /
// "en" / "00"（语言中立）。
func normalizeArtworkLang(raw string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "_", "-")
}

// fanartLangTier 计算一张图的层级，越小越优先。同一语言位内，带地区后缀的
// 具体标签排在裸标签之前；配置 zh,en 时的顺序即 zh-CN > zh > en > 其它。
// 未命中的语言（含 Fanart.tv 的 "00" 中立图）统一落在最后一层。
func fanartLangTier(lang string, priority []string) int {
	normalized := normalizeArtworkLang(lang)
	if normalized == "" {
		return len(priority)*2 + 1
	}
	for i, want := range priority {
		if normalized == want {
			return i*2 + 1
		}
		if strings.HasPrefix(normalized, want+"-") {
			return i * 2
		}
	}
	return len(priority)*2 + 1
}

// fanartLikes 把 likes 字符串转成整数，非数字按 0（不 panic、不丢图）。
func fanartLikes(entry fanartImageEntry) int {
	n, err := strconv.Atoi(strings.TrimSpace(entry.Likes))
	if err != nil {
		return 0
	}
	return n
}

// pickArtwork 按「语言优先级 → likes 降序 → 原顺序」选一张可用图。
// 空 URL 的条目直接跳过，保证不会把空串选出来。
func pickArtwork(entries []fanartImageEntry, priority []string) (fanartImageEntry, bool) {
	var best fanartImageEntry
	bestTier, bestLikes := 0, 0
	found := false
	for _, entry := range entries {
		if strings.TrimSpace(entry.URL) == "" {
			continue
		}
		tier := fanartLangTier(entry.Lang, priority)
		likes := fanartLikes(entry)
		if !found || tier < bestTier || (tier == bestTier && likes > bestLikes) {
			best, bestTier, bestLikes, found = entry, tier, likes, true
		}
	}
	return best, found
}

// MovieArtwork looks up the artwork bundle for a TMDb movie id.
func (f *FanartProvider) MovieArtwork(ctx context.Context, tmdbID int) (*Artwork, error) {
	if !f.Enabled() || tmdbID <= 0 {
		return nil, nil
	}
	type page struct {
		MoviePoster []fanartImageEntry `json:"movieposter"`
		MovieBackgr []fanartImageEntry `json:"moviebackground"`
		HDLogo      []fanartImageEntry `json:"hdmovielogo"`
		MovieThumb  []fanartImageEntry `json:"moviethumb"`
	}
	u := fmt.Sprintf("https://webservice.fanart.tv/v3/movies/%d?api_key=%s",
		tmdbID, f.cfg.Secrets.FanartAPIKey)
	var p page
	if err := f.getJSON(ctx, u, &p); err != nil {
		return nil, err
	}
	priority := f.langPriority()
	a := &Artwork{}
	if entry, ok := pickArtwork(p.MoviePoster, priority); ok {
		a.Poster, a.PosterLang = entry.URL, normalizeArtworkLang(entry.Lang)
	}
	if entry, ok := pickArtwork(p.MovieBackgr, priority); ok {
		a.Backdrop, a.BackdropLang = entry.URL, normalizeArtworkLang(entry.Lang)
	}
	if entry, ok := pickArtwork(p.HDLogo, priority); ok {
		a.Logo, a.LogoLang = entry.URL, normalizeArtworkLang(entry.Lang)
	}
	if entry, ok := pickArtwork(p.MovieThumb, priority); ok {
		a.Thumb, a.ThumbLang = entry.URL, normalizeArtworkLang(entry.Lang)
	}
	return a, nil
}

// TVArtwork looks up artwork for a TheTVDB series id.
func (f *FanartProvider) TVArtwork(ctx context.Context, theTVDBID string) (*Artwork, error) {
	if !f.Enabled() || theTVDBID == "" {
		return nil, nil
	}
	type page struct {
		TVPoster  []fanartImageEntry `json:"tvposter"`
		ShowBack  []fanartImageEntry `json:"showbackground"`
		HDLogo    []fanartImageEntry `json:"hdtvlogo"`
		ClearLogo []fanartImageEntry `json:"clearlogo"`
		TVThumb   []fanartImageEntry `json:"tvthumb"`
	}
	u := fmt.Sprintf("https://webservice.fanart.tv/v3/tv/%s?api_key=%s",
		theTVDBID, f.cfg.Secrets.FanartAPIKey)
	var p page
	if err := f.getJSON(ctx, u, &p); err != nil {
		return nil, err
	}
	priority := f.langPriority()
	a := &Artwork{}
	if entry, ok := pickArtwork(p.TVPoster, priority); ok {
		a.Poster, a.PosterLang = entry.URL, normalizeArtworkLang(entry.Lang)
	}
	if entry, ok := pickArtwork(p.ShowBack, priority); ok {
		a.Backdrop, a.BackdropLang = entry.URL, normalizeArtworkLang(entry.Lang)
	}
	if entry, ok := pickArtwork(p.HDLogo, priority); ok {
		a.Logo, a.LogoLang = entry.URL, normalizeArtworkLang(entry.Lang)
	} else if entry, ok := pickArtwork(p.ClearLogo, priority); ok {
		a.Logo, a.LogoLang = entry.URL, normalizeArtworkLang(entry.Lang)
	}
	if entry, ok := pickArtwork(p.TVThumb, priority); ok {
		a.Thumb, a.ThumbLang = entry.URL, normalizeArtworkLang(entry.Lang)
	}
	return a, nil
}

// fanartLogRef 只保留 host+path：Fanart.tv 的图片 URL 带签名/尺寸参数，
// 整串进日志既噪音大又难比对。
func fanartLogRef(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host + u.Path
}

func (f *FanartProvider) getJSON(ctx context.Context, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "MeBox/0.1")
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("fanart %s: %d", u, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
