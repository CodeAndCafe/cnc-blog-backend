package stickers

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCatalogContainsAllFivePacksAndCanonicalURLs(t *testing.T) {
	base := ResolveStickerBaseURL("")
	if base != DefaultStickerBaseURL {
		t.Fatalf("got %q, want %q", base, DefaultStickerBaseURL)
	}
	if got := ResolveStickerBaseURL("  https://cdn.example.com/cnc-blog///  "); got != "https://cdn.example.com/cnc-blog" {
		t.Fatalf("got %q", got)
	}
	if got := ResolveStickerBaseURL("   "); got != DefaultStickerBaseURL {
		t.Fatalf("got %q", got)
	}

	catalog := BuildStickerCatalogResponse(base)
	if len(catalog.Packs) != 5 {
		t.Fatalf("len(packs) = %d, want 5", len(catalog.Packs))
	}

	expected := []struct {
		id   string
		name string
		icon string
		ids  []string
	}{
		{
			"capybara", "Capybara Chill", "hi",
			[]string{
				"hi", "love", "haha", "coffee", "ok", "cry", "shocked", "sleepy", "angry", "chill",
				"party", "shy", "thumbs_down", "thinking", "cool", "hungry", "sorry", "working", "money", "mindblown",
			},
		},
		{
			"cat_meme", "Mèo Meme", "huh",
			[]string{
				"huh", "crying_thumbs_up", "smug", "side_eye", "scream", "pop_cat", "polite",
				"ban_hammer", "vibing", "loading", "rich", "dead_inside",
			},
		},
		{
			"husky", "Husky Ngáo", "derp",
			[]string{
				"derp", "awoo", "judge", "happy", "shock", "dramatic", "beg", "sleep", "rage",
				"love", "zoomies", "ok_boss",
			},
		},
		{
			"fat_tiger", "Hổ Béo Meme", "smug",
			[]string{
				"hi", "smug", "haha", "love", "shock", "cry", "angry", "ok",
				"eat", "sleep", "coffee", "work", "rich", "broke", "side_eye", "thumbs_up_cry",
				"shy", "sorry", "flex", "lazy", "party", "thinking", "run", "chef_kiss",
			},
		},
		{
			"fat_dragon", "Rồng Béo Meme", "fire",
			[]string{
				"hi", "fire", "haha", "love", "shock", "cry", "angry", "ok",
				"eat", "sleep", "tea", "work", "smug", "side_eye", "beg", "dead",
				"dance", "shy", "rich", "broke", "clap", "thinking", "bonk", "heart_eyes",
			},
		},
	}

	totalStickers := 0
	for i, exp := range expected {
		pack := catalog.Packs[i]
		if pack.ID != exp.id || pack.Name != exp.name {
			t.Fatalf("pack[%d] = (%q,%q), want (%q,%q)", i, pack.ID, pack.Name, exp.id, exp.name)
		}
		wantIcon := fmt.Sprintf("https://s3.codeandcafe.com/cnc-blog/stickers/%s/%s.webp", exp.id, exp.icon)
		if pack.IconURL != wantIcon {
			t.Fatalf("pack %s iconUrl = %q, want %q", exp.id, pack.IconURL, wantIcon)
		}
		if len(pack.Stickers) != len(exp.ids) {
			t.Fatalf("pack %s len = %d, want %d", exp.id, len(pack.Stickers), len(exp.ids))
		}
		totalStickers += len(pack.Stickers)
		for j, expID := range exp.ids {
			s := pack.Stickers[j]
			if s.ID != expID || s.PackID != exp.id {
				t.Fatalf("sticker (%s,%d) = (%s,%s), want %s", exp.id, j, s.PackID, s.ID, expID)
			}
			wantURL := fmt.Sprintf("https://s3.codeandcafe.com/cnc-blog/stickers/%s/%s.webp", exp.id, expID)
			if s.URL != wantURL {
				t.Fatalf("url = %q, want %q", s.URL, wantURL)
			}
			if s.Width != 512 || s.Height != 512 {
				t.Fatalf("dims = %dx%d", s.Width, s.Height)
			}
			if s.Label.VI == "" || s.Label.EN == "" || s.Label.JA == "" {
				t.Fatalf("empty label on %s/%s", exp.id, expID)
			}
			if strings.ContainsAny(s.Label.VI, "\u2014\u2013") || strings.ContainsAny(s.Label.EN, "\u2014\u2013") || strings.ContainsAny(s.Label.JA, "\u2014\u2013") {
				t.Fatalf("label contains em/en dash on %s/%s: %+v", exp.id, expID, s.Label)
			}
			if len(s.Keywords) == 0 {
				t.Fatalf("empty keywords on %s/%s", exp.id, expID)
			}
		}
	}
	if totalStickers != 92 {
		t.Fatalf("totalStickers = %d, want 92", totalStickers)
	}

	raw, err := json.Marshal(catalog)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	packs := parsed["packs"].([]any)
	p0 := packs[0].(map[string]any)
	if p0["iconUrl"] != "https://s3.codeandcafe.com/cnc-blog/stickers/capybara/hi.webp" {
		t.Fatalf("unexpected iconUrl: %v", p0["iconUrl"])
	}
	p3 := packs[3].(map[string]any)
	if p3["id"] != "fat_tiger" || p3["name"] != "Hổ Béo Meme" || p3["iconUrl"] != "https://s3.codeandcafe.com/cnc-blog/stickers/fat_tiger/smug.webp" {
		t.Fatalf("unexpected fat_tiger pack json: %+v", p3)
	}
	p4 := packs[4].(map[string]any)
	if p4["id"] != "fat_dragon" || p4["name"] != "Rồng Béo Meme" || p4["iconUrl"] != "https://s3.codeandcafe.com/cnc-blog/stickers/fat_dragon/fire.webp" {
		t.Fatalf("unexpected fat_dragon pack json: %+v", p4)
	}
}

func TestFindAndHydrateSticker(t *testing.T) {
	if _, ok := FindSticker("capybara", "coffee"); !ok {
		t.Fatal("expected capybara/coffee")
	}
	if _, ok := FindSticker("capybara", "working"); !ok {
		t.Fatal("expected capybara/working")
	}
	if _, ok := FindSticker("cat_meme", "huh"); !ok {
		t.Fatal("expected cat_meme/huh")
	}
	if _, ok := FindSticker("husky", "derp"); !ok {
		t.Fatal("expected husky/derp")
	}
	if _, ok := FindSticker("fat_tiger", "smug"); !ok {
		t.Fatal("expected fat_tiger/smug")
	}
	if _, ok := FindSticker("fat_tiger", "chef_kiss"); !ok {
		t.Fatal("expected fat_tiger/chef_kiss")
	}
	if _, ok := FindSticker("fat_dragon", "fire"); !ok {
		t.Fatal("expected fat_dragon/fire")
	}
	if _, ok := FindSticker("fat_dragon", "heart_eyes"); !ok {
		t.Fatal("expected fat_dragon/heart_eyes")
	}
	for _, bad := range [][2]string{{"capybara", "unknown"}, {"fat_tiger", "unknown"}, {"fat_dragon", "unknown"}, {"other", "hi"}, {"CAPYBARA", "hi"}, {"capybara", "HI"}} {
		if _, ok := FindSticker(bad[0], bad[1]); ok {
			t.Fatalf("expected reject for %v", bad)
		}
	}

	p, id := "capybara", "chill"
	hydrated := HydrateChatSticker(&p, &id, "https://s3.custom.test/bucket/")
	if hydrated == nil || hydrated.URL != "https://s3.custom.test/bucket/stickers/capybara/chill.webp" || hydrated.Label.VI != "Thư giãn" {
		t.Fatalf("unexpected hydrated: %+v", hydrated)
	}
	fp, fid := "fat_tiger", "chef_kiss"
	hydratedTiger := HydrateChatSticker(&fp, &fid, "https://s3.custom.test/bucket/")
	if hydratedTiger == nil || hydratedTiger.URL != "https://s3.custom.test/bucket/stickers/fat_tiger/chef_kiss.webp" || hydratedTiger.Label.VI != "Hết nước chấm" || hydratedTiger.Label.EN != "Chef's Kiss" || hydratedTiger.Label.JA != "最高！" {
		t.Fatalf("unexpected hydrated fat_tiger: %+v", hydratedTiger)
	}
	dp, did := "fat_dragon", "fire"
	hydratedDragon := HydrateChatSticker(&dp, &did, "https://s3.custom.test/bucket/")
	if hydratedDragon == nil || hydratedDragon.URL != "https://s3.custom.test/bucket/stickers/fat_dragon/fire.webp" || hydratedDragon.Label.VI != "Khè lửa" || hydratedDragon.Label.EN != "Fire Breath" || hydratedDragon.Label.JA != "ファイア！" {
		t.Fatalf("unexpected hydrated fat_dragon: %+v", hydratedDragon)
	}
	dp2, did2 := "fat_dragon", "heart_eyes"
	hydratedDragon2 := HydrateChatSticker(&dp2, &did2, "https://s3.custom.test/bucket/")
	if hydratedDragon2 == nil || hydratedDragon2.URL != "https://s3.custom.test/bucket/stickers/fat_dragon/heart_eyes.webp" || hydratedDragon2.Label.VI != "Mê chữ ê" || hydratedDragon2.Label.EN != "Obsessed" || hydratedDragon2.Label.JA != "メロメロ" {
		t.Fatalf("unexpected hydrated fat_dragon heart_eyes: %+v", hydratedDragon2)
	}
	if HydrateChatSticker(&p, nil, DefaultStickerBaseURL) != nil {
		t.Fatal("expected nil on missing id")
	}
	if HydrateChatSticker(nil, &id, DefaultStickerBaseURL) != nil {
		t.Fatal("expected nil on missing pack")
	}
}

func TestRateLimiterCooldownAndBurst(t *testing.T) {
	limiter := NewStickerRateLimiter()
	t0 := time.Now()

	if _, ok := limiter.CheckAndRecordAt("u1", "c1", t0); !ok {
		t.Fatal("1st should be allowed")
	}
	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(100*time.Millisecond)); ok || retry != 300 {
		t.Fatalf("at 100ms got (%d, %v), want (300, false)", retry, ok)
	}
	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(399*time.Millisecond)); ok || retry != 1 {
		t.Fatalf("at 399ms got (%d, %v), want (1, false)", retry, ok)
	}
	for idx := 1; idx < StickerBurstMax; idx++ {
		ts := t0.Add(time.Duration(400*idx) * time.Millisecond)
		if retry, ok := limiter.CheckAndRecordAt("u1", "c1", ts); !ok {
			t.Fatalf("sticker #%d blocked with %dms", idx+1, retry)
		}
	}
	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(3000*time.Millisecond)); ok || retry != 7000 {
		t.Fatalf("at 3000ms got (%d, %v), want (7000, false)", retry, ok)
	}
	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(3500*time.Millisecond)); ok || retry != 6500 {
		t.Fatalf("at 3500ms got (%d, %v), want (6500, false)", retry, ok)
	}
	if _, ok := limiter.CheckAndRecordAt("u1", "c2", t0.Add(3500*time.Millisecond)); !ok {
		t.Fatal("different conversation should be independent")
	}
	if _, ok := limiter.CheckAndRecordAt("u2", "c1", t0.Add(3500*time.Millisecond)); !ok {
		t.Fatal("different user should be independent")
	}
	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(9999*time.Millisecond)); ok || retry != 1 {
		t.Fatalf("at 9999ms got (%d, %v), want (1, false)", retry, ok)
	}
	if _, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(10000*time.Millisecond)); !ok {
		t.Fatal("at 10000ms should be allowed")
	}
	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(10399*time.Millisecond)); ok || retry != 1 {
		t.Fatalf("at 10399ms got (%d, %v), want (1, false)", retry, ok)
	}
	if _, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(10400*time.Millisecond)); !ok {
		t.Fatal("at 10400ms should be allowed")
	}
}

func TestStickerRateLimiterDistributedHookAndFallback(t *testing.T) {
	limiter := NewStickerRateLimiter()
	t0 := time.Unix(1_790_000_000, 0).UTC()

	var calls int
	useDistributed := true
	limiter.SetDistributedLimiter(func(userID, conversationID string, now time.Time) (uint64, bool, bool) {
		calls++
		if !useDistributed {
			return 0, true, false
		}
		return 350, false, true
	})

	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0); ok || retry != 350 || calls != 1 {
		t.Fatalf("distributed delegation = (%d, %v, calls=%d), want (350, false, 1)", retry, ok, calls)
	}

	// When distributed hook returns ok=false (fail-open), falls back to local in-memory state.
	useDistributed = false
	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0); !ok || retry != 0 {
		t.Fatalf("fallback #1 = (%d, %v), want (0, true)", retry, ok)
	}
	if retry, ok := limiter.CheckAndRecordAt("u1", "c1", t0.Add(100*time.Millisecond)); ok || retry != 300 {
		t.Fatalf("fallback #2 cooldown = (%d, %v), want (300, false)", retry, ok)
	}
}

func TestGetCachedStickerCatalogCachesBytesAndPrecompressedVariants(t *testing.T) {
	c1 := GetCachedStickerCatalog("")
	c2 := GetCachedStickerCatalog("   ")
	if c1 == nil || c2 == nil || c1 != c2 {
		t.Fatalf("expected identical cached catalog pointer for default base URL")
	}
	if len(c1.Body) == 0 || c1.ETag == "" || len(c1.GzipBody) == 0 || len(c1.BrotliBody) == 0 {
		t.Fatalf("incomplete cached catalog: body=%d etag=%q gz=%d br=%d", len(c1.Body), c1.ETag, len(c1.GzipBody), len(c1.BrotliBody))
	}
	var parsed StickerCatalogResponse
	if err := json.Unmarshal(c1.Body, &parsed); err != nil {
		t.Fatalf("unmarshal cached catalog: %v", err)
	}
	total := 0
	for _, p := range parsed.Packs {
		total += len(p.Stickers)
	}
	if len(parsed.Packs) != 5 || total != 92 {
		t.Fatalf("cached catalog packs=%d stickers=%d, want 5/92", len(parsed.Packs), total)
	}
}
