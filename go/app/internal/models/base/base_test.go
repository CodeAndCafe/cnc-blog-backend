package base

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestGenerateUUIDProducesMonotonicV7(t *testing.T) {
	prev := GenerateUUID()
	if prev.Version() != 7 {
		t.Fatalf("expected v7, got %d", prev.Version())
	}
	if prev.Variant() != uuid.RFC4122 {
		t.Fatalf("expected RFC4122 variant, got %v", prev.Variant())
	}
	for i := 0; i < 100; i++ {
		cur := GenerateUUID()
		if cur.Version() != 7 || cur.Variant() != uuid.RFC4122 {
			t.Fatalf("iter %d: expected v7/RFC4122, got v%d/%v", i, cur.Version(), cur.Variant())
		}
		if bytes.Compare(prev[:], cur[:]) >= 0 {
			t.Fatalf("iter %d: expected strict monotonic ordering: prev=%s cur=%s", i, prev, cur)
		}
		prev = cur
	}

	suffix8 := UUIDRandomSuffix(prev, 8)
	suffix6 := UUIDRandomSuffix(prev, 6)
	simple := strings.ReplaceAll(prev.String(), "-", "")
	if len(suffix8) != 8 || suffix8 != simple[len(simple)-8:] {
		t.Fatalf("unexpected 8-char suffix %q for %s", suffix8, prev)
	}
	if len(suffix6) != 6 || suffix6 != simple[len(simple)-6:] {
		t.Fatalf("unexpected 6-char suffix %q for %s", suffix6, prev)
	}
}

func TestParseUUIDID(t *testing.T) {
	v7 := GenerateUUID()
	parsedV7, err := ParseUUIDID(v7.String(), "Blog")
	if err != nil || parsedV7 != v7 {
		t.Fatalf("v7 parse = (%s, %v)", parsedV7, err)
	}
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
