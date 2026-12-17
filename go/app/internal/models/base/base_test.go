package base

import (
	"encoding/json"
	"math"
	"net/http"
	"testing"
	"time"
)

func TestGenerateUUIDProducesUniqueV4(t *testing.T) {
	a := GenerateUUID()
	b := GenerateUUID()
	if a.Version() != 4 || b.Version() != 4 {
		t.Fatalf("expected v4, got %d and %d", a.Version(), b.Version())
	}
	if a == b {
		t.Fatal("expected distinct UUIDs")
	}
}

func TestParseUUIDID(t *testing.T) {
	id, err := ParseUUIDID("550e8400-e29b-41d4-a716-446655440000", "Blog")
	if err != nil || id.String() != "550e8400-e29b-41d4-a716-446655440000" {
		t.Fatalf("got (%s, %v)", id, err)
	}
	upper, err := ParseUUIDID("  550E8400-E29B-41D4-A716-4466554400AB ", "Blog")
	if err != nil || upper.String() != "550e8400-e29b-41d4-a716-4466554400ab" {
		t.Fatalf("got (%s, %v)", upper, err)
	}
	for _, invalid := range []string{"1", "650000000000000000000001", "not-a-uuid", ""} {
		_, err := ParseUUIDID(invalid, "Blog")
		if err == nil || err.StatusCode() != http.StatusBadRequest {
			t.Errorf("expected 400 for %q, got %v", invalid, err)
			continue
		}
		if err.Message != "Invalid Blog UUID: "+invalid {
			t.Errorf("unexpected msg %q", err.Message)
		}
	}
}

func TestFormatJSISO(t *testing.T) {
	whole := time.UnixMilli(1764694766000)
	if got := FormatJSISO(whole); got != "2025-12-02T16:59:26.000Z" {
		t.Fatalf("got %q", got)
	}
	ms := time.UnixMilli(1764694766123)
	if got := FormatJSISO(ms); got != "2025-12-02T16:59:26.123Z" {
		t.Fatalf("got %q", got)
	}
}

func TestJSF64ToJSON(t *testing.T) {
	if JSF64ToJSON(math.NaN()) != nil || JSF64ToJSON(math.Inf(1)) != nil || JSF64ToJSON(math.Inf(-1)) != nil {
		t.Fatal("expected nil for NaN/Inf")
	}
	if JSF64ToJSON(math.Copysign(0, -1)) != int64(0) {
		t.Fatalf("expected int64(0) for -0, got %#v", JSF64ToJSON(math.Copysign(0, -1)))
	}
	b1, _ := json.Marshal(JSF64ToJSON(1.0))
	if string(b1) != "1" {
		t.Fatalf("got %s", b1)
	}
	b2, _ := json.Marshal(JSF64ToJSON(1.5))
	if string(b2) != "1.5" {
		t.Fatalf("got %s", b2)
	}
}
