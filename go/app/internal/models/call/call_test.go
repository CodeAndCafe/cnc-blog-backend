package call

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
)

var (
	_ base.DBTX  = (*pgxpool.Pool)(nil)
	_ TxBeginner = (*pgxpool.Pool)(nil)
	_ TxBeginner = (*pgxpool.Conn)(nil)
	_ TxBeginner = (*pgx.Conn)(nil)
	_ TxBeginner = (pgx.Tx)(nil)
)

func strPtr(s string) *string { return &s }

func timePtr(t time.Time) *time.Time { return &t }

func uuidFromU128(hi, lo uint64) uuid.UUID {
	var u uuid.UUID
	binary.BigEndian.PutUint64(u[0:8], hi)
	binary.BigEndian.PutUint64(u[8:16], lo)
	return u
}

func uuidFromLow(lo uint64) uuid.UUID {
	return uuidFromU128(0, lo)
}

func sampleCallDoc(callType, status string, answeredAt, endedAt *time.Time, endReason *string) ChatCallDoc {
	baseTime := time.UnixMilli(1_764_694_766_000).UTC()
	id := uuidFromU128(0x550e_8400_e29b_41d4, 0xa716_4466_5544_00aa)
	return ChatCallDoc{
		ID:             id,
		ConversationID: uuidFromLow(10),
		RoomName:       RoomNameForCall(id),
		CallType:       callType,
		Status:         status,
		InitiatorID:    uuidFromLow(1),
		StartedAt:      baseTime,
		AnsweredAt:     answeredAt,
		EndedAt:        endedAt,
		EndReason:      endReason,
	}
}

func assertOutcome(t *testing.T, label, gotStatus, gotReason string, gotOK bool, wantStatus, wantReason string, wantOK bool) {
	t.Helper()
	if gotStatus != wantStatus || gotReason != wantReason || gotOK != wantOK {
		t.Fatalf("%s: got (%q, %q, %v), want (%q, %q, %v)", label, gotStatus, gotReason, gotOK, wantStatus, wantReason, wantOK)
	}
}

func TestParseCallTypeDefaultsToAudioAndRejectsInvalid(t *testing.T) {
	if got, err := ParseCallType(nil); err != nil || got != "audio" {
		t.Fatalf("nil: got (%q, %v), want ('audio', nil)", got, err)
	}
	if got, err := ParseCallType(strPtr("audio")); err != nil || got != "audio" {
		t.Fatalf("audio: got (%q, %v), want ('audio', nil)", got, err)
	}
	if got, err := ParseCallType(strPtr(" video ")); err != nil || got != "video" {
		t.Fatalf("video: got (%q, %v), want ('video', nil)", got, err)
	}

	for _, invalid := range []string{"", "screen", "AUDIO", "voice"} {
		v := invalid
		_, err := ParseCallType(&v)
		if err == nil {
			t.Fatalf("expected 400 for %q", invalid)
		}
		if err.StatusCode() != http.StatusBadRequest {
			t.Fatalf("got status %d for %q, want 400", err.StatusCode(), invalid)
		}
	}
}

func TestCallStateMachineDecisionsMatchContract(t *testing.T) {
	init := uuidFromLow(1)
	peer := uuidFromLow(2)

	// Live status checks.
	if !IsLiveCallStatus("ringing") || !IsLiveCallStatus("active") {
		t.Fatalf("expected ringing/active to be live")
	}
	for _, term := range []string{"ended", "missed", "declined", ""} {
		if IsLiveCallStatus(term) {
			t.Fatalf("expected %q not to be live", term)
		}
	}

	// Promotion: ringing -> active when non-initiator joins or >=2 joined.
	if ShouldPromoteToActive("ringing", init, init, 1) {
		t.Fatalf("initiator alone must not promote ringing call")
	}
	if !ShouldPromoteToActive("ringing", init, peer, 1) {
		t.Fatalf("peer joining must promote ringing call")
	}
	if !ShouldPromoteToActive("ringing", init, init, 2) {
		t.Fatalf("joined_count >= 2 must promote ringing call")
	}
	if ShouldPromoteToActive("active", init, peer, 2) {
		t.Fatalf("active call must not re-promote")
	}

	// Decline: direct while ringing -> declined; active stays live.
	s, r, ok := DecideDeclineOutcome("ringing", "direct", 0, 1)
	assertOutcome(t, "decline direct ringing", s, r, ok, "declined", "declined", true)
	s, r, ok = DecideDeclineOutcome("active", "direct", 0, 1)
	assertOutcome(t, "decline direct active", s, r, ok, "", "", false)

	// Decline: group while ringing stays live while other invitees remain; declines when none remain.
	s, r, ok = DecideDeclineOutcome("ringing", "group", 1, 1)
	assertOutcome(t, "decline group invited=1", s, r, ok, "", "", false)
	s, r, ok = DecideDeclineOutcome("ringing", "group", 0, 2)
	assertOutcome(t, "decline group joined=2", s, r, ok, "", "", false)
	s, r, ok = DecideDeclineOutcome("ringing", "group", 0, 1)
	assertOutcome(t, "decline group none left", s, r, ok, "declined", "declined", true)

	// Leave: initiator cancels ringing call -> missed/cancelled.
	s, r, ok = DecideLeaveOutcome("ringing", false, "direct", init, init, 0)
	assertOutcome(t, "leave direct ringing init", s, r, ok, "missed", "cancelled", true)
	s, r, ok = DecideLeaveOutcome("ringing", false, "group", init, init, 0)
	assertOutcome(t, "leave group ringing init", s, r, ok, "missed", "cancelled", true)

	// Leave: direct active with <= 1 remaining -> ended/completed.
	s, r, ok = DecideLeaveOutcome("active", true, "direct", init, peer, 1)
	assertOutcome(t, "leave direct active peer", s, r, ok, "ended", "completed", true)
	s, r, ok = DecideLeaveOutcome("active", true, "direct", init, init, 1)
	assertOutcome(t, "leave direct active init", s, r, ok, "ended", "completed", true)

	// Leave: group stays live while >= 1 joined; ends when 0 joined.
	s, r, ok = DecideLeaveOutcome("active", true, "group", init, peer, 2)
	assertOutcome(t, "leave group active 2", s, r, ok, "", "", false)
	s, r, ok = DecideLeaveOutcome("active", true, "group", init, peer, 1)
	assertOutcome(t, "leave group active 1", s, r, ok, "", "", false)
	s, r, ok = DecideLeaveOutcome("active", true, "group", init, init, 0)
	assertOutcome(t, "leave group active 0", s, r, ok, "ended", "completed", true)
	s, r, ok = DecideLeaveOutcome("ringing", false, "group", init, peer, 0)
	assertOutcome(t, "leave group ringing 0", s, r, ok, "missed", "cancelled", true)

	// Explicit end authorization & outcomes.
	if !CanEndCall("direct", init, peer, "member") {
		t.Fatalf("direct peer should be able to end call")
	}
	if !CanEndCall("group", init, init, "member") {
		t.Fatalf("group initiator should be able to end call")
	}
	if !CanEndCall("group", init, peer, "admin") {
		t.Fatalf("group admin should be able to end call")
	}
	if CanEndCall("group", init, peer, "member") {
		t.Fatalf("group member must not end call")
	}
	es, er := DecideEndOutcome("active", true)
	if es != "ended" || er != "completed" {
		t.Fatalf("end active: got (%q, %q)", es, er)
	}
	es, er = DecideEndOutcome("ringing", false)
	if es != "missed" || er != "cancelled" {
		t.Fatalf("end ringing: got (%q, %q)", es, er)
	}
}

func TestExplicitLeaveVsWebhookParticipantLeftResilienceContract(t *testing.T) {
	init := uuidFromLow(1)
	peer := uuidFromLow(2)

	// 1. Explicit POST /leave on 1-1 active call finalizes immediately ("ended").
	s, r, ok := DecideLeaveOutcomeForSource(CallLeaveExplicit, "active", true, "direct", init, peer, 1)
	assertOutcome(t, "explicit direct peer 1", s, r, ok, "ended", "completed", true)
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveExplicit, "active", true, "direct", init, init, 1)
	assertOutcome(t, "explicit direct init 1", s, r, ok, "ended", "completed", true)
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveExplicit, "active", true, "direct", init, init, 0)
	assertOutcome(t, "explicit direct init 0", s, r, ok, "ended", "completed", true)
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveExplicit, "ringing", false, "direct", init, init, 0)
	assertOutcome(t, "explicit direct ringing init", s, r, ok, "missed", "cancelled", true)

	// 2. Webhook participant_left while >= 1 remains joined keeps call live.
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveWebhook, "active", true, "direct", init, peer, 1)
	assertOutcome(t, "webhook direct peer 1", s, r, ok, "", "", false)
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveWebhook, "active", true, "direct", init, init, 1)
	assertOutcome(t, "webhook direct init 1", s, r, ok, "", "", false)
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveWebhook, "active", true, "group", init, peer, 2)
	assertOutcome(t, "webhook group peer 2", s, r, ok, "", "", false)
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveWebhook, "active", true, "group", init, peer, 1)
	assertOutcome(t, "webhook group peer 1", s, r, ok, "", "", false)

	// 3. Webhook participant_left when remaining_joined == 0 on active call finalizes cleanly.
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveWebhook, "active", true, "direct", init, peer, 0)
	assertOutcome(t, "webhook direct 0", s, r, ok, "ended", "completed", true)
	s, r, ok = DecideLeaveOutcomeForSource(CallLeaveWebhook, "active", true, "group", init, init, 0)
	assertOutcome(t, "webhook group 0", s, r, ok, "ended", "completed", true)

	// 4. Webhook participant_left during ringing NEVER prematurely kills the call.
	for _, convKind := range []string{"direct", "group"} {
		for _, leaving := range []uuid.UUID{init, peer} {
			for _, remaining := range []int{0, 1, 2} {
				s, r, ok = DecideLeaveOutcomeForSource(CallLeaveWebhook, "ringing", false, convKind, init, leaving, remaining)
				assertOutcome(t, "webhook ringing "+convKind, s, r, ok, "", "", false)
			}
		}
	}

	// Terminal statuses never produce a new finalization decision.
	for _, terminal := range []string{"ended", "missed", "declined"} {
		s, r, ok = DecideWebhookLeaveOutcome(terminal, 0)
		assertOutcome(t, "webhook terminal "+terminal, s, r, ok, "", "", false)
	}
}

func TestReaperGuardsAndRejoinPromotionPreventRaceConditions(t *testing.T) {
	init := uuidFromLow(1)
	peer := uuidFromLow(2)

	if !ShouldReapRingingCall("ringing") {
		t.Fatalf("expected ringing call reapable")
	}
	for _, st := range []string{"active", "ended", "missed", "declined"} {
		if ShouldReapRingingCall(st) {
			t.Fatalf("expected %q not reapable as ringing", st)
		}
	}

	if !ShouldReapEmptyActiveCall("active", 0) {
		t.Fatalf("expected empty active call reapable")
	}
	if ShouldReapEmptyActiveCall("active", 1) ||
		ShouldReapEmptyActiveCall("active", 2) ||
		ShouldReapEmptyActiveCall("ringing", 0) ||
		ShouldReapEmptyActiveCall("ended", 0) {
		t.Fatalf("unexpected empty-active reap guard result")
	}

	if ShouldPromoteToActive("ringing", init, init, 1) {
		t.Fatalf("initiator reconnecting must not promote")
	}
	if !ShouldPromoteToActive("ringing", init, peer, 1) {
		t.Fatalf("peer answering must promote")
	}
	if ShouldPromoteToActive("active", init, peer, 2) {
		t.Fatalf("active must not promote again")
	}
}

func TestFormatCallSummaryMessagesHaveNoDashesAndExactVietnameseCopy(t *testing.T) {
	t0 := time.Unix(1_764_694_766, 0).UTC()
	t1 := time.Unix(1_764_694_766+135, 0).UTC()
	tHour := time.Unix(1_764_694_766+3665, 0).UTC()

	videoEnded := sampleCallDoc("video", "ended", timePtr(t0), timePtr(t1), strPtr("completed"))
	audioEnded := sampleCallDoc("audio", "ended", timePtr(t0), timePtr(tHour), strPtr("completed"))
	videoDeclined := sampleCallDoc("video", "declined", nil, timePtr(t1), strPtr("declined"))
	audioDeclined := sampleCallDoc("audio", "declined", nil, timePtr(t1), strPtr("declined"))
	videoMissed := sampleCallDoc("video", "missed", nil, timePtr(t1), strPtr("timeout"))
	audioMissed := sampleCallDoc("audio", "missed", nil, timePtr(t1), strPtr("cancelled"))

	cases := [][2]string{
		{FormatCallSummaryMessage(&videoEnded), "📹 Cuộc gọi video · 02:15"},
		{FormatCallSummaryMessage(&audioEnded), "📞 Cuộc gọi thoại · 01:01:05"},
		{FormatCallSummaryMessage(&videoDeclined), "📹 Cuộc gọi video bị từ chối"},
		{FormatCallSummaryMessage(&audioDeclined), "📞 Cuộc gọi thoại bị từ chối"},
		{FormatCallSummaryMessage(&videoMissed), "📹 Cuộc gọi video nhỡ"},
		{FormatCallSummaryMessage(&audioMissed), "📞 Cuộc gọi thoại nhỡ"},
	}
	for _, tc := range cases {
		if tc[0] != tc[1] {
			t.Fatalf("got %q, want %q", tc[0], tc[1])
		}
		if strings.ContainsRune(tc[0], '\u2014') {
			t.Fatalf("em-dash forbidden: %q", tc[0])
		}
		if strings.ContainsRune(tc[0], '\u2013') {
			t.Fatalf("en-dash forbidden: %q", tc[0])
		}
	}

	// Negative and sub-second durations clamp/truncate properly.
	if got := FormatCallDuration(t1, t0); got != "00:00" {
		t.Fatalf("negative duration: got %q, want 00:00", got)
	}
	if got := FormatCallDuration(t0.Add(500*time.Millisecond), t0.Add(1400*time.Millisecond)); got != "00:00" {
		t.Fatalf("sub-second duration: got %q, want 00:00", got)
	}
}

func TestCallViewJSONTailorsConversationTitleAndOmitsNullOptionalFields(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	uHieu := uuidFromLow(1)
	uMinh := uuidFromLow(2)
	conv := chat.ChatConversationDoc{
		ID:            uuidFromLow(10),
		Kind:          "direct",
		LastMessageAt: dt,
		CreatedAt:     dt,
		UpdatedAt:     dt,
	}
	members := []chat.ChatParticipantJSON{
		{
			ID:            uHieu,
			Username:      "hieulm",
			FullName:      "Hiếu Lương Minh",
			AvatarURL:     "https://example.com/hieu.png",
			Role:          "member",
			OnlineClients: []string{},
		},
		{
			ID:            uMinh,
			Username:      "minhnguyen",
			FullName:      "Minh Nguyễn",
			AvatarURL:     "javascript:alert(1)",
			Role:          "member",
			OnlineClients: []string{},
		},
	}
	participants := []ChatCallParticipantViewJSON{
		{
			UserID:    uHieu,
			Username:  "hieulm",
			FullName:  "Hiếu Lương Minh",
			AvatarURL: "https://example.com/hieu.png",
			State:     "joined",
			JoinedAt:  strPtr(base.FormatJSISO(dt)),
			LeftAt:    nil,
		},
		{
			UserID:    uMinh,
			Username:  "minhnguyen",
			FullName:  "Minh Nguyễn",
			AvatarURL: "",
			State:     "invited",
			JoinedAt:  nil,
			LeftAt:    nil,
		},
	}

	c := sampleCallDoc("video", "ringing", nil, nil, nil)
	if c.RoomName != "cnc-call-"+c.ID.String() {
		t.Fatalf("unexpected room name: %q", c.RoomName)
	}
	viewForHieu := c.ToViewJSON(&conv, uHieu, members, participants, nil)
	viewForMinh := c.ToViewJSON(&conv, uMinh, members, participants, nil)

	if viewForHieu.ConversationTitle != "Minh Nguyễn" {
		t.Fatalf("got %q, want %q", viewForHieu.ConversationTitle, "Minh Nguyễn")
	}
	if viewForMinh.ConversationTitle != "Hiếu Lương Minh" {
		t.Fatalf("got %q, want %q", viewForMinh.ConversationTitle, "Hiếu Lương Minh")
	}
	if viewForHieu.ActiveParticipantCount != 1 {
		t.Fatalf("got active count %d, want 1", viewForHieu.ActiveParticipantCount)
	}

	raw, err := apperr.MarshalJSONNoEscape(&viewForHieu)
	if err != nil {
		t.Fatalf("marshal call view: %v", err)
	}
	var val map[string]any
	if err := json.Unmarshal(raw, &val); err != nil {
		t.Fatalf("unmarshal call view: %v", err)
	}
	if val["conversationKind"] != "direct" ||
		val["conversationTitle"] != "Minh Nguyễn" ||
		val["callType"] != "video" ||
		val["status"] != "ringing" ||
		val["activeParticipantCount"] != float64(1) {
		t.Fatalf("unexpected call view fields: %+v", val)
	}
	if val["initiator"].(map[string]any)["username"] != "hieulm" {
		t.Fatalf("unexpected initiator: %+v", val["initiator"])
	}
	for _, omitted := range []string{"answeredAt", "endedAt", "endReason"} {
		if _, exists := val[omitted]; exists {
			t.Fatalf("expected %s omitted when nil", omitted)
		}
	}
	ps := val["participants"].([]any)
	if _, exists := ps[0].(map[string]any)["leftAt"]; exists {
		t.Fatalf("expected participants[0].leftAt omitted")
	}
	if _, exists := ps[1].(map[string]any)["joinedAt"]; exists {
		t.Fatalf("expected participants[1].joinedAt omitted")
	}

	// Verify exact top-level JSON key order and non-nil empty participants.
	s := string(raw)
	orderedKeys := []string{
		`"id"`, `"conversationId"`, `"conversationKind"`, `"conversationTitle"`,
		`"roomName"`, `"callType"`, `"status"`, `"initiator"`, `"participants"`,
		`"activeParticipantCount"`, `"startedAt"`,
	}
	prev := -1
	for _, k := range orderedKeys {
		idx := strings.Index(s, k)
		if idx <= prev {
			t.Fatalf("key %s out of order in %s", k, s)
		}
		prev = idx
	}

	emptyView := c.ToViewJSON(&conv, uHieu, nil, nil, &chat.ChatUserDirectoryJSON{
		ID:       uHieu,
		Username: "fallback",
		FullName: "A & B",
	})
	emptyRaw, err := apperr.MarshalJSONNoEscape(emptyView)
	if err != nil {
		t.Fatalf("marshal empty view: %v", err)
	}
	if !strings.Contains(string(emptyRaw), `"participants":[]`) || !strings.Contains(string(emptyRaw), `"A & B"`) {
		t.Fatalf("unexpected empty call view json: %s", string(emptyRaw))
	}
}
