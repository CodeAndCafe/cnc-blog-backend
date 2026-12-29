package cv

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

func sampleUser() *user.UserDoc {
	ts := time.UnixMilli(1764694766000).UTC()
	avatar := "https://example.com/avatars/alex.png"
	provider := "local"
	return &user.UserDoc{
		ID:             uuid.MustParse("00000000-0000-0000-0000-00000000002a"),
		Username:       "alex.rivera",
		Email:          "alex.rivera@example.com",
		FullName:       "Alex Rivera",
		AvatarImageURL: &avatar,
		AuthProvider:   &provider,
		CreatedAt:      ts,
		UpdatedAt:      ts,
	}
}

func TestReservedUsernames(t *testing.T) {
	for _, slug := range []string{
		"login", "CV-STUDIO", "Me", "   ",
		"manifest.webmanifest", "MANIFEST.WEBMANIFEST", "manifest.json", "Manifest.Json",
		"icon.png", "ICON.PNG", "apple-icon.png", "Apple-Icon.Png",
		"opengraph-image", "OPENGRAPH-IMAGE", "twitter-image", "Twitter-Image",
		"messenger", "  MESSENGER  ", "mini-game", "MINI-GAME", "runtime-env.js", "RUNTIME-ENV.JS",
		"brand", "BRAND", "icons", "Icons",
	} {
		if !IsReservedUsername(slug) {
			t.Errorf("expected reserved %q", slug)
		}
	}
	for _, ok := range []string{"alex.rivera", "jane.doe", "maya.chen"} {
		if IsReservedUsername(ok) {
			t.Errorf("expected allowed %q", ok)
		}
	}
}

func TestFilterPublicCVIndexEntries(t *testing.T) {
	if MaxPublicCVIndexEntries != 50000 {
		t.Fatalf("MaxPublicCVIndexEntries = %d", MaxPublicCVIndexEntries)
	}
	ts1 := time.UnixMilli(1764694766000).UTC()
	ts2 := time.UnixMilli(1764694800123).UTC()
	ts3 := time.UnixMilli(1764694900000).UTC()
	candidates := []PublicCVCandidate{
		{"alex.rivera", true, ts3},
		{"private.user", false, ts3},
		{"   ", true, ts3},
		{"", true, ts3},
		{"manifest.webmanifest", true, ts3},
		{"OPENGRAPH-IMAGE", true, ts3},
		{"Messenger", true, ts3},
		{"  runtime-env.js  ", true, ts3},
		{"apple-icon.png", true, ts3},
		{"brand", true, ts3},
		{"ICONS", true, ts3},
		{"  alex.rivera  ", true, ts1},
		{"  maya.chen  ", true, ts2},
		{"sam.taylor", true, ts1},
	}
	got := FilterPublicCVIndexEntries(candidates, 10)
	want := []PublicCVIndexEntry{
		{"alex.rivera", "2025-12-02T17:01:40.000Z"},
		{"maya.chen", "2025-12-02T17:00:00.123Z"},
		{"sam.taylor", "2025-12-02T16:59:26.000Z"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	capped := FilterPublicCVIndexEntries(candidates, 2)
	if len(capped) != 2 || capped[0].Username != "alex.rivera" || capped[1].Username != "maya.chen" {
		t.Fatalf("capped = %+v", capped)
	}
	raw, _ := json.Marshal(want[0])
	if string(raw) != `{"username":"alex.rivera","updatedAt":"2025-12-02T17:01:40.000Z"}` {
		t.Fatalf("entry json = %s", raw)
	}
}

func TestSanitizeURLAndTextOrHTML(t *testing.T) {
	if got := SanitizeURL("https://example.com/cv?tab=1"); got != "https://example.com/cv?tab=1" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeURL("HTTP://localhost:3001/images/1.png"); got != "HTTP://localhost:3001/images/1.png" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeURL("mailto:hi@example.com"); got != "mailto:hi@example.com" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeURL("tel:+84901234567"); got != "tel:+84901234567" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeURL("/images/avatar.png"); got != "/images/avatar.png" {
		t.Fatalf("got %q", got)
	}
	for _, bad := range []string{
		"//evil.example/xss", `/\evil.example/xss`,
		"data:image/svg+xml,<svg onload=alert(1)>", "data:text/html,<script>alert(1)</script>",
		"javascript:alert(1)", "java\tscript:alert(1)", "vbscript:msgbox(1)",
		"ftp://files.example.com/a.pdf", "https://example.com/\nheader",
	} {
		if got := SanitizeURL(bad); got != "" {
			t.Errorf("expected reject %q, got %q", bad, got)
		}
	}

	if got := SanitizeTextOrHTML("<img src=x onerror=alert(1)>", 10000); strings.Contains(strings.ToLower(got), "onerror=") || !strings.Contains(got, "<img src=x>") {
		t.Fatalf("img onerror = %q", got)
	}
	if got := SanitizeTextOrHTML("<svg/onload=alert(1)>", 10000); strings.Contains(strings.ToLower(got), "<svg") || strings.Contains(strings.ToLower(got), "onload=") {
		t.Fatalf("svg slash = %q", got)
	}
	nested := SanitizeTextOrHTML("<scr<iframe></iframe>ipt>alert(1)</scr<iframe></iframe>ipt>", 10000)
	if strings.Contains(strings.ToLower(nested), "<script") || strings.Contains(strings.ToLower(nested), "alert(1)") {
		t.Fatalf("nested = %q", nested)
	}
	dataSVG := SanitizeTextOrHTML(`<a href="data:image/svg+xml,<svg onload=alert(1)>">click</a>`, 10000)
	if strings.Contains(strings.ToLower(dataSVG), "data:image/svg+xml") || strings.Contains(strings.ToLower(dataSVG), "<svg") || strings.Contains(strings.ToLower(dataSVG), "onload=") {
		t.Fatalf("dataSVG = %q", dataSVG)
	}

	payload := `<p title="Tiếng Việt İ 🚀" class="lead" onerror="alert(1)">Xin chào İ! Focus on=something</p>` +
		`<style>body { display: none; }</STYLE >` +
		`<svg onload="evil()"><circle r="5"/></svg>` +
		`<math><mtext>formula</mtext></math>` +
		`<form action="/submit"><input/></form>` +
		`<meta http-equiv="refresh" content="0;url=javascript:alert(1)">` +
		`<link rel="stylesheet" href="https://evil.example/a.css">` +
		`<base href="https://evil.example/">` +
		`<script>alert(2)</script   >` +
		`<img src="https://example.com/a.png" ONCLICK='steal()' onmouseover=bad() alt="Ảnh">` +
		`<img/onload=alert(3)>` +
		`<a href="j&#x61;vascript:alert(4)" data-action="/submit">go</a>` +
		"JaVa\t\nScRiPt :alert(5) javascript&colon;alert(6)"
	clean := SanitizeTextOrHTML(payload, 10000)
	lower := strings.ToLower(clean)
	for _, keep := range []string{"Xin chào İ! Focus on=something", `title="Tiếng Việt İ 🚀"`, `alt="Ảnh"`, `data-action="/submit"`} {
		if !strings.Contains(clean, keep) {
			t.Errorf("missing preserved %q in %q", keep, clean)
		}
	}
	for _, bad := range []string{"<script", "</script", "<style", "<svg", "<math", "<form", "<meta", "<link", "<base", "onerror=", "onclick=", "onmouseover=", "onload=", "javascript:", "javascript&colon;"} {
		if strings.Contains(lower, bad) {
			t.Errorf("forbidden %q left in %q", bad, clean)
		}
	}
}

func TestSanitizeAndValidateCVAndThemeSync(t *testing.T) {
	u := sampleUser()
	profile := DefaultCVForUser(u)
	if !strings.Contains(profile.Bio, "\u2014") {
		t.Fatalf("expected verbatim Rust starter CV bio em-dash for replay parity: %s", profile.Bio)
	}
	defaultBytes, err := json.Marshal(profile)
	if err != nil {
		t.Fatalf("json.Marshal(DefaultCVForUser): %v", err)
	}
	wantSkillsData := `"data":{"displayMode":"tags","groups":[{"id":"sg-1","category":"Core Stack","items":[{"name":"TypeScript","level":90},{"name":"Rust","level":85},{"name":"System Design","level":80}]}]}`
	if !strings.Contains(string(defaultBytes), wantSkillsData) {
		t.Fatalf("starter-skills JSON key order mismatch:\ngot:  %s\nwant substring: %s", string(defaultBytes), wantSkillsData)
	}
	profile.Theme.Layout = "  APPLE  "
	profile.Theme.CoverStyle = " Apple_Mesh "
	profile.Theme.AccentColor = "#0071E3"
	profile.Theme.ThemePreset = "  TOKYO-NIGHT  "
	profile.Theme.AccentMode = " CUSTOM "
	profile.Theme.VisitorPolarity = " DARK "
	profile.Website = "javascript:alert(1)"
	profile.Blocks = append(profile.Blocks, CVBlock{
		ID:           "xss-test",
		BlockType:    "apple_bento",
		Title:        "Custom",
		Visible:      true,
		Span:         "half",
		StyleVariant: "accent",
		Data: map[string]any{
			"html":    `<p>Hello</p><script>alert('xss')</script>`,
			"linkUrl": "javascript:alert(2)",
		},
	})
	clean, appErr := SanitizeAndValidateCV(profile, u)
	if appErr != nil {
		t.Fatalf("unexpected err: %v", appErr)
	}
	if clean.Theme.Layout != "apple" || clean.Theme.CoverStyle != "apple_mesh" ||
		clean.Theme.AccentColor != "#0071e3" || clean.Theme.ThemePreset != "tokyo-night" ||
		clean.Theme.AccentMode != "custom" || clean.Theme.VisitorPolarity != "dark" ||
		clean.Website != "" {
		t.Fatalf("clean theme/website = %+v %q", clean.Theme, clean.Website)
	}
	lastData := clean.Blocks[len(clean.Blocks)-1].Data.(map[string]any)
	if lastData["linkUrl"] != "" || strings.Contains(lastData["html"].(string), "<script") {
		t.Fatalf("lastData = %+v", lastData)
	}
	if clean.Blocks[len(clean.Blocks)-1].BlockType != "apple_bento" {
		t.Fatalf("block type not preserved")
	}

	// All 15 theme presets normalize cleanly.
	if len(ValidCVThemePresets) != 15 {
		t.Fatalf("len(ValidCVThemePresets) = %d", len(ValidCVThemePresets))
	}
	for _, preset := range ValidCVThemePresets {
		p := DefaultCVForUser(u)
		p.Theme.ThemePreset = " " + strings.ToUpper(preset) + " "
		c, err := SanitizeAndValidateCV(p, u)
		if err != nil || c.Theme.ThemePreset != preset {
			t.Fatalf("preset %s -> (%q, %v)", preset, c.Theme.ThemePreset, err)
		}
	}

	// Unknown/injected theme fields fall back.
	bad := DefaultCVForUser(u)
	bad.Theme.ThemePreset = "<script>"
	bad.Theme.AccentMode = "javascript:alert(1)"
	bad.Theme.VisitorPolarity = "sepia"
	bad.Theme.AccentColor = "red"
	cb, _ := SanitizeAndValidateCV(bad, u)
	if cb.Theme.ThemePreset != "sync" || cb.Theme.AccentMode != "preset" || cb.Theme.VisitorPolarity != "auto" || cb.Theme.AccentColor != "#6941c6" {
		t.Fatalf("fallback = %+v", cb.Theme)
	}

	// Exceeding MaxCVBlocks rejected with 400.
	tooMany := DefaultCVForUser(u)
	tooMany.Blocks = make([]CVBlock, MaxCVBlocks+1)
	for i := range tooMany.Blocks {
		tooMany.Blocks[i] = CVBlock{ID: fmt.Sprintf("b-%d", i), BlockType: "rich_canvas"}
	}
	if _, err := SanitizeAndValidateCV(tooMany, u); err == nil || err.StatusCode() != 400 {
		t.Fatalf("expected 400 for too many blocks, got %v", err)
	}

	// Legacy CVTheme & CVProfile JSON defaults.
	legacyJSON := `{"layout":"apple","accentColor":"#0071e3","coverStyle":"apple_mesh","coverImageUrl":"https://cdn.example.com/c.png","showPosts":false,"compactMode":true}`
	var decodedTheme CVTheme
	if err := json.Unmarshal([]byte(legacyJSON), &decodedTheme); err != nil {
		t.Fatal(err)
	}
	if decodedTheme.ThemePreset != "sync" || decodedTheme.AccentMode != "preset" || decodedTheme.VisitorPolarity != "auto" || decodedTheme.ShowPosts {
		t.Fatalf("legacy theme = %+v", decodedTheme)
	}

	rawCV, _ := json.Marshal(clean)
	var roundTrip CVProfile
	if err := json.Unmarshal(rawCV, &roundTrip); err != nil || !reflect.DeepEqual(roundTrip, clean) {
		t.Fatalf("roundtrip mismatch: err=%v", err)
	}
}
