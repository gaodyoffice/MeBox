package service

import (
	"context"
	"strings"

	"go.uber.org/zap"

	"github.com/truewhile/MeBox/internal/model"
)

func (s *ScraperService) matchFromMediaExternalIDs(ctx context.Context, m *model.Media, lib *model.Library) *Match {
	if s == nil || m == nil {
		return nil
	}
	mediaType := ""
	if lib != nil {
		mediaType = lib.Type
	}
	if m.TMDbID > 0 {
		if mediaIsEpisodic(m, lib) {
			mediaType = "tv"
		}
		if match := s.manualTMDbMatchByID(ctx, m.TMDbID, normalizeMediaType(mediaType, m.Title, "")); match != nil {
			if s.mediaExternalIDMatchTrusted(m, lib, match, "tmdb") {
				match.Provider = "tmdb"
				preferExistingLocalizedEpisodeTitle(m, lib, match)
				return match
			}
		}
	}
	if strings.TrimSpace(m.DoubanID) != "" && s.douban != nil && s.douban.Enabled() {
		if match, err := s.douban.GetMatchByID(ctx, strings.TrimSpace(m.DoubanID)); err == nil && match != nil {
			if s.mediaExternalIDMatchTrusted(m, lib, match, "douban") {
				match.Provider = "douban"
				preferExistingLocalizedEpisodeTitle(m, lib, match)
				return match
			}
		} else if err != nil {
			s.log.Debug("douban id lookup failed", zap.String("media_id", m.ID), zap.String("douban_id", m.DoubanID), zap.Error(err))
		}
	}
	if m.BangumiID > 0 && s.bangumi != nil && s.bangumi.Enabled() {
		if match, err := s.bangumi.GetSubject(ctx, m.BangumiID); err == nil && match != nil {
			if s.mediaExternalIDMatchTrusted(m, lib, match, "bangumi") {
				match.Provider = "bangumi"
				preferExistingLocalizedEpisodeTitle(m, lib, match)
				return match
			}
		} else if err != nil {
			s.log.Debug("bangumi id lookup failed", zap.String("media_id", m.ID), zap.Int("bangumi_id", m.BangumiID), zap.Error(err))
		}
	}
	if strings.TrimSpace(m.TheTVDBID) != "" && s.thetvdb != nil && s.thetvdb.Enabled() {
		if match, err := s.thetvdb.GetSeriesMatchByID(ctx, strings.TrimSpace(m.TheTVDBID)); err == nil && match != nil {
			if s.mediaExternalIDMatchTrusted(m, lib, match, "thetvdb") {
				match.Provider = "thetvdb"
				preferExistingLocalizedEpisodeTitle(m, lib, match)
				return match
			}
		} else if err != nil {
			s.log.Debug("thetvdb id lookup failed", zap.String("media_id", m.ID), zap.String("thetvdb_id", m.TheTVDBID), zap.Error(err))
		}
	}
	return nil
}

func (s *ScraperService) mediaExternalIDMatchTrusted(m *model.Media, lib *model.Library, match *Match, source string) bool {
	if match == nil || strings.TrimSpace(match.Title) == "" {
		return false
	}
	if mediaPathHintMatchesExternalID(m, lib, match, source) {
		return true
	}
	if !mediaIsEpisodic(m, lib) {
		return true
	}
	if mediaExternalIDSourceMatches(m, match, source) && mediaExternalIDLanguageFallbackTrusted(m, match) {
		return true
	}
	for _, candidate := range scrapeQueryCandidates(m, lib) {
		if unsafeAutomaticEpisodeQuery(candidate) {
			continue
		}
		if automaticMetadataTitleTrusted(candidate, match) {
			return true
		}
	}
	if s != nil && s.log != nil && m != nil {
		s.log.Warn("episode external id match rejected",
			zap.String("media_id", m.ID),
			zap.String("source", source),
			zap.String("title", match.Title),
			zap.String("original_name", match.OriginalName),
			zap.Int("tmdb_id", match.TMDbID),
			zap.Int("bangumi_id", match.BangumiID),
			zap.String("douban_id", match.DoubanID),
			zap.String("thetvdb_id", match.TheTVDBID))
	}
	return false
}

func mediaExternalIDSourceMatches(m *model.Media, match *Match, source string) bool {
	if m == nil || match == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "tmdb":
		return m.TMDbID > 0 && match.TMDbID == m.TMDbID
	case "bangumi":
		return m.BangumiID > 0 && match.BangumiID == m.BangumiID
	case "douban":
		return strings.TrimSpace(m.DoubanID) != "" &&
			strings.TrimSpace(match.DoubanID) == strings.TrimSpace(m.DoubanID)
	case "thetvdb":
		return strings.TrimSpace(m.TheTVDBID) != "" &&
			strings.TrimSpace(match.TheTVDBID) == strings.TrimSpace(m.TheTVDBID)
	default:
		return false
	}
}

func mediaPathHintMatchesExternalID(m *model.Media, lib *model.Library, match *Match, source string) bool {
	if m == nil || match == nil {
		return false
	}
	_, hints := pathHintMetadata(m.Path, mediaIsEpisodic(m, lib))
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "tmdb":
		return hints.TMDbID > 0 && hints.TMDbID == match.TMDbID
	case "bangumi":
		return hints.BangumiID > 0 && hints.BangumiID == match.BangumiID
	case "douban":
		return strings.TrimSpace(hints.DoubanID) != "" &&
			strings.TrimSpace(hints.DoubanID) == strings.TrimSpace(match.DoubanID)
	case "thetvdb":
		return strings.TrimSpace(hints.TheTVDBID) != "" &&
			strings.TrimSpace(hints.TheTVDBID) == strings.TrimSpace(match.TheTVDBID)
	default:
		return false
	}
}

func mediaExternalIDLanguageFallbackTrusted(m *model.Media, match *Match) bool {
	if m == nil || match == nil || containsCJK(match.Title) {
		return false
	}
	title := strings.TrimSpace(m.Title)
	return title != "" &&
		containsCJK(title) &&
		!unsafeAutomaticEpisodeQuery(title) &&
		!organizeMediaTitleLooksLikeRelease(title)
}

func preferExistingLocalizedEpisodeTitle(m *model.Media, lib *model.Library, match *Match) {
	if !mediaIsEpisodic(m, lib) || !mediaExternalIDLanguageFallbackTrusted(m, match) {
		return
	}
	title := strings.TrimSpace(m.Title)
	if strings.TrimSpace(match.OriginalName) == "" {
		match.OriginalName = strings.TrimSpace(match.Title)
	}
	match.Title = title
}

// fanartFillOnly 默认 true：配置缺失（nil 指针）或 cfg 为 nil 时按「只填空」
// 处理，避免存量部署在升级后突然被 fanart 图覆盖 TMDb 主图。
func (s *ScraperService) fanartFillOnly() bool {
	if s == nil || s.cfg == nil || s.cfg.Fanart.FillOnly == nil {
		return true
	}
	return *s.cfg.Fanart.FillOnly
}

func (s *ScraperService) logFanartArtworkPick(kind, lang, rawURL, reason string) {
	if s == nil || s.log == nil {
		return
	}
	lang = normalizeArtworkLang(lang)
	if lang == "" {
		lang = "none"
	}
	s.log.Info("fanart artwork picked",
		zap.String("kind", kind),
		zap.String("lang", lang),
		zap.String("reason", reason),
		zap.String("image", fanartLogRef(rawURL)))
}

func (s *ScraperService) applyFanartArtwork(ctx context.Context, match *Match) {
	if s == nil || s.fanart == nil || !s.fanart.Enabled() || match == nil {
		return
	}
	if match.TMDbID > 0 {
		if a, err := s.fanart.MovieArtwork(ctx, match.TMDbID); err == nil {
			s.mergeFanartArtwork(a, match)
		} else {
			s.log.Debug("fanart movie artwork failed", zap.Int("tmdb_id", match.TMDbID), zap.Error(err))
		}
	}
	if strings.TrimSpace(match.TheTVDBID) != "" {
		if a, err := s.fanart.TVArtwork(ctx, strings.TrimSpace(match.TheTVDBID)); err == nil {
			s.mergeFanartArtwork(a, match)
		} else {
			s.log.Debug("fanart tv artwork failed", zap.String("thetvdb_id", match.TheTVDBID), zap.Error(err))
		}
	}
}

// mergeFanartArtwork 把一组 Fanart.tv 图合并进 match。fill_only（默认）时
// 只在 TMDb 没给主图的情况下填补，已有图不覆盖；fill_only=false 回到旧行为
// （无条件覆盖）。选图本身在 FanartProvider 里完成（语言优先级 + likes）。
func (s *ScraperService) mergeFanartArtwork(a *Artwork, match *Match) {
	if a == nil || match == nil {
		return
	}
	fillOnly := s.fanartFillOnly()
	// 只填空：目标字段已有值（TMDb 给的）就保留，空才用 fanart 的图。
	apply := func(kind, url, lang, current string) string {
		if strings.TrimSpace(url) == "" {
			return current
		}
		reason := "lang_priority"
		if fillOnly && strings.TrimSpace(current) != "" {
			reason = "fill_only_skip"
			s.logFanartArtworkPick(kind, lang, url, reason)
			return current
		}
		s.logFanartArtworkPick(kind, lang, url, reason)
		return url
	}
	match.PosterURL = apply("poster", a.Poster, a.PosterLang, match.PosterURL)
	match.BackdropURL = apply("backdrop", a.Backdrop, a.BackdropLang, match.BackdropURL)
}
