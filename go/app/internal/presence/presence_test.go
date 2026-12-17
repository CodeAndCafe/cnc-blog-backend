package presence

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestMultiDeviceTransitions(t *testing.T) {
	hub := NewPresenceHub()
	uid := uuid.MustParse("00000000-0000-0000-0000-000000001111")
	t0 := time.Now()

	init := hub.SnapshotAt(uid, t0)
	if init.IsOnline || len(init.OnlineClients) != 0 {
		t.Fatalf("expected initially offline: %+v", init)
	}

	tr1 := hub.HeartbeatAt(uid, "tab-1", ClientWeb, true, t0)
	if !tr1.Changed || tr1.WentOffline || !tr1.Next.IsOnline || !slices.Equal(tr1.Next.OnlineClients, []string{"web"}) {
		t.Fatalf("tr1 = %+v", tr1)
	}

	tr2 := hub.HeartbeatAt(uid, "tab-1", ClientWeb, true, t0.Add(20*time.Second))
	if tr2.Changed || tr2.WentOffline {
		t.Fatalf("refresh should not change: %+v", tr2)
	}

	tr3 := hub.HeartbeatAt(uid, "mob-1", ClientMobile, true, t0.Add(25*time.Second))
	if !tr3.Changed || !slices.Equal(tr3.Next.OnlineClients, []string{"mobile", "web"}) {
		t.Fatalf("tr3 = %+v", tr3)
	}

	tr4 := hub.HeartbeatAt(uid, "tab-1", ClientWeb, false, t0.Add(30*time.Second))
	if !tr4.Changed || tr4.WentOffline || !slices.Equal(tr4.Next.OnlineClients, []string{"mobile"}) {
		t.Fatalf("tr4 = %+v", tr4)
	}

	tr5 := hub.HeartbeatAt(uid, "mob-1", ClientMobile, false, t0.Add(35*time.Second))
	if !tr5.Changed || !tr5.WentOffline || tr5.Next.IsOnline || len(tr5.Next.OnlineClients) != 0 {
		t.Fatalf("tr5 = %+v", tr5)
	}

	tr6 := hub.HeartbeatAt(uid, "mob-1", ClientMobile, false, t0.Add(35*time.Second))
	if tr6.Changed || tr6.WentOffline {
		t.Fatalf("dup off should be noop: %+v", tr6)
	}
}

func TestSweeperExpiresAfter45s(t *testing.T) {
	hub := NewPresenceHub()
	uSingle := uuid.MustParse("00000000-0000-0000-0000-000000002222")
	uDual := uuid.MustParse("00000000-0000-0000-0000-000000003333")
	t0 := time.Now()

	hub.HeartbeatAt(uSingle, "web-a", ClientWeb, true, t0)
	hub.HeartbeatAt(uDual, "web-b", ClientWeb, true, t0)
	hub.HeartbeatAt(uDual, "mob-b", ClientMobile, true, t0.Add(30*time.Second))

	if tr := hub.SweepExpiredAt(t0.Add(PresenceTTL)); len(tr) != 0 {
		t.Fatalf("exact boundary should not expire: %+v", tr)
	}

	tExp := t0.Add(PresenceTTL + time.Second)
	if hub.SnapshotAt(uSingle, tExp).IsOnline {
		t.Fatal("uSingle snapshot should be offline")
	}
	if !slices.Equal(hub.SnapshotAt(uDual, tExp).OnlineClients, []string{"mobile"}) {
		t.Fatal("uDual snapshot should only have mobile")
	}

	transitions := hub.SweepExpiredAt(tExp)
	slices.SortFunc(transitions, func(a, b PresenceTransition) int {
		return bytes.Compare(a.UserID[:], b.UserID[:])
	})
	if len(transitions) != 2 || !transitions[0].WentOffline || transitions[1].WentOffline || !slices.Equal(transitions[1].Next.OnlineClients, []string{"mobile"}) {
		t.Fatalf("unexpected transitions: %+v", transitions)
	}

	if tr := hub.SweepExpiredAt(tExp.Add(time.Second)); len(tr) != 0 {
		t.Fatalf("second sweep should be empty: %+v", tr)
	}

	final := hub.SweepExpiredAt(t0.Add(76 * time.Second))
	if len(final) != 1 || final[0].UserID != uDual || !final[0].WentOffline {
		t.Fatalf("final sweep = %+v", final)
	}
}

func TestRemoveSessionAndValidation(t *testing.T) {
	hub := NewPresenceHub()
	uid := uuid.MustParse("00000000-0000-0000-0000-000000004444")
	t0 := time.Now()
	hub.HeartbeatAt(uid, "sse-tab", ClientWeb, true, t0)

	removed := hub.RemoveSessionAt(uid, "sse-tab", t0.Add(5*time.Second))
	if !removed.Changed || !removed.WentOffline {
		t.Fatalf("removed = %+v", removed)
	}
	noop := hub.RemoveSessionAt(uid, "sse-tab", t0.Add(6*time.Second))
	if noop.Changed || noop.WentOffline {
		t.Fatalf("noop = %+v", noop)
	}

	if c, err := ParsePresenceClient("web"); err != nil || c != ClientWeb {
		t.Fatalf("web = (%v, %v)", c, err)
	}
	if c, err := ParsePresenceClient("mobile"); err != nil || c != ClientMobile {
		t.Fatalf("mobile = (%v, %v)", c, err)
	}
	for _, bad := range []string{"", "   ", "WEB", "Mobile", "desktop", "android", "ios"} {
		if _, err := ParsePresenceClient(bad); err == nil || err.StatusCode() != http.StatusBadRequest {
			t.Errorf("expected 400 for %q, got %v", bad, err)
		}
	}

	if sid, err := ValidateSessionID("  abc-123_XYZ  "); err != nil || sid != "abc-123_XYZ" {
		t.Fatalf("sid = (%q, %v)", sid, err)
	}
	maxValid := strings.Repeat("a", MaxSessionIDChars)
	if sid, err := ValidateSessionID(maxValid); err != nil || sid != maxValid {
		t.Fatalf("maxValid = (%q, %v)", sid, err)
	}
	for _, bad := range []string{"", "   ", "tab\n1", "tab\x001", strings.Repeat("a", MaxSessionIDChars+1)} {
		if _, err := ValidateSessionID(bad); err == nil || err.StatusCode() != http.StatusBadRequest {
			t.Errorf("expected 400 for sessionId %q, got %v", bad, err)
		}
	}
}
