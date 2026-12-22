package service

import (
	"testing"
	"time"

	"github.com/truewhile/MeBox/internal/model"
)

// 版本折叠的「两套键」回归测试。
//
// Web 列表用 groupMediaVersions 分组，Emby 列表用 mediaVersionKey 去重：两条
// 路径各自维护一份身份键时，同一个里番库会算出 3127（Emby）vs 3055（Web）
// 张卡 —— 72 张差异全是「同一部片被 Emby 拆成两张」。修法是把 Emby 的键完全
// 建立在 Web 的键函数之上，这份测试用同一批夹具锁死「两边卡片数必须相等」。
//
// 夹具按线上四类差异构造（全部假数据，不引用真实片名/路径）：
//
//	A 同片多版本：2160p / 1080p，标题与年份完全相同
//	B 同番号不同后缀标题：一条已刮削（nsfw=true），一条仍 pending（nsfw=false）
//	C 同集但 year 一个为 0、一个非 0
//	D 两个不同作品：展示标题相同、原始文件名编号不同，必须仍然分开
//
// 七行合起来应当只有五张卡：A→1、B→1、C→1、D→2。
const parityFixtureCards = 5

func seedVersionKeyParityFixture(t *testing.T, svc *EmbyService) (string, []model.Media) {
	t.Helper()
	lib := model.Library{Name: "Parity Fixture", Path: "/media/fixture/parity", Type: "movie", Enabled: true}
	if err := svc.repo.Library.Create(t.Context(), &lib); err != nil {
		t.Fatalf("create library: %v", err)
	}
	base := time.Date(2021, 3, 1, 0, 0, 0, 0, time.UTC)
	rows := []model.Media{
		// A 同片多版本：分辨率不同、标题相同 → 一张卡。
		{
			Base:      model.Base{ID: "parity-a-2160", CreatedAt: base.Add(time.Minute)},
			LibraryID: lib.ID, Title: "Fixture Alpha",
			Path: "/media/fixture/parity/alpha/alpha.2160p.mkv", Year: 2021, Width: 3840, SizeBytes: 4000,
		},
		{
			Base:      model.Base{ID: "parity-a-1080", CreatedAt: base.Add(2 * time.Minute)},
			LibraryID: lib.ID, Title: "Fixture Alpha",
			Path: "/media/fixture/parity/alpha/alpha.1080p.mkv", Year: 2021, Width: 1920, SizeBytes: 2000,
		},
		// B 同番号不同后缀标题：已刮削一条 + 未刮削一条 → 一张卡（靠番号）。
		{
			Base:      model.Base{ID: "parity-b-scraped", CreatedAt: base.Add(3 * time.Minute)},
			LibraryID: lib.ID, Title: "ABCD-123", Path: "/media/fixture/parity/b/ABCD-123.strm", NSFW: true,
		},
		{
			Base:      model.Base{ID: "parity-b-pending", CreatedAt: base.Add(4 * time.Minute)},
			LibraryID: lib.ID, Title: "ABCD-123 part2 未刮削标题", Path: "/media/fixture/parity/b/ABCD-123-part2.strm",
		},
		// C 同集、year 一个为 0 一个为 2022 → 一张卡（剧集键不带 year）。
		{
			Base:      model.Base{ID: "parity-c-e3-a", CreatedAt: base.Add(5 * time.Minute)},
			LibraryID: lib.ID, Title: "Fixture Gamma",
			Path: "/media/fixture/parity/gamma/S01E03.1080p.mkv", SeasonNum: 1, EpisodeNum: 3,
		},
		{
			Base:      model.Base{ID: "parity-c-e3-b", CreatedAt: base.Add(6 * time.Minute)},
			LibraryID: lib.ID, Title: "Fixture Gamma",
			Path: "/media/fixture/parity/gamma/S01E03.2160p.mkv", SeasonNum: 1, EpisodeNum: 3, Year: 2022,
		},
		// D 两个不同作品：展示标题相同，原始文件名编号不同 → 两张卡。
		{
			Base:      model.Base{ID: "parity-d-1", CreatedAt: base.Add(7 * time.Minute)},
			LibraryID: lib.ID, Title: "Fixture Delta", OriginalName: "Fixture Delta 1",
			Path: "/media/fixture/parity/delta/1.mkv", Year: 2020,
		},
		{
			Base:      model.Base{ID: "parity-d-2", CreatedAt: base.Add(8 * time.Minute)},
			LibraryID: lib.ID, Title: "Fixture Delta", OriginalName: "Fixture Delta 2",
			Path: "/media/fixture/parity/delta/2.mkv", Year: 2020,
		},
	}
	if err := svc.repo.DB.CreateInBatches(rows, 100).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	return lib.ID, rows
}

// Emby 的版本身份键去重后的卡片数必须等于 Web 的分组卡片数。两边不一致就是
// 「同一部片在两端被拆成不同数量的卡」，客户端据此判断还有没有下一页，差异
// 会直接变成空页或重复卡。
func TestEmbyVersionKeyMatchesWebMediaVersionGrouping(t *testing.T) {
	svc := newTestEmbyService(t)
	_, rows := seedVersionKeyParityFixture(t, svc)

	webCards := len(groupMediaVersions(rows))
	if webCards != parityFixtureCards {
		t.Fatalf("Web groupMediaVersions = %d cards, want %d (夹具本身写错了)", webCards, parityFixtureCards)
	}

	vouched := adultCodesVouchedByNSFW(rows)
	seen := make(map[string]struct{}, len(rows))
	for i := range rows {
		// 必须带整批 vouch 上下文：单行的 mediaVersionKey 看不到「同番号另一
		// 分片已刮削成功」，pending 分片会落回标题键，整部片被拆成两张卡。
		key := svc.mediaVersionKeyWithVouch(&rows[i], vouched)
		if key == "" {
			continue
		}
		seen[key] = struct{}{}
	}
	if len(seen) != webCards {
		t.Fatalf("mediaVersionKey 去重 = %d cards, want %d (%d 行)；两套键不一致会把同一部片拆成两张卡",
			len(seen), webCards, len(rows))
	}
}

// Emby 列表接口报的 TotalRecordCount 必须是 Web 口径的卡片数。3127 vs 3055
// 就是这条不一致在真实库上的表现。
func TestEmbyItemsCollapsedTotalMatchesWebCardCount(t *testing.T) {
	svc := newTestEmbyService(t)
	libID, rows := seedVersionKeyParityFixture(t, svc)

	want := int64(len(groupMediaVersions(rows)))
	if want != int64(parityFixtureCards) {
		t.Fatalf("Web groupMediaVersions = %d cards, want %d", want, parityFixtureCards)
	}
	out, err := svc.Items(t.Context(), ItemsParams{
		ParentID:   libID,
		Recursive:  true,
		Limit:      20,
		StartIndex: 0,
		SortBy:     "SortName",
		SortOrder:  "Ascending",
	})
	if err != nil {
		t.Fatalf("items: %v", err)
	}
	total, _ := out["TotalRecordCount"].(int64)
	if total != want {
		t.Fatalf("Emby TotalRecordCount = %d, want %d (Web 卡片数)", total, want)
	}
	items, _ := out["Items"].([]map[string]any)
	if len(items) != parityFixtureCards {
		t.Fatalf("Emby returned %d items, want %d", len(items), parityFixtureCards)
	}
}

// 详情页的 MediaSources 候选集必须跟着键一起放宽：键按番号折叠了，候选集若
// 仍按 LOWER(title)=? 收窄，未刮削分片就永远进不了候选，播放源只剩一个。
func TestEmbyMediaVersionSiblingsKeepUnscrapedAdultShard(t *testing.T) {
	svc := newTestEmbyService(t)
	_, rows := seedVersionKeyParityFixture(t, svc)

	cases := []struct {
		name string
		row  *model.Media
		want int
	}{
		{name: "同片多版本", row: &rows[0], want: 2},
		{name: "已刮削分片的番号候选", row: &rows[2], want: 2},
		{name: "未刮削分片的番号候选", row: &rows[3], want: 2},
		{name: "同集不同 year", row: &rows[4], want: 2},
		{name: "不同作品不并组", row: &rows[6], want: 1},
	}
	for _, tc := range cases {
		siblings := svc.mediaVersionSiblings(t.Context(), tc.row)
		if len(siblings) != tc.want {
			ids := make([]string, 0, len(siblings))
			for i := range siblings {
				ids = append(ids, siblings[i].ID)
			}
			t.Fatalf("%s: siblings = %d (%v), want %d", tc.name, len(siblings), ids, tc.want)
		}
	}
}
