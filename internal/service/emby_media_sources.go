package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/truewhile/MeBox/internal/model"
	"github.com/truewhile/MeBox/internal/repository"
)

func (e *EmbyService) mediaSourcesForItem(ctx context.Context, m *model.Media, asEmbedded, directOnly bool) []map[string]any {
	siblings := e.mediaVersionSiblings(ctx, m)
	if len(siblings) == 0 {
		return []map[string]any{e.mediaSource(ctx, m, asEmbedded, directOnly)}
	}
	sources := make([]map[string]any, 0, len(siblings))
	for i := range siblings {
		media := siblings[i]
		sources = append(sources, e.mediaSource(ctx, &media, asEmbedded, directOnly))
	}
	return sources
}

func (e *EmbyService) mediaVersionSiblings(ctx context.Context, m *model.Media) []model.Media {
	if e == nil || e.repo == nil || e.repo.DB == nil || m == nil || strings.TrimSpace(m.ID) == "" {
		return nil
	}
	libraryIDs := e.mergedLibraryIDs(ctx, m.LibraryID)
	if len(libraryIDs) == 0 {
		libraryIDs = []string{m.LibraryID}
	}
	// 排序后的副本：缓存键要稳定，不能随 mergedLibraryIDs 的返回顺序变化。
	libs := append([]string(nil), libraryIDs...)
	sort.Strings(libs)
	// 版本组的结果对组内任一成员都成立，只随扫描/刮削变化。去掉 SQL 预筛之后
	// 单次详情要把整库候选读进内存逐行算键，不缓存会让「逐部点开详情」明显变慢。
	// 同一组的已刮削分片与 pending 分片会算出不同的（无 vouch）键，因此可能各
	// 存一份缓存，但两份的结果集相同，不影响正确性。
	cacheKey := embyVersionSiblingsCacheKey(libs, e.mediaVersionKey(m))
	if e.cache != nil {
		if obj, ok := e.cache.GetObject(cacheKey); ok {
			if cached, ok := obj.([]model.Media); ok {
				out := make([]model.Media, len(cached))
				copy(out, cached)
				return out
			}
		}
	}
	rows := e.versionSiblingCandidates(ctx, m, libs)
	if len(rows) == 0 {
		return []model.Media{*m}
	}
	// 同番号只要有一个分片被刮削确认为成人内容，未刮削的分片也按番号折叠，
	// 与列表分组（groupMediaVersions）保持同一口径。
	vouched := adultCodesVouchedByNSFW(rows)
	targetKey := e.mediaVersionKeyWithVouch(m, vouched)
	if targetKey == "" {
		return []model.Media{*m}
	}
	filtered := make([]model.Media, 0, len(rows))
	for i := range rows {
		if e.mediaVersionKeyWithVouch(&rows[i], vouched) == targetKey {
			filtered = append(filtered, rows[i])
		}
	}
	rows = filtered
	if len(rows) == 0 {
		return []model.Media{*m}
	}
	rows = e.collapseExactPathRows(rows)
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].ID == m.ID {
			return true
		}
		if rows[j].ID == m.ID {
			return false
		}
		return preferMediaVersion(rows[i], rows[j])
	})
	if e.cache != nil {
		cached := make([]model.Media, len(rows))
		copy(cached, rows)
		e.cache.SetObject(cacheKey, cached, e.embyVersionSiblingsCacheTTL())
	}
	return rows
}

// embyVersionSiblingsCacheTTL 与 Web 侧 derivedReadCacheTTL 对齐：候选集只随
// 扫描/刮削变化，缓存至少保留 10 分钟；扫描后由 invalidateMediaCache 统一清掉
// （键名带 media: 前缀）。
func (e *EmbyService) embyVersionSiblingsCacheTTL() time.Duration {
	const floor = 10 * time.Minute
	if ttl := time.Duration(e.mediaCacheTTLSeconds()) * time.Second; ttl > floor {
		return ttl
	}
	return floor
}

// versionSiblingCandidates 取「可能与 m 同组」的候选行。
//
// 成人条目，以及路径/标题里带番号的待刮削条目，一律不预先收窄：番号常常只
// 存在于路径里，本地 NFO 来源的分片没有 douban_id / thetvdb_id，按 title+year
// 收窄会把同番号的其它分片直接从 SQL 里排除掉，表现就是列表页折出了一张卡、
// 详情页却只剩一个 MediaSource。
//
// 其余条目仍按最强身份（series_id / tmdb / bangumi / douban / thetvdb）收窄，
// 避免每次详情都把整库读进内存。
func (e *EmbyService) versionSiblingCandidates(ctx context.Context, m *model.Media, libraryIDs []string) []model.Media {
	hasAdultCode := mediaAdultGroupCode(*m) != "" ||
		canonicalAdultGroupCode(AdultCodeFromMediaPath(m.Path)) != ""
	if !hasAdultCode {
		if rows, narrowed, err := e.repo.Media.ListVersionCandidates(ctx, libraryIDs, *m, embyVersionSiblingsScanLimit); err == nil && narrowed {
			return rows
		}
	}
	rows, err := e.repo.Media.ListByLibrariesFilteredNoCount(ctx, libraryIDs, 0, embyVersionSiblingsScanLimit,
		repository.MediaQueryFilter{IncludeNSFW: true, PrimaryOnly: true})
	if err != nil {
		return nil
	}
	return rows
}

func (e *EmbyService) collapseExactPathRows(rows []model.Media) []model.Media {
	if len(rows) < 2 {
		return rows
	}
	out := rows[:0]
	seen := map[string]struct{}{}
	for _, row := range rows {
		path := strings.TrimSpace(row.Path)
		if path != "" {
			if _, ok := seen[path]; ok {
				continue
			}
			seen[path] = struct{}{}
		}
		out = append(out, row)
	}
	return out
}

// embyVersionSiblingsScanLimit 限制单次详情页候选集读取的行数。历史实现用
// StartIndex 窗口读全库；这里取 5000 行覆盖线上最大的单库（里番库 4201 行），
// 超出时与 Web 侧 loadVersionSiblings 的行为一致（同样按 5000 行封顶）。
const embyVersionSiblingsScanLimit = 5000

// embyVersionSiblingsCacheKey 是「同片多版本」候选集的缓存键。
//
// 与 Web 侧 versionSiblingsCacheKey 同构：版本组的结果只随扫描/刮削变化，按
// 「合并库集合 + 版本组键」缓存。键名带 media: 前缀，扫描/刮削后的
// invalidateMediaCache 会一并清掉。
func embyVersionSiblingsCacheKey(libraryIDs []string, groupKey string) string {
	parts := append([]string{"emby-version-siblings-v1"}, libraryIDs...)
	parts = append(parts, groupKey)
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return "media:emby:version-siblings:" + hex.EncodeToString(sum[:])
}

// mediaVersionKey 是 Emby 侧的版本身份键，必须与 Web 列表口径逐字节一致：
// 直接复用 mediaVersionGroupKeyWithAdultVouch + mediaVersionMergeKey，不再维护
// 第二套身份逻辑。
//
// 历史实现自己拼 "|title:..|y:.." 键，缺成人番号分支、剧集键恒带 year（里番库
// 4201 行里 3321 行 year=0），同一部片会被拆成两张卡：实测 Web 3055 张、Emby
// 3127 张，72 张全是 Emby 该合没合。
//
// 注意：未刮削分片只有在拿到整批 vouch 集合（adultCodesVouchedByNSFW）之后才
// 会落到番号分组上，所以批量场景请用 mediaVersionKeyWithVouch，别用这个单行
// 版本。本函数不查库、不依赖服务状态，同一条媒体任何时候都算出同一个键。
func (e *EmbyService) mediaVersionKey(m *model.Media) string {
	if e == nil || m == nil {
		return ""
	}
	return e.mediaVersionKeyWithVouch(m, nil)
}

// mediaVersionKeyWithVouch 是带整批成人 vouch 上下文的版本身份键。
func (e *EmbyService) mediaVersionKeyWithVouch(m *model.Media, vouched map[string]bool) string {
	if e == nil || m == nil {
		return ""
	}
	key := mediaVersionGroupKeyWithAdultVouch(*m, vouched)
	if key == "" {
		return ""
	}
	return mediaVersionMergeKey(*m, key)
}

func preferMediaVersion(candidate, current model.Media) bool {
	candidateCloud := strings.TrimSpace(candidate.STRMURL) != "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(candidate.Path)), "cloud://")
	currentCloud := strings.TrimSpace(current.STRMURL) != "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(current.Path)), "cloud://")
	if candidateCloud != currentCloud {
		return !candidateCloud
	}
	if candidate.Width != current.Width {
		return candidate.Width > current.Width
	}
	if candidate.SizeBytes != current.SizeBytes {
		return candidate.SizeBytes > current.SizeBytes
	}
	return candidate.CreatedAt.After(current.CreatedAt)
}

func embySTRMStreamURL(mediaID string) string {
	return "/api/stream/" + url.PathEscape(strings.TrimSpace(mediaID))
}

func embyDirectStreamURL(mediaID, container string) string {
	mediaID = strings.TrimSpace(mediaID)
	container = strings.Trim(strings.ToLower(container), ". ")
	if container == "" || container == "strm" {
		return "/Videos/" + mediaID + "/stream"
	}
	return "/Videos/" + mediaID + "/stream." + container
}

func (e *EmbyService) mediaStreams(ctx context.Context, m *model.Media) []map[string]any {
	streams := []map[string]any{}
	if m.VideoCodec != "" || m.Width > 0 {
		streams = append(streams, map[string]any{
			"Codec":        m.VideoCodec,
			"Type":         "Video",
			"Index":        0,
			"Width":        m.Width,
			"Height":       m.Height,
			"AspectRatio":  "",
			"IsDefault":    true,
			"IsForced":     false,
			"IsExternal":   false,
			"DisplayTitle": fmt.Sprintf("%dx%d %s", m.Width, m.Height, m.VideoCodec),
		})
	}
	if m.AudioCodec != "" {
		streams = append(streams, map[string]any{
			"Codec":      m.AudioCodec,
			"Type":       "Audio",
			"Index":      1,
			"IsDefault":  true,
			"IsForced":   false,
			"IsExternal": false,
		})
	}
	if len(streams) == 0 {
		streams = append(streams, map[string]any{
			"Codec":        "unknown",
			"Type":         "Video",
			"Index":        0,
			"IsDefault":    true,
			"IsForced":     false,
			"IsExternal":   false,
			"DisplayTitle": "Video",
		})
	}
	streams = e.appendSubtitleStreams(ctx, streams, m)
	return streams
}

// appendSubtitleStreams discovers sideloaded external subtitle tracks next to
// the video and advertises them as Emby Subtitle MediaStreams so third-party
// clients can request them via /Videos/:id/Subtitles/:index/Stream. When no
// service is wired, discovery fails, or there are no tracks, the existing
// stream list is returned unchanged.
//
// The streams follow the official Emby external-subtitle contract:
//   - Codec reports the source codec (ass/ssa/subrip/vtt), matching the RAW
//     bytes served at the DeliveryUrl (see ServeSubtitleStream / ServeRaw).
//   - Index is stable and global across the MediaSource (Video 0, Audio 1,
//     subtitles 2, 3, ...). It never shifts to 1 when audio is absent.
//   - IsDefault is false (external subtitles are never auto-selected).
//   - Path and DeliveryMethod identify the sidecar file.
func (e *EmbyService) appendSubtitleStreams(ctx context.Context, streams []map[string]any, m *model.Media) []map[string]any {
	if e == nil || e.subtitle == nil || m == nil {
		return streams
	}
	// Emby 字幕只列表外挂字幕文件：云盘/strm 媒体的容器内嵌字幕不做服务端
	// 提取，客户端直连播放直链时自行解析。
	tracks, err := e.subtitle.DiscoverExternalOnly(ctx, m.ID)
	if err != nil || len(tracks) == 0 {
		return streams
	}
	// Subtitle indexes continue after Video (0) and Audio (1). When Audio is
	// absent (e.g. STRM media), the fallback "unknown" Video stream fills slot 0
	// and subtitles still start at 1; when Audio is present they start at 2.
	next := 1
	if m.AudioCodec != "" {
		next = 2
	}
	mediaID := strings.TrimSpace(m.ID)
	for _, t := range tracks {
		index := next
		next++
		codec := subtitleCodecFromExt(t.Codec)
		streams = append(streams, map[string]any{
			"Codec":          codec,
			"DeliveryFormat": codec,
			"Container":      codec,
			"Type":           "Subtitle",
			"Index":          index,
			"IsExternal":     true,
			"IsForced":       false,
			"IsDefault":      false,
			"Language":       t.Lang,
			"DisplayTitle":   subtitleDisplayTitle(t),
			"Path":           strings.TrimSpace(t.Path),
			"DeliveryMethod": "External",
			// Official Emby / Swagger shape:
			//   /Videos/{Id}/{MediaSourceId}/Subtitles/{Index}/Stream.{Format}
			// MediaSourceId is a bare path parameter whose value is the
			// MediaSource.Id (== m.ID here). No "mediasource_" prefix: that
			// prefix only appears in real servers because their MediaSource.Id
			// value itself starts with it, not because the route template says so.
			"IsTextSubtitleStream":   true, // external sidecar files are always text subtitles
			"SupportsExternalStream": true,
			"DeliveryUrl":            "/Videos/" + mediaID + "/" + mediaID + "/Subtitles/" + fmt.Sprint(index) + "/Stream." + codec,
		})
	}
	return streams
}

// subtitleCodecFromExt maps a subtitle source codec identifier (which is the
// track's extension-derived codec, e.g. "srt"/"ass"/"ssa"/"vtt") to the codec
// name Emby clients expect in MediaStreams. SRT is advertised as "subrip" (the
// official Emby/Jellyfin naming) while ASS/SSA/VTT keep their names.
func subtitleCodecFromExt(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "srt":
		return "subrip"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

// SubtitleContentType returns a Content-Type for a subtitle codec name.
func SubtitleContentType(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "srt", "subrip":
		return "application/x-subrip; charset=utf-8"
	case "vtt":
		return "text/vtt; charset=utf-8"
	default: // ass, ssa
		return "text/plain; charset=utf-8"
	}
}

// SubtitleCodecFromFormat maps a subtitle format suffix from a delivery URL
// (e.g. "ass", "srt", "subrip", "vtt", "ssa") to the codec name used for the
// Content-Type header. Unknown formats are returned lowercase unchanged.
func SubtitleCodecFromFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "srt", "subrip":
		return "subrip"
	case "vtt":
		return "vtt"
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	default:
		return strings.ToLower(strings.TrimSpace(format))
	}
}

func subtitleDisplayTitle(t SubtitleTrack) string {
	// Prefer an explicit language label (e.g. "中文", "en"), otherwise fall back
	// to a friendly "字幕 (ASS)"-style label matching official Emby instead of a
	// bare "und" or a raw filename.
	if label := strings.TrimSpace(t.Label); label != "" && !strings.EqualFold(label, "und") {
		return label
	}
	codec := subtitleCodecFromExt(t.Codec)
	codecDisplay := strings.ToUpper(strings.TrimSpace(codec))
	if codecDisplay == "" {
		codecDisplay = "Subtitle"
	}
	return "字幕 (" + codecDisplay + ")"
}
