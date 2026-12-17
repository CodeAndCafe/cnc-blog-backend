package slug

import (
	"strings"
	"testing"
)

func strPtr(s string) *string { return &s }

func TestPostSlugsVietnameseAndUnicode(t *testing.T) {
	cases := [][2]string{
		{"Học Lập Trình Rust Cơ Bản", "hoc-lap-trinh-rust-co-ban"},
		{"Bài Viết Đọc Ghi MongoDB", "bai-viet-doc-ghi-mongodb"},
		{"Café & Rust 🚀 " + "\u2014" + " 100% Fast!", "cafe-rust-100-fast"},
		{"hello_world_test", "hello_world_test"},
		{"Rust & Node.js: 100$ / 500₫", "rust-node-js-100usd-500vnd"},
		{"Câu hỏi về Ửng hộ", "cau-h-i-ve-ng-ho"},
		{"Ä Ö Ü ß", "ae-oe-ue-ss"},
	}
	for _, tc := range cases {
		if got := GeneratePostSlug(tc[0]); got != tc[1] {
			t.Errorf("GeneratePostSlug(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestPostSlugsInternationalScripts(t *testing.T) {
	cases := [][2]string{
		{"Привет мир", "privet-mir"},
		{"Polski żółć łódź", "polski-zolc-lodz"},
		{"Český článek", "cesky-clanek"},
		{"Slovenský článok ľĺŕ", "slovensky-clanok-llr"},
		{"Ελληνικά Ωmega βήτα", "ellinika-wmega-vita"},
		{"Latviešu āēģīķļņū", "latviesu-aegiklnu"},
		{"Македонски ЌЉЊ ќљњ", "makedonski-kjljnj-kjljnj"},
		{"Українська ЄІЇҐ єіїґ", "ukrayinska-yeiyig-yeiyig"},
		{"Српски ђјћџ ЂЈЋЏ", "srpski-djjcdz-djjcdz"},
		{"مرحبا بالعالم ٢٠٢٦", "mrhba-balaalm-2026"},
		{"ދިވެހި", "dhivehi"},
		{"မြန်မာ ၁၂၃", "myanma-123"},
	}
	for _, tc := range cases {
		if got := GeneratePostSlug(tc[0]); got != tc[1] {
			t.Errorf("GeneratePostSlug(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestBlogSlugsEnglishSymbolsAndMultiField(t *testing.T) {
	if got := GenerateBlogSlug("New Rust Blog", strPtr("Migrating Express to Axum")); got != "new-rust-blog-migrating-express-to-axum" {
		t.Fatalf("got %q", got)
	}
	if got := GenerateBlogSlug("Rust & Go", strPtr("100$ guide")); got != "rust-and-go-100usd-guide" {
		t.Fatalf("got %q", got)
	}
	if got := GenerateBlogSlug("Rust", nil); got != "rust" {
		t.Fatalf("got %q", got)
	}
	if got := GenerateBlogSlug("Symbols", strPtr("♥ ∞ ™ © ®")); got != "symbols-love-infinity-tm-c-r" {
		t.Fatalf("got %q", got)
	}
}

func TestSpeakingURLTruncation(t *testing.T) {
	if got := len(GeneratePostSlug(strings.Repeat("a", 130))); got != 119 {
		t.Fatalf("no_sep len = %d, want 119", got)
	}
	words := strings.TrimSpace(strings.Repeat("word ", 30))
	s := GeneratePostSlug(words)
	if len(s) != 119 || strings.HasSuffix(s, "-") {
		t.Fatalf("words slug len=%d %q", len(s), s)
	}
	longTail := "abc-def-ghi-" + strings.Repeat("z", 115)
	if got := GeneratePostSlug(longTail); got != "abc-def-ghi" {
		t.Fatalf("longTail = %q", got)
	}
}
