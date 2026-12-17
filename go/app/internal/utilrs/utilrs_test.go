package utilrs

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestPrintsNumbersAsJSDoes(t *testing.T) {
	cases := []struct {
		x  float64
		js string
	}{
		{0.0, "0"},
		{math.Copysign(0, -1), "0"},
		{1.0, "1"},
		{-7.5, "-7.5"},
		{0.1, "0.1"},
		{0.30000000000000004, "0.30000000000000004"},
		{1e21, "1e+21"},
		{123456789012345680000.0, "123456789012345680000"},
		{1e-7, "1e-7"},
		{0.000001, "0.000001"},
		{5e-324, "5e-324"},
		{1.7976931348623157e308, "1.7976931348623157e+308"},
		{2.5e-7, "2.5e-7"},
		{9007199254740993.0, "9007199254740992"},
		{-123456789.0, "-123456789"},
		{1e300, "1e+300"},
		{153596401214599.62, "153596401214599.62"},
		{-25.728225708007812, "-25.728225708007812"},
		{math.NaN(), "NaN"},
		{math.Inf(-1), "-Infinity"},
		{math.Inf(1), "Infinity"},
	}
	for _, tc := range cases {
		if got := NumberToString(tc.x); got != tc.js {
			t.Errorf("NumberToString(%v) = %q, want %q", tc.x, got, tc.js)
		}
	}
}

func TestRoundsAsMathRound(t *testing.T) {
	cases := []struct {
		x  float64
		js float64
	}{
		{2.5, 3.0},
		{-2.5, -2.0},
		{-2.6, -3.0},
		{0.49999999999999994, 0.0},
		{1.5, 2.0},
		{-0.4, math.Copysign(0, -1)},
		{4503599627370495.5, 4503599627370496.0},
		{-7.0, -7.0},
	}
	for _, tc := range cases {
		r := MathRound(tc.x)
		if math.Float64bits(r) != math.Float64bits(tc.js) {
			t.Errorf("MathRound(%v) = %v (bits %x), want %v (bits %x)", tc.x, r, math.Float64bits(r), tc.js, math.Float64bits(tc.js))
		}
	}
}

func TestFormatSlug(t *testing.T) {
	eq := func(in, want string) {
		t.Helper()
		if got := FormatSlugStr(in); got != want {
			t.Errorf("FormatSlugStr(%q) = %q, want %q", in, got, want)
		}
	}
	eq("Đường đến TP Hồ Chí Minh", "duong-den-tp-ho-chi-minh")
	eq("đặng ĐỖ ế ộ ử ữ ợ ệ", "dang-do-e-o-u-u-o-e")
	eq("e\u0302\u0323 o\u0302 u\u031B\u0309", "e-o-u")
	eq(" \u0300 hi", "hi")
	eq("\u20D0 hi", "-hi")
	eq("Ð vs Đ", "-vs-d")
	eq("🎉 hi 🎉", "-hi-")
	eq("!   !", "-")
	eq("---a ! b---", "-a-b-")
	eq("İstanbul ırmak \u212Aelvin \uFB01le", "istanbul-rmak-kelvin-le")
	eq("\uFEFFa\uFEFFb\uFEFF", "a-b")
	eq("\u0085a\u0085b", "ab")
	eq("a\u00A0b\u3000c\u2028d\u000Be", "a-b-c-d-e")

	if _, err := FormatSlug(nil); err == nil || !strings.Contains(err.Error(), "null") {
		t.Errorf("expected null TypeError, got %v", err)
	}
	if _, err := FormatSlug(Undefined()); err == nil || !strings.Contains(err.Error(), "undefined") {
		t.Errorf("expected undefined TypeError, got %v", err)
	}
	lone := map[string]any{"$utf16": []any{65, 0xD800, 66}}
	if got, err := FormatSlug(lone); err != nil || got != "ab" {
		t.Errorf("FormatSlug(lone) = (%q, %v), want (ab, nil)", got, err)
	}
}

func TestValidateEmail(t *testing.T) {
	for _, good := range []string{"user@example.com", "người@việt.vn", "a@...", "a\u0085b@c.com"} {
		if !ValidateEmailStr(good) {
			t.Errorf("expected valid email %q", good)
		}
	}
	for _, bad := range []string{"a\u00A0b@c.com", "a\uFEFFb@c.com", "a@b.com\n", "a@b."} {
		if ValidateEmailStr(bad) {
			t.Errorf("expected invalid email %q", bad)
		}
	}
	if !ValidateEmail([]any{"a@b.c"}) {
		t.Errorf("expected array email [a@b.c] to validate true")
	}
	if ValidateEmail(nil) {
		t.Errorf("expected nil email to validate false")
	}
}

func TestValidatePassword(t *testing.T) {
	for _, good := range []string{"abcdefg1", "ABCDEFG1", "abcdefgA", "abcdefg!", "1234567!", strings.Repeat("a", 19) + "¥"} {
		if !ValidatePasswordStr(good) {
			t.Errorf("expected valid password %q", good)
		}
	}
	for _, bad := range []string{strings.Repeat("a", 20) + "¥", "Abcdef1", "abcdefgh", "Abcd 1234", "abcdefg١", "MậtKhẩu1!", "abcdefg€"} {
		if ValidatePasswordStr(bad) {
			t.Errorf("expected invalid password %q", bad)
		}
	}
	if !ValidatePassword(-12345678) {
		t.Errorf("expected -12345678 to validate true")
	}
	if !ValidatePassword([]any{"abcdefg123456789012345"}) {
		t.Errorf("expected single-element array to validate true")
	}
}

func TestValidateConfirmPassword(t *testing.T) {
	u := func(c uint16) map[string]any { return map[string]any{"$utf16": []uint16{97, c}} }
	if !ValidateConfirmPassword("Ab1!", "Ab1!") {
		t.Error("expected equal strings")
	}
	if ValidateConfirmPassword("e\u0301", "\u00E9") {
		t.Error("expected NFD != NFC")
	}
	if !ValidateConfirmPassword(Undefined(), Undefined()) {
		t.Error("expected undefined === undefined")
	}
	if ValidateConfirmPassword(nil, Undefined()) {
		t.Error("expected null !== undefined")
	}
	if !ValidateConfirmPassword(Number(math.Copysign(0, -1)), 0) {
		t.Error("expected -0 === 0")
	}
	if ValidateConfirmPassword(Number(math.NaN()), Number(math.NaN())) {
		t.Error("expected NaN !== NaN")
	}
	if ValidateConfirmPassword(map[string]any{}, map[string]any{}) {
		t.Error("expected {} !== {}")
	}
	if ValidateConfirmPassword([]any{}, []any{}) {
		t.Error("expected [] !== []")
	}
	if ValidateConfirmPassword(u(0xD800), u(0xD801)) {
		t.Error("expected different lone surrogates !== ")
	}
}

func TestPlainJSONMarkerEscapingAndSortAndISO(t *testing.T) {
	in := map[string]any{"$date": "2026-01-01"}
	encoded, err := ToPlainJSON(in)
	if err != nil {
		t.Fatalf("ToPlainJSON: %v", err)
	}
	if encoded != `{"$object":{"$date":"2026-01-01"}}` {
		t.Fatalf("unexpected encoded: %s", encoded)
	}
	decoded, err := FromPlainJSON[map[string]string](encoded)
	if err != nil || decoded["$date"] != "2026-01-01" {
		t.Fatalf("FromPlainJSON = (%v, %v)", decoded, err)
	}
	undefVal, err := FromPlainJSON[*string](`{"$undefined":true}`)
	if err != nil || undefVal != nil {
		t.Fatalf("FromPlainJSON undefined = (%v, %v)", undefVal, err)
	}
	if _, err := FromJSON[int]("1 2"); err == nil {
		t.Fatal("expected trailing characters error")
	}

	// Sort stability check
	items := []int{5, 2, 9, 1, 3}
	Sort(items, func(a, b int) float64 { return float64(a - b) })
	want := []int{1, 2, 3, 5, 9}
	for i := range want {
		if items[i] != want[i] {
			t.Fatalf("Sort got %v, want %v", items, want)
		}
	}

	// FormatJSISO preserves millisecond zeros
	ts := time.UnixMilli(1764694766000)
	if got := FormatJSISO(ts); got != "2025-12-02T16:59:26.000Z" {
		t.Fatalf("FormatJSISO = %q", got)
	}
	if got := UTF16String([]uint16{65, 66}); got != "AB" {
		t.Fatalf("UTF16String valid = %v", got)
	}
	if got := UTF16String([]uint16{65, 0xD800}); got == nil {
		t.Fatal("UTF16String lone surrogate nil")
	}
}
