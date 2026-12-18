package stickers

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCatalogContainsAllThreePacksAndCanonicalURLs(t *testing.T) {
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
	if len(catalog.Packs) != 3 {
		t.Fatalf("len(packs) = %d, want 3", len(catalog.Packs))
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
	}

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
			if strings.ContainsAny(s.Label.VI, "—–") {
				t.Fatalf("Vietnamese label contains em/en dash: %s", s.Label.VI)
			}
			if len(s.Keywords) == 0 {
				t.Fatalf("empty keywords on %s/%s", exp.id, expID)
			}
		}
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
	for _, bad := range [][2]string{{"capybara", "unknown"}, {"other", "hi"}, {"CAPYBARA", "hi"}, {"capybara", "HI"}} {
		if _, ok := FindSticker(bad[0], bad[1]); ok {
			t.Fatalf("expected reject for %v", bad)
		}
	}

	p, id := "capybara", "chill"
	hydrated := HydrateChatSticker(&p, &id, "https://s3.custom.test/bucket/")
	if hydrated == nil || hydrated.URL != "https://s3.custom.test/bucket/stickers/capybara/chill.webp" || hydrated.Label.VI != "Thư giãn" {
		t.Fatalf("unexpected hydrated: %+v", hydrated)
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
