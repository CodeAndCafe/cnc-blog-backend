package chat

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/presence"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/stickers"
)

// Compile-time assertions that pgx pool, conn, and tx satisfy TxBeginner and base.DBTX.
var (
	_ base.DBTX  = (*pgxpool.Pool)(nil)
	_ base.DBTX  = (*pgxpool.Conn)(nil)
	_ base.DBTX  = (*pgx.Conn)(nil)
	_ base.DBTX  = (pgx.Tx)(nil)
	_ TxBeginner = (*pgxpool.Pool)(nil)
	_ TxBeginner = (*pgxpool.Conn)(nil)
	_ TxBeginner = (*pgx.Conn)(nil)
	_ TxBeginner = (pgx.Tx)(nil)
)

func strPtr(s string) *string { return &s }

func uuidPtr(u uuid.UUID) *uuid.UUID { return &u }

func uuidFromU128(hi, lo uint64) uuid.UUID {
	var u uuid.UUID
	binary.BigEndian.PutUint64(u[0:8], hi)
	binary.BigEndian.PutUint64(u[8:16], lo)
	return u
}

func uuidFromLow(lo uint64) uuid.UUID {
	return uuidFromU128(0, lo)
}

func mustMarshalMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := apperr.MarshalJSONNoEscape(v)
	if err != nil {
		t.Fatalf("marshal json: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("unmarshal json: %v", err)
	}
	return m
}

func assertNoEmOrEnDash(t *testing.T, text string) {
	t.Helper()
	if strings.ContainsRune(text, '\u2014') {
		t.Fatalf("em-dash forbidden in %q", text)
	}
	if strings.ContainsRune(text, '\u2013') {
		t.Fatalf("en-dash forbidden in %q", text)
	}
}

func TestDirectPairKeyIsSymmetricAndCanonical(t *testing.T) {
	a := uuidFromU128(0x0000_0000_0000_4000, 0x8000_0000_0000_0001)
	b := uuidFromU128(0x0000_0000_0000_4000, 0x8000_0000_0000_0009)
	if DirectPairKey(a, b) != DirectPairKey(b, a) {
		t.Fatalf("expected symmetric pair key: %q vs %q", DirectPairKey(a, b), DirectPairKey(b, a))
	}
	want := a.String() + ":" + b.String()
	if got := DirectPairKey(b, a); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestSanitizeGroupTitleStripsControlsCollapsesSpacesAndBoundsLength(t *testing.T) {
	got, appErr := SanitizeGroupTitle("  Cộng đồng\t\nCNC   Tech \x00 ")
	if appErr != nil {
		t.Fatalf("unexpected error: %v", appErr)
	}
	if got != "Cộng đồng CNC Tech" {
		t.Fatalf("got %q, want %q", got, "Cộng đồng CNC Tech")
	}

	long := strings.Repeat("a", 120)
	capped, appErr := SanitizeGroupTitle(long)
	if appErr != nil {
		t.Fatalf("unexpected error for long title: %v", appErr)
	}
	if utf8.RuneCountInString(capped) != MaxGroupTitleChars {
		t.Fatalf("got %d runes, want %d", utf8.RuneCountInString(capped), MaxGroupTitleChars)
	}

	for _, empty := range []string{"", "   \n\t  ", "\x00\x07"} {
		_, err := SanitizeGroupTitle(empty)
		if err == nil {
			t.Fatalf("expected 400 for %q", empty)
		}
		if err.StatusCode() != http.StatusBadRequest {
			t.Fatalf("got status %d for %q, want 400", err.StatusCode(), empty)
		}
	}
}

func TestSanitizeMessageContentPreservesNewlinesAndStripsOtherControls(t *testing.T) {
	cleaned := SanitizeMessageContent("  Xin chào\r\nVec<String>\x00\x07\nDòng 2  ")
	if cleaned != "Xin chào\nVec<String>\nDòng 2" {
		t.Fatalf("got %q, want %q", cleaned, "Xin chào\nVec<String>\nDòng 2")
	}

	long := strings.Repeat("ệ", 4500)
	if got := utf8.RuneCountInString(SanitizeMessageContent(long)); got != MaxChatMessageChars {
		t.Fatalf("got %d runes, want %d", got, MaxChatMessageChars)
	}
}

func TestMakeMessagePreviewHandlesTextAndSharedPostFallback(t *testing.T) {
	if got := MakeMessagePreview("  Chào\n  nhóm!  ", strPtr("Ignored")); got != "Chào nhóm!" {
		t.Fatalf("got %q, want %q", got, "Chào nhóm!")
	}
	if got := MakeMessagePreview("   ", strPtr("Rust Async Deep Dive")); got != "Đã chia sẻ bài viết: Rust Async Deep Dive" {
		t.Fatalf("got %q, want %q", got, "Đã chia sẻ bài viết: Rust Async Deep Dive")
	}
	long := strings.Repeat("x", 200)
	preview := MakeMessagePreview(long, nil)
	if utf8.RuneCountInString(preview) != maxPreviewChars+1 {
		t.Fatalf("got %d runes, want %d", utf8.RuneCountInString(preview), maxPreviewChars+1)
	}
	if !strings.HasSuffix(preview, "…") {
		t.Fatalf("expected trailing ellipsis in %q", preview)
	}
}

func TestDirectConversationViewResolvesPeerUserAndTitleForViewer(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	uHieu := uuidFromLow(1)
	uMinh := uuidFromLow(2)
	members := []ChatParticipantJSON{
		{
			ID:            uHieu,
			Username:      "hieulm",
			FullName:      "Hiếu Lương Minh",
			AvatarURL:     "https://example.com/hieu.png",
			Role:          "member",
			Nickname:      nil,
			IsOnline:      true,
			LastSeenAt:    strPtr("2026-12-16T16:48:00.000Z"),
			OnlineClients: []string{"web"},
		},
		{
			ID:            uMinh,
			Username:      "minhnguyen",
			FullName:      "Minh Nguyễn",
			AvatarURL:     "javascript:alert(1)",
			Role:          "member",
			Nickname:      nil,
			IsOnline:      false,
			LastSeenAt:    nil,
			OnlineClients: []string{},
		},
	}
	conv := ChatConversationDoc{
		ID:                  uuidFromLow(10),
		Kind:                "direct",
		Title:               "",
		AvatarURL:           "",
		LastMessagePreview:  "Xin chào",
		LastMessageSenderID: uuidPtr(uMinh),
		LastMessageAt:       dt,
		CreatedAt:           dt,
		UpdatedAt:           dt,
	}

	viewForHieu := conv.ToViewJSON(uHieu, members, 2)
	if viewForHieu.Title != "Minh Nguyễn" {
		t.Fatalf("got title %q, want %q", viewForHieu.Title, "Minh Nguyễn")
	}
	if viewForHieu.UnreadCount != 2 {
		t.Fatalf("got unreadCount %d, want 2", viewForHieu.UnreadCount)
	}
	if viewForHieu.MemberCount != 2 {
		t.Fatalf("got memberCount %d, want 2", viewForHieu.MemberCount)
	}
	if viewForHieu.PeerUser == nil || viewForHieu.PeerUser.AvatarURL != "" {
		t.Fatalf("expected sanitized empty peer avatarUrl, got %+v", viewForHieu.PeerUser)
	}

	viewForMinh := conv.ToViewJSON(uMinh, members, 0)
	if viewForMinh.Title != "Hiếu Lương Minh" {
		t.Fatalf("got title %q, want %q", viewForMinh.Title, "Hiếu Lương Minh")
	}
	if viewForMinh.PeerUser == nil || viewForMinh.PeerUser.Username != "hieulm" {
		t.Fatalf("expected peer hieulm, got %+v", viewForMinh.PeerUser)
	}
}

func TestMessageViewJSONOmitsSharedPostWhenNoneAndSanitizesURLsWhenPresent(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	plain := ChatMessageDoc{
		ID:                   uuidFromLow(100),
		ConversationID:       uuidFromLow(10),
		SenderID:             uuidFromLow(1),
		SenderUsername:       "hieulm",
		SenderFullName:       "Hiếu Lương Minh",
		SenderAvatarURL:      "//evil.com/a.png",
		Content:              "Hello!",
		SharedPostCategories: []string{},
		CreatedAt:            dt,
	}
	plainVal := mustMarshalMap(t, plain.ToViewJSON())
	if _, exists := plainVal["sharedPost"]; exists {
		t.Fatalf("expected sharedPost omitted when nil")
	}
	if _, exists := plainVal["sticker"]; exists {
		t.Fatalf("expected sticker omitted when nil")
	}
	if _, exists := plainVal["attachments"]; exists {
		t.Fatalf("expected attachments omitted when empty")
	}
	if _, exists := plainVal["reactions"]; exists {
		t.Fatalf("expected reactions omitted when empty")
	}
	sender := plainVal["sender"].(map[string]any)
	if sender["avatarUrl"] != "" {
		t.Fatalf("expected empty avatarUrl, got %v", sender["avatarUrl"])
	}
	if sender["fullName"] != "Hiếu Lương Minh" {
		t.Fatalf("expected fullName, got %v", sender["fullName"])
	}

	shared := plain
	shared.SharedPostID = uuidPtr(uuidFromLow(200))
	shared.SharedPostSlug = strPtr("rust-guide")
	shared.SharedPostTitle = strPtr("Rust Guide")
	shared.SharedPostDescription = strPtr("Deep dive")
	shared.SharedPostImage = strPtr("data:image/svg+xml,<svg/>")
	shared.SharedPostCategories = []string{"Rust"}
	shared.SharedPostAuthorUsername = strPtr("hieulm")
	shared.SharedPostAuthorFullName = strPtr("Hiếu Lương Minh")

	sharedVal := mustMarshalMap(t, shared.ToViewJSON())
	sp := sharedVal["sharedPost"].(map[string]any)
	if sp["slug"] != "rust-guide" {
		t.Fatalf("got slug %v, want rust-guide", sp["slug"])
	}
	if sp["image"] != "" {
		t.Fatalf("expected sanitized empty image, got %v", sp["image"])
	}
	if sp["authorFullName"] != "Hiếu Lương Minh" {
		t.Fatalf("got authorFullName %v", sp["authorFullName"])
	}
}

func TestMessageViewJSONHydratesStickerFromCatalogAndFormatsPreview(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	doc := ChatMessageDoc{
		ID:                   uuidFromLow(101),
		ConversationID:       uuidFromLow(10),
		SenderID:             uuidFromLow(1),
		SenderUsername:       "hieulm",
		SenderFullName:       "Hiếu Lương Minh",
		SenderAvatarURL:      "",
		Content:              "",
		SharedPostCategories: []string{},
		StickerPackID:        strPtr("capybara"),
		StickerID:            strPtr("coffee"),
		CreatedAt:            dt,
	}

	val := mustMarshalMap(t, doc.ToViewJSONWithStickerBase("https://s3.codeandcafe.com/cnc-blog"))
	if val["content"] != "" {
		t.Fatalf("got content %v, want empty", val["content"])
	}
	st := val["sticker"].(map[string]any)
	if st["packId"] != "capybara" || st["id"] != "coffee" {
		t.Fatalf("unexpected sticker id/packId: %+v", st)
	}
	if st["url"] != "https://s3.codeandcafe.com/cnc-blog/stickers/capybara/coffee.webp" {
		t.Fatalf("unexpected sticker url: %v", st["url"])
	}
	label := st["label"].(map[string]any)
	if label["vi"] != "Cà phê code" || label["en"] != "Coffee & Code" || label["ja"] != "コーヒータイム" {
		t.Fatalf("unexpected sticker label: %+v", label)
	}
	if st["width"] != float64(512) || st["height"] != float64(512) {
		t.Fatalf("unexpected sticker dimensions: %vx%v", st["width"], st["height"])
	}

	unknown := doc
	unknown.StickerID = strPtr("does-not-exist")
	unknownVal := mustMarshalMap(t, unknown.ToViewJSON())
	if _, exists := unknownVal["sticker"]; exists {
		t.Fatalf("expected unknown sticker omitted")
	}

	preview := MakeMessagePreviewWithSticker("", nil, strPtr("Cà phê code"))
	if preview != "Nhãn dán: Cà phê code" {
		t.Fatalf("got preview %q, want %q", preview, "Nhãn dán: Cà phê code")
	}
	assertNoEmOrEnDash(t, preview)
}

func TestSanitizeAttachmentFilenameAndClassifyKindEnforceSafety(t *testing.T) {
	if got := SanitizeAttachmentFilename("../../etc/passwd"); got != "passwd" {
		t.Fatalf("got %q, want passwd", got)
	}
	if got := SanitizeAttachmentFilename(`C:\Users\alice\Báo cáo\final\report.pdf`); got != "report.pdf" {
		t.Fatalf("got %q, want report.pdf", got)
	}
	if got := SanitizeAttachmentFilename("bad\"\r\n\x00name.png"); got != "badname.png" {
		t.Fatalf("got %q, want badname.png", got)
	}
	if got := SanitizeAttachmentFilename(".env"); got != "env" {
		t.Fatalf("got %q, want env", got)
	}
	if got := SanitizeAttachmentFilename("..."); got != "attachment" {
		t.Fatalf("got %q, want attachment", got)
	}
	if got := SanitizeAttachmentFilename(""); got != "attachment" {
		t.Fatalf("got %q, want attachment", got)
	}

	longName := strings.Repeat("a", 250) + ".pdf"
	bounded := SanitizeAttachmentFilename(longName)
	if utf8.RuneCountInString(bounded) > maxAttachmentFilenameChars {
		t.Fatalf("expected <= %d runes, got %d", maxAttachmentFilenameChars, utf8.RuneCountInString(bounded))
	}
	if !strings.HasSuffix(bounded, ".pdf") {
		t.Fatalf("expected .pdf suffix in %q", bounded)
	}

	mimeCases := [][2]string{
		{"image/jpeg", "image"},
		{"IMAGE/PNG; charset=binary", "image"},
		{"image/avif", "image"},
		{"image/heic", "image"},
		{"image/heif", "image"},
		{"image/svg+xml", "file"},
		{"video/mp4", "video"},
		{`VIDEO/WEBM; codecs="vp9"`, "video"},
		{"video/quicktime", "video"},
		{"video/ogg", "video"},
		{"video/x-m4v", "video"},
		{"video/3gpp", "video"},
		{"video/x-matroska", "video"},
		{"video/x-msvideo", "file"},
		{"audio/mpeg", "audio"},
		{"audio/wav", "audio"},
		{"application/pdf", "file"},
		{"text/html", "file"},
	}
	for _, tc := range mimeCases {
		if got := ClassifyAttachmentKind(tc[0]); got != tc[1] {
			t.Fatalf("ClassifyAttachmentKind(%q) = %q, want %q", tc[0], got, tc[1])
		}
	}
}

func TestValidateReactionEmojiEnforcesBoundsAndRejectsControlOrWhitespace(t *testing.T) {
	validCases := [][2]string{
		{"  👍  ", "👍"},
		{"❤️", "❤️"},
		{"👨‍👩‍👧‍👦", "👨‍👩‍👧‍👦"},
	}
	for _, tc := range validCases {
		got, err := ValidateReactionEmoji(tc[0])
		if err != nil || got != tc[1] {
			t.Fatalf("ValidateReactionEmoji(%q) = (%q, %v), want (%q, nil)", tc[0], got, err, tc[1])
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"👍 ❤️",
		"👍\n",
		"👍\x00",
		"\x1b[31m",
		"12345678901234567",
		"👍👍👍👍👍👍👍👍👍",
	}
	for _, invalid := range invalidCases {
		_, err := ValidateReactionEmoji(invalid)
		if err == nil {
			t.Fatalf("expected 400 for %q", invalid)
		}
		if err.StatusCode() != http.StatusBadRequest {
			t.Fatalf("got status %d for %q, want 400", err.StatusCode(), invalid)
		}
	}
}

func TestAttachmentMessagePreviewUsesVietnameseWithoutEmOrEnDashes(t *testing.T) {
	img := func(name string) ChatAttachmentInsert {
		return ChatAttachmentInsert{
			ID:             base.GenerateUUID(),
			StorageBackend: "s3",
			StorageBucket:  "cnc-blog",
			StorageKey:     "chat/1/2/a.png",
			FileName:       name,
			MimeType:       "image/png",
			SizeBytes:      128,
			Kind:           "image",
		}
	}
	vid := func(name string) ChatAttachmentInsert {
		a := img(name)
		a.Kind = "video"
		a.MimeType = "video/mp4"
		return a
	}
	pdf := func(name string) ChatAttachmentInsert {
		a := img(name)
		a.Kind = "file"
		a.MimeType = "application/pdf"
		return a
	}

	cases := [][2]string{
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{img("cover.png")}), "Đã gửi hình ảnh: cover.png"},
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{img("a.png"), img("b.png")}), "Đã gửi 2 hình ảnh"},
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{vid("demo.mp4")}), "Đã gửi một video"},
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{vid("clip1.mp4"), vid("clip2.webm")}), "Đã gửi 2 video"},
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{img("a.png"), vid("clip1.mp4")}), "Đã gửi 1 hình ảnh và 1 video"},
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{img("a.png"), img("b.heic"), vid("clip1.mkv")}), "Đã gửi 2 hình ảnh và 1 video"},
		{MakeAttachmentMessagePreview("Xem clip này nhé", []ChatAttachmentInsert{vid("demo.mp4")}), "Xem clip này nhé"},
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{pdf("spec.pdf")}), "Đã gửi tệp: spec.pdf"},
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{img("a.png"), pdf("spec.pdf")}), "Đã gửi 2 tệp"},
		{MakeAttachmentMessagePreview("", []ChatAttachmentInsert{img("a.png"), vid("clip.mp4"), pdf("spec.pdf")}), "Đã gửi 3 tệp"},
		{MakeAttachmentMessagePreview("Xem file này nhé", []ChatAttachmentInsert{pdf("spec.pdf")}), "Xem file này nhé"},
	}
	for _, tc := range cases {
		if tc[0] != tc[1] {
			t.Fatalf("got %q, want %q", tc[0], tc[1])
		}
		assertNoEmOrEnDash(t, tc[0])
	}
}

func TestBuildAndPersonalizeReactionSummariesOrdersByEarliestTimestampThenEmoji(t *testing.T) {
	u1 := uuidFromLow(1)
	u2 := uuidFromLow(2)
	t1 := time.Unix(1_700_000_001, 0).UTC()
	t2 := time.Unix(1_700_000_002, 0).UTC()

	rows := []ReactionRow{
		{UserID: u1, Emoji: "🔥", CreatedAt: t2},
		{UserID: u2, Emoji: "👍", CreatedAt: t1},
		{UserID: u1, Emoji: "👍", CreatedAt: t2},
	}
	forU1 := BuildReactionSummaries(rows, u1)
	if len(forU1) != 2 {
		t.Fatalf("got %d summaries, want 2", len(forU1))
	}
	if forU1[0].Emoji != "👍" || forU1[0].Count != 2 || !forU1[0].ReactedByMe {
		t.Fatalf("unexpected first summary: %+v", forU1[0])
	}
	if forU1[1].Emoji != "🔥" || forU1[1].Count != 1 || !forU1[1].ReactedByMe {
		t.Fatalf("unexpected second summary: %+v", forU1[1])
	}

	forU2 := PersonalizeReactionSummaries(forU1, u2)
	if !forU2[0].ReactedByMe || forU2[1].ReactedByMe {
		t.Fatalf("unexpected personalized summaries for u2: %+v", forU2)
	}
}

func TestSanitizeMemberNicknameTrimsStripsControlsAllowsClearAndEnforces64CharLimit(t *testing.T) {
	if got, err := SanitizeMemberNickname(nil); err != nil || got != "" {
		t.Fatalf("nil: got (%q, %v), want ('', nil)", got, err)
	}
	if got, err := SanitizeMemberNickname(strPtr("")); err != nil || got != "" {
		t.Fatalf("empty: got (%q, %v), want ('', nil)", got, err)
	}
	if got, err := SanitizeMemberNickname(strPtr("   \t\r\n\x00  ")); err != nil || got != "" {
		t.Fatalf("whitespace/controls: got (%q, %v), want ('', nil)", got, err)
	}
	if got, err := SanitizeMemberNickname(strPtr("  Sếp\x00 Hiếu\x07\n  ")); err != nil || got != "Sếp Hiếu" {
		t.Fatalf("got (%q, %v), want ('Sếp Hiếu', nil)", got, err)
	}

	exact64 := strings.Repeat("ệ", MaxMemberNicknameChars)
	if got, err := SanitizeMemberNickname(strPtr("  " + exact64 + "  ")); err != nil || got != exact64 {
		t.Fatalf("exact 64: got (%q, %v)", got, err)
	}

	over65 := strings.Repeat("ệ", MaxMemberNicknameChars+1)
	if _, err := SanitizeMemberNickname(&over65); err == nil || err.StatusCode() != http.StatusBadRequest {
		t.Fatalf("expected 400 for 65-char nickname, got %v", err)
	}
}

func TestGroupConversationAndMessageDTOsSerializeAvatarURLAndMemberNicknames(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	uHieu := uuidFromLow(1)
	uMinh := uuidFromLow(2)
	members := []ChatParticipantJSON{
		{
			ID:            uHieu,
			Username:      "hieulm",
			FullName:      "Hiếu Lương Minh",
			AvatarURL:     "https://s3.codeandcafe.com/cnc-blog/hieu.png",
			Role:          "admin",
			Nickname:      strPtr("Sếp Hiếu"),
			IsOnline:      true,
			LastSeenAt:    strPtr("2026-12-16T16:48:00.000Z"),
			OnlineClients: []string{"mobile", "web"},
		},
		{
			ID:            uMinh,
			Username:      "minhnguyen",
			FullName:      "Minh Nguyễn",
			AvatarURL:     "",
			Role:          "member",
			Nickname:      nil,
			IsOnline:      false,
			LastSeenAt:    nil,
			OnlineClients: []string{},
		},
	}

	groupWithAvatar := ChatConversationDoc{
		ID:                  uuidFromLow(99),
		Kind:                "group",
		Title:               "Cộng đồng CNC Tech",
		AvatarURL:           "https://s3.codeandcafe.com/cnc-blog/blog/images/chat-avatars/99/avatar.webp",
		LastMessagePreview:  "Chào nhóm",
		LastMessageSenderID: uuidPtr(uHieu),
		LastMessageAt:       dt,
		CreatedAt:           dt,
		UpdatedAt:           dt,
	}
	groupJSON := mustMarshalMap(t, groupWithAvatar.ToViewJSON(uHieu, members, 0))
	if groupJSON["avatarUrl"] != "https://s3.codeandcafe.com/cnc-blog/blog/images/chat-avatars/99/avatar.webp" {
		t.Fatalf("unexpected avatarUrl: %v", groupJSON["avatarUrl"])
	}
	jsonMembers := groupJSON["members"].([]any)
	if jsonMembers[0].(map[string]any)["nickname"] != "Sếp Hiếu" {
		t.Fatalf("unexpected member[0].nickname: %v", jsonMembers[0].(map[string]any)["nickname"])
	}
	if val, exists := jsonMembers[1].(map[string]any)["nickname"]; !exists || val != nil {
		t.Fatalf("expected member[1].nickname to be JSON null, got exists=%v val=%v", exists, val)
	}

	groupCleared := groupWithAvatar
	groupCleared.AvatarURL = ""
	clearedJSON := mustMarshalMap(t, groupCleared.ToViewJSON(uHieu, members, 0))
	if val, exists := clearedJSON["avatarUrl"]; !exists || val != nil {
		t.Fatalf("expected cleared avatarUrl to be JSON null, got exists=%v val=%v", exists, val)
	}

	groupUnsafe := groupWithAvatar
	groupUnsafe.AvatarURL = "javascript:alert(1)"
	unsafeJSON := mustMarshalMap(t, groupUnsafe.ToViewJSON(uHieu, members, 0))
	if val, exists := unsafeJSON["avatarUrl"]; !exists || val != nil {
		t.Fatalf("expected unsafe avatarUrl to be JSON null, got exists=%v val=%v", exists, val)
	}

	msg := ChatMessageDoc{
		ID:                   uuidFromLow(100),
		ConversationID:       uuidFromLow(99),
		SenderID:             uHieu,
		SenderUsername:       "hieulm",
		SenderFullName:       "Hiếu Lương Minh",
		SenderAvatarURL:      "https://s3.codeandcafe.com/cnc-blog/hieu.png",
		Content:              "Hello team!",
		SharedPostCategories: []string{},
		CreatedAt:            dt,
	}
	msgWithNick := mustMarshalMap(t, msg.ToViewJSONFull(strPtr("Sếp Hiếu"), []ChatAttachmentViewJSON{}, []ChatReactionSummaryJSON{}, stickers.DefaultStickerBaseURL))
	if msgWithNick["sender"].(map[string]any)["nickname"] != "Sếp Hiếu" {
		t.Fatalf("unexpected sender nickname: %v", msgWithNick["sender"].(map[string]any)["nickname"])
	}

	msgNoNick := mustMarshalMap(t, msg.ToViewJSONFull(strPtr("   "), []ChatAttachmentViewJSON{}, []ChatReactionSummaryJSON{}, stickers.DefaultStickerBaseURL))
	if val, exists := msgNoNick["sender"].(map[string]any)["nickname"]; !exists || val != nil {
		t.Fatalf("expected blank sender nickname to be JSON null, got exists=%v val=%v", exists, val)
	}
}

func TestPresenceFieldsSerializeOnParticipantsPeerUserAndDirectoryDTOs(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	uHieu := uuidFromLow(1)
	uMinh := uuidFromLow(2)
	members := []ChatParticipantJSON{
		{
			ID:            uHieu,
			Username:      "hieulm",
			FullName:      "Hiếu Lương Minh",
			AvatarURL:     "",
			Role:          "member",
			Nickname:      nil,
			IsOnline:      true,
			LastSeenAt:    strPtr("2026-12-16T16:48:00.000Z"),
			OnlineClients: []string{"mobile", "web"},
		},
		{
			ID:            uMinh,
			Username:      "minhnguyen",
			FullName:      "Minh Nguyễn",
			AvatarURL:     "",
			Role:          "member",
			Nickname:      nil,
			IsOnline:      false,
			LastSeenAt:    strPtr("2026-12-16T15:00:00.000Z"),
			OnlineClients: []string{},
		},
	}
	conv := ChatConversationDoc{
		ID:            uuidFromLow(10),
		Kind:          "direct",
		LastMessageAt: dt,
		CreatedAt:     dt,
		UpdatedAt:     dt,
	}

	val := mustMarshalMap(t, conv.ToViewJSON(uMinh, members, 0))
	peer := val["peerUser"].(map[string]any)
	if peer["isOnline"] != true || peer["lastSeenAt"] != "2026-12-16T16:48:00.000Z" {
		t.Fatalf("unexpected peerUser presence: %+v", peer)
	}
	if _, hasNick := peer["nickname"]; hasNick {
		t.Fatalf("peerUser (ChatUserDirectoryJSON) must not emit nickname field")
	}
	peerClients := peer["onlineClients"].([]any)
	if len(peerClients) != 2 || peerClients[0] != "mobile" || peerClients[1] != "web" {
		t.Fatalf("unexpected peerUser.onlineClients: %+v", peerClients)
	}

	m0 := val["members"].([]any)[0].(map[string]any)
	if m0["isOnline"] != true {
		t.Fatalf("expected members[0].isOnline true")
	}
	m1 := val["members"].([]any)[1].(map[string]any)
	if m1["isOnline"] != false || m1["lastSeenAt"] != "2026-12-16T15:00:00.000Z" {
		t.Fatalf("unexpected members[1] presence: %+v", m1)
	}
	m1Clients, ok := m1["onlineClients"].([]any)
	if !ok || len(m1Clients) != 0 {
		t.Fatalf("expected members[1].onlineClients to be [], got %#v", m1["onlineClients"])
	}
}

func TestHydrateHelpersOverlayOnlineStatusClientsAndPreserveOfflineLastSeen(t *testing.T) {
	hub := presence.NewPresenceHub()
	uOnline := uuidFromLow(0x5555)
	uOffline := uuidFromLow(0x6666)
	convID := uuidFromLow(0x7777)

	hub.Heartbeat(uOnline, "m1", presence.ClientMobile, true)
	hub.Heartbeat(uOnline, "w1", presence.ClientWeb, true)

	participants := []ChatParticipantJSON{
		{ID: uOnline, Username: "hieulm", FullName: "Hiếu Lương Minh", Role: "admin"},
		{ID: uOffline, Username: "minhnguyen", FullName: "Minh Nguyễn", Role: "member", LastSeenAt: strPtr("2026-12-16T10:00:00.000Z")},
	}
	HydrateParticipants(hub, participants)
	if !participants[0].IsOnline || !slices.Equal(participants[0].OnlineClients, []string{"mobile", "web"}) || participants[0].LastSeenAt == nil {
		t.Fatalf("unexpected hydrated online participant: %+v", participants[0])
	}
	if participants[1].IsOnline || participants[1].OnlineClients == nil || len(participants[1].OnlineClients) != 0 || derefOrEmpty(participants[1].LastSeenAt) != "2026-12-16T10:00:00.000Z" {
		t.Fatalf("unexpected hydrated offline participant: %+v", participants[1])
	}

	m := map[uuid.UUID][]ChatParticipantJSON{
		convID: {{ID: uOnline, Username: "hieulm", Role: "admin"}},
	}
	HydrateParticipantsMap(hub, m)
	if !m[convID][0].IsOnline || !slices.Equal(m[convID][0].OnlineClients, []string{"mobile", "web"}) {
		t.Fatalf("unexpected hydrated participants map entry: %+v", m[convID][0])
	}

	dir := []ChatUserDirectoryJSON{
		FromUser(&user.UserDoc{ID: uOnline, Username: "hieulm", FullName: "   "}),
	}
	if dir[0].FullName != "hieulm" || dir[0].OnlineClients == nil {
		t.Fatalf("unexpected FromUser result: %+v", dir[0])
	}
	HydrateDirectoryUsers(hub, dir)
	if !dir[0].IsOnline || !slices.Equal(dir[0].OnlineClients, []string{"mobile", "web"}) || dir[0].LastSeenAt == nil {
		t.Fatalf("unexpected hydrated directory user: %+v", dir[0])
	}

	// Nil hub and empty inputs must be safe no-ops.
	HydrateParticipants(nil, participants)
	HydrateParticipantsMap(nil, m)
	HydrateDirectoryUsers(nil, dir)
	HydrateParticipants(hub, nil)
	HydrateParticipantsMap(hub, map[uuid.UUID][]ChatParticipantJSON{})
	HydrateDirectoryUsers(hub, nil)
}

func TestJSONKeyOrderNonNilSlicesAndNoHTMLEscaping(t *testing.T) {
	dt := time.Date(2026, 12, 16, 0, 0, 0, 0, time.UTC)
	convDoc := ChatConversationDoc{
		ID:                 uuidFromLow(1),
		Kind:               "group",
		Title:              "A & B <Tech>",
		LastMessagePreview: "x < y & z > 0",
		LastMessageAt:      dt,
		CreatedAt:          dt,
		UpdatedAt:          dt,
	}
	raw, err := apperr.MarshalJSONNoEscape(convDoc.ToViewJSON(uuidFromLow(9), nil, 0))
	if err != nil {
		t.Fatalf("marshal error: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"members":[]`) {
		t.Fatalf("expected non-nil empty members array, got %s", s)
	}
	if !strings.Contains(s, `"avatarUrl":null`) {
		t.Fatalf("expected avatarUrl:null, got %s", s)
	}
	if !strings.Contains(s, `"A & B <Tech>"`) {
		t.Fatalf("expected unescaped HTML chars, got %s", s)
	}
	orderedKeys := []string{
		`"id"`, `"kind"`, `"title"`, `"avatarUrl"`, `"members"`,
		`"memberCount"`, `"unreadCount"`, `"lastMessagePreview"`,
		`"lastMessageAt"`, `"createdAt"`, `"updatedAt"`,
	}
	prev := -1
	for _, k := range orderedKeys {
		idx := strings.Index(s, k)
		if idx <= prev {
			t.Fatalf("key %s out of order in %s", k, s)
		}
		prev = idx
	}

	dirRaw, err := apperr.MarshalJSONNoEscape(FromUser(&user.UserDoc{ID: uuidFromLow(2), FullName: "Tom & Jerry"}))
	if err != nil {
		t.Fatalf("marshal dir error: %v", err)
	}
	if !strings.Contains(string(dirRaw), `"onlineClients":[]`) || !strings.Contains(string(dirRaw), `"Tom & Jerry"`) {
		t.Fatalf("unexpected dir json: %s", string(dirRaw))
	}

	rxRaw, err := apperr.MarshalJSONNoEscape(PersonalizeReactionSummaries([]ChatReactionSummaryJSON{{Emoji: "👍"}}, uuidFromLow(1))[0])
	if err != nil {
		t.Fatalf("marshal reaction error: %v", err)
	}
	if !strings.Contains(string(rxRaw), `"userIds":[]`) {
		t.Fatalf("unexpected reaction json: %s", string(rxRaw))
	}

	spID := uuidFromLow(3)
	spSlug := "a-b"
	spRaw, err := apperr.MarshalJSONNoEscape((&ChatMessageDoc{
		ID:             uuidFromLow(4),
		ConversationID: uuidFromLow(1),
		SenderID:       uuidFromLow(2),
		SenderUsername: "alice",
		SharedPostID:   &spID,
		SharedPostSlug: &spSlug,
		CreatedAt:      dt,
	}).ToViewJSON())
	if err != nil {
		t.Fatalf("marshal shared post error: %v", err)
	}
	if !strings.Contains(string(spRaw), `"categories":[]`) {
		t.Fatalf("expected non-nil empty categories array, got %s", string(spRaw))
	}
}

func TestReplyPreviewAndMessageViewReplySerialization(t *testing.T) {
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	convID := uuidFromLow(10)
	senderID := uuidFromLow(1)
	replyTargetID := uuidFromLow(500)
	replyMsgID := uuidFromLow(501)
	att1ID := uuidFromLow(601)
	att2ID := uuidFromLow(602)

	// Plain message omits replyToMessageId and replyTo.
	plainDoc := ChatMessageDoc{
		ID:                   replyMsgID,
		ConversationID:       convID,
		SenderID:             senderID,
		SenderUsername:       "hieulm",
		SenderFullName:       "Hiếu Lương Minh",
		Content:              "Plain msg",
		SharedPostCategories: []string{},
		CreatedAt:            dt,
	}
	plainJSON := mustMarshalMap(t, plainDoc.ToViewJSON())
	if _, exists := plainJSON["replyToMessageId"]; exists {
		t.Fatalf("expected replyToMessageId omitted when nil")
	}
	if _, exists := plainJSON["replyTo"]; exists {
		t.Fatalf("expected replyTo omitted when nil")
	}

	// Text + multi-attachment quoted target.
	mediaTarget := ChatMessageDoc{
		ID:                   replyTargetID,
		ConversationID:       convID,
		SenderID:             senderID,
		SenderUsername:       "hieulm",
		SenderFullName:       "Hiếu Lương Minh",
		SenderAvatarURL:      "javascript:alert(1)",
		Content:              "Check this demo",
		SharedPostCategories: []string{},
		CreatedAt:            dt,
	}
	atts := []ChatAttachmentViewJSON{
		{
			ID:          att1ID,
			FileName:    "demo.webm",
			MimeType:    "video/webm",
			SizeBytes:   2048,
			Kind:        "video",
			DownloadURL: fmt.Sprintf("/api/chat/attachments/%s/download", att1ID),
		},
		{
			ID:          att2ID,
			FileName:    "shot.heic",
			MimeType:    "image/heic",
			SizeBytes:   1024,
			Kind:        "image",
			DownloadURL: fmt.Sprintf("/api/chat/attachments/%s/download", att2ID),
		},
	}
	preview := mediaTarget.ToReplyPreviewJSON(strPtr("Sếp Hiếu"), atts, "https://cdn.test/bucket")
	previewMap := mustMarshalMap(t, preview)
	if previewMap["id"] != replyTargetID.String() ||
		previewMap["content"] != "Check this demo" ||
		previewMap["createdAt"] != base.FormatJSISO(dt) ||
		previewMap["attachmentCount"] != float64(2) {
		t.Fatalf("unexpected media reply preview: %+v", previewMap)
	}
	if _, exists := previewMap["sticker"]; exists {
		t.Fatalf("expected sticker omitted on media preview")
	}
	if _, exists := previewMap["sharedPostTitle"]; exists {
		t.Fatalf("expected sharedPostTitle omitted on media preview")
	}
	pSender := previewMap["sender"].(map[string]any)
	if pSender["nickname"] != "Sếp Hiếu" || pSender["avatarUrl"] != "" {
		t.Fatalf("unexpected preview sender: %+v", pSender)
	}
	fa := previewMap["firstAttachment"].(map[string]any)
	if fa["id"] != att1ID.String() || fa["fileName"] != "demo.webm" || fa["mimeType"] != "video/webm" ||
		fa["kind"] != "video" || fa["downloadUrl"] != fmt.Sprintf("/api/chat/attachments/%s/download", att1ID) {
		t.Fatalf("unexpected firstAttachment: %+v", fa)
	}

	// Sticker quoted target.
	stickerTarget := ChatMessageDoc{
		ID:                   uuidFromLow(502),
		ConversationID:       convID,
		SenderID:             senderID,
		SenderUsername:       "hieulm",
		SenderFullName:       "",
		Content:              "",
		SharedPostCategories: []string{},
		StickerPackID:        strPtr("capybara"),
		StickerID:            strPtr("coffee"),
		CreatedAt:            dt,
	}
	stickerPreview := mustMarshalMap(t, stickerTarget.ToReplyPreviewJSON(nil, nil, "https://cdn.test/bucket"))
	if stickerPreview["sender"].(map[string]any)["fullName"] != "hieulm" {
		t.Fatalf("expected username fallback for blank fullName")
	}
	if _, exists := stickerPreview["attachmentCount"]; exists {
		t.Fatalf("expected attachmentCount omitted when 0")
	}
	if _, exists := stickerPreview["firstAttachment"]; exists {
		t.Fatalf("expected firstAttachment omitted when nil")
	}
	if stickerPreview["sticker"].(map[string]any)["url"] != "https://cdn.test/bucket/stickers/capybara/coffee.webp" {
		t.Fatalf("unexpected sticker preview url: %+v", stickerPreview["sticker"])
	}

	// Shared post quoted target.
	postTarget := ChatMessageDoc{
		ID:                   uuidFromLow(503),
		ConversationID:       convID,
		SenderID:             senderID,
		SenderUsername:       "hieulm",
		SenderFullName:       "Hiếu Lương Minh",
		Content:              "",
		SharedPostTitle:      strPtr("  Go Concurrency Patterns  "),
		SharedPostCategories: []string{},
		CreatedAt:            dt,
	}
	postPreview := mustMarshalMap(t, postTarget.ToReplyPreviewJSON(nil, nil, stickers.DefaultStickerBaseURL))
	if postPreview["sharedPostTitle"] != "Go Concurrency Patterns" {
		t.Fatalf("unexpected sharedPostTitle: %v", postPreview["sharedPostTitle"])
	}

	// Message with replyToMessageId and replyTo deep-clones nested pointers.
	replyDoc := plainDoc
	replyDoc.ReplyToMessageID = uuidPtr(replyTargetID)
	view := replyDoc.ToViewJSONWithReply(strPtr("Member"), nil, nil, &preview, "https://cdn.test/bucket")
	preview.FirstAttachment.FileName = "mutated.bin"
	if view.ReplyTo == nil || view.ReplyTo.FirstAttachment == nil || view.ReplyTo.FirstAttachment.FileName != "demo.webm" {
		t.Fatalf("expected deep-cloned replyTo, got %+v", view.ReplyTo)
	}
	viewMap := mustMarshalMap(t, view)
	if viewMap["replyToMessageId"] != replyTargetID.String() {
		t.Fatalf("unexpected replyToMessageId: %v", viewMap["replyToMessageId"])
	}
	if viewMap["replyTo"].(map[string]any)["id"] != replyTargetID.String() {
		t.Fatalf("unexpected replyTo in view: %+v", viewMap["replyTo"])
	}
}

type mockRow struct {
	vals []any
	err  error
}

func (r *mockRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.vals) {
		return fmt.Errorf("scan dest len %d != vals len %d", len(dest), len(r.vals))
	}
	for i := range dest {
		switch d := dest[i].(type) {
		case *uuid.UUID:
			*d = r.vals[i].(uuid.UUID)
		case **uuid.UUID:
			if r.vals[i] == nil {
				*d = nil
			} else {
				*d = r.vals[i].(*uuid.UUID)
			}
		case *string:
			*d = r.vals[i].(string)
		case **string:
			if r.vals[i] == nil {
				*d = nil
			} else {
				*d = r.vals[i].(*string)
			}
		case *[]string:
			*d = r.vals[i].([]string)
		case *int64:
			*d = r.vals[i].(int64)
		case *time.Time:
			*d = r.vals[i].(time.Time)
		default:
			return fmt.Errorf("unsupported scan dest %T", dest[i])
		}
	}
	return nil
}

type mockRows struct {
	pgx.Rows
	rows [][]any
	idx  int
	err  error
}

func (r *mockRows) Close()                                       {}
func (r *mockRows) Err() error                                   { return r.err }
func (r *mockRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *mockRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *mockRows) RawValues() [][]byte                          { return nil }
func (r *mockRows) Conn() *pgx.Conn                              { return nil }
func (r *mockRows) Values() ([]any, error)                       { return nil, nil }
func (r *mockRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *mockRows) Scan(dest ...any) error {
	mr := &mockRow{vals: r.rows[r.idx-1]}
	return mr.Scan(dest...)
}

type mockReplyDB struct {
	queryCalls    int
	queryRowCalls int
	messages      map[uuid.UUID]ChatMessageDoc
	attachments   map[uuid.UUID][]ChatAttachmentDoc
}

func (db *mockReplyDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}

func messageRowVals(m ChatMessageDoc) []any {
	return []any{
		m.ID, m.ConversationID, m.SenderID, m.SenderUsername, m.SenderFullName, m.SenderAvatarURL,
		m.Content, m.SharedPostID, m.SharedPostSlug, m.SharedPostTitle, m.SharedPostDescription,
		m.SharedPostImage, m.SharedPostCategories, m.SharedPostAuthorUsername, m.SharedPostAuthorFullName,
		m.StickerPackID, m.StickerID, m.ReplyToMessageID, m.CreatedAt,
	}
}

func attachmentRowVals(a ChatAttachmentDoc) []any {
	return []any{
		a.ID, a.ConversationID, a.MessageID, a.UploaderID,
		a.StorageBackend, a.StorageBucket, a.StorageKey,
		a.FileName, a.MimeType, a.SizeBytes, a.Kind, a.CreatedAt,
	}
}

func (db *mockReplyDB) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	db.queryRowCalls++
	if strings.Contains(sql, "FROM chat_messages") && strings.Contains(sql, "WHERE m.id = $1 AND m.conversation_id = $2") {
		msgID := args[0].(uuid.UUID)
		convID := args[1].(uuid.UUID)
		if m, ok := db.messages[msgID]; ok && m.ConversationID == convID {
			return &mockRow{vals: messageRowVals(m)}
		}
		return &mockRow{err: pgx.ErrNoRows}
	}
	return &mockRow{err: pgx.ErrNoRows}
}

func (db *mockReplyDB) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	db.queryCalls++
	if strings.Contains(sql, "FROM chat_messages") && strings.Contains(sql, "WHERE m.conversation_id = $1 AND m.id = ANY($2)") {
		convID := args[0].(uuid.UUID)
		ids := args[1].([]uuid.UUID)
		var out [][]any
		for _, id := range ids {
			if m, ok := db.messages[id]; ok && m.ConversationID == convID {
				out = append(out, messageRowVals(m))
			}
		}
		return &mockRows{rows: out}, nil
	}
	if strings.Contains(sql, "FROM chat_attachments") && strings.Contains(sql, "WHERE message_id = ANY($1)") {
		ids := args[0].([]uuid.UUID)
		var out [][]any
		for _, id := range ids {
			for _, att := range db.attachments[id] {
				out = append(out, attachmentRowVals(att))
			}
		}
		return &mockRows{rows: out}, nil
	}
	return &mockRows{}, nil
}

func TestListReplyPreviewsAndResolveReplyTargetEnforceConversationScopingAndO1Queries(t *testing.T) {
	ctx := context.Background()
	dt := time.UnixMilli(1_764_694_766_000).UTC()
	convA := uuidFromLow(100)
	convB := uuidFromLow(200)
	u1 := uuidFromLow(1)
	u2 := uuidFromLow(2)

	msgTextID := uuidFromLow(1001)
	msgMediaID := uuidFromLow(1002)
	msgOtherConvID := uuidFromLow(2001)
	attID := uuidFromLow(3001)

	mdb := &mockReplyDB{
		messages: map[uuid.UUID]ChatMessageDoc{
			msgTextID: {
				ID: msgTextID, ConversationID: convA, SenderID: u1,
				SenderUsername: "hieulm", SenderFullName: "Hiếu Lương Minh",
				Content: "Original question", SharedPostCategories: []string{}, CreatedAt: dt,
			},
			msgMediaID: {
				ID: msgMediaID, ConversationID: convA, SenderID: u2,
				SenderUsername: "minhnguyen", SenderFullName: "Minh Nguyễn",
				Content: "", SharedPostCategories: []string{}, CreatedAt: dt,
			},
			msgOtherConvID: {
				ID: msgOtherConvID, ConversationID: convB, SenderID: u1,
				SenderUsername: "hieulm", SenderFullName: "Hiếu Lương Minh",
				Content: "Secret in other conv", SharedPostCategories: []string{}, CreatedAt: dt,
			},
		},
		attachments: map[uuid.UUID][]ChatAttachmentDoc{
			msgMediaID: {
				{
					ID: attID, ConversationID: convA, MessageID: msgMediaID, UploaderID: u2,
					StorageBackend: "s3", StorageBucket: "cnc-blog-chat", StorageKey: "chat/a/1/video.mp4",
					FileName: "clip.mp4", MimeType: "video/mp4", SizeBytes: 4096, Kind: "video", CreatedAt: dt,
				},
			},
		},
	}

	// Empty or nil-only replyIDs must execute 0 SQL queries.
	emptyMap, appErr := ListReplyPreviewsForMessagesClient(ctx, mdb, convA, []uuid.UUID{uuid.Nil}, nil, stickers.DefaultStickerBaseURL)
	if appErr != nil || len(emptyMap) != 0 || mdb.queryCalls != 0 {
		t.Fatalf("empty lookup: map=%v err=%v queries=%d", emptyMap, appErr, mdb.queryCalls)
	}

	// Batched lookup across 3 IDs (including duplicate + cross-conv ID) executes strictly 2 queries (O(1))
	// and never leaks the cross-conversation message.
	nicks := map[uuid.UUID]string{u1: "Sếp Hiếu"}
	previews, appErr := ListReplyPreviewsForMessagesClient(
		ctx, mdb, convA,
		[]uuid.UUID{msgTextID, msgMediaID, msgTextID, msgOtherConvID},
		nicks,
		stickers.DefaultStickerBaseURL,
	)
	if appErr != nil {
		t.Fatalf("batch lookup failed: %v", appErr)
	}
	if mdb.queryCalls != 2 {
		t.Fatalf("expected exactly 2 queries (O(1)), got %d", mdb.queryCalls)
	}
	if _, leaked := previews[msgOtherConvID]; leaked {
		t.Fatalf("cross-conversation message leaked into reply previews")
	}
	if len(previews) != 2 {
		t.Fatalf("expected 2 previews, got %d", len(previews))
	}
	if derefOrEmpty(previews[msgTextID].Sender.Nickname) != "Sếp Hiếu" || previews[msgTextID].Content != "Original question" {
		t.Fatalf("unexpected text preview: %+v", previews[msgTextID])
	}
	if previews[msgMediaID].AttachmentCount != 1 || previews[msgMediaID].FirstAttachment == nil || previews[msgMediaID].FirstAttachment.Kind != "video" {
		t.Fatalf("unexpected media preview: %+v", previews[msgMediaID])
	}

	// ResolveReplyTargetClient rejects uuid.Nil with 400 and 0 DB calls.
	prevRowCalls := mdb.queryRowCalls
	if _, _, err := ResolveReplyTargetClient(ctx, mdb, convA, uuid.Nil); err == nil ||
		err.StatusCode() != http.StatusBadRequest ||
		err.Message != "Quoted message not found in this conversation" ||
		mdb.queryRowCalls != prevRowCalls {
		t.Fatalf("uuid.Nil resolve: got err=%v calls=%d", err, mdb.queryRowCalls-prevRowCalls)
	}

	// ResolveReplyTargetClient rejects cross-conversation message with HTTP 400.
	if _, _, err := ResolveReplyTargetClient(ctx, mdb, convA, msgOtherConvID); err == nil ||
		err.StatusCode() != http.StatusBadRequest ||
		err.Message != "Quoted message not found in this conversation" {
		t.Fatalf("cross-conv resolve: got err=%v", err)
	}

	// ResolveReplyTargetClient returns doc + attachments for valid same-conversation target.
	doc, atts, appErr := ResolveReplyTargetClient(ctx, mdb, convA, msgMediaID)
	if appErr != nil || doc == nil || doc.ID != msgMediaID || len(atts) != 1 || atts[0].FileName != "clip.mp4" {
		t.Fatalf("valid resolve: doc=%+v atts=%+v err=%v", doc, atts, appErr)
	}

	// FK violation mapper recognizes PG 23503 on reply_to_message_id.
	fkErr := &pgconn.PgError{Code: "23503", ConstraintName: "chat_messages_reply_to_message_id_fkey"}
	if !isReplyTargetFKError(fkErr) {
		t.Fatalf("expected isReplyTargetFKError to match 23503 reply_to_message_id FK")
	}
	if isReplyTargetFKError(&pgconn.PgError{Code: "23503", ConstraintName: "chat_messages_sender_id_fkey"}) {
		t.Fatalf("unexpected isReplyTargetFKError match on sender_id FK")
	}
}

func BenchmarkChatConversationMarshal(b *testing.B) {
	dt := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	viewerID := uuidFromLow(1)
	convs := make([]ChatConversationViewJSON, 50)
	for i := range convs {
		members := make([]ChatParticipantJSON, 10)
		for j := range members {
			ts := base.FormatJSISO(dt)
			members[j] = ChatParticipantJSON{
				ID:            uuidFromLow(uint64(i*10 + j + 1)),
				Username:      fmt.Sprintf("user_%d_%d", i, j),
				FullName:      fmt.Sprintf("User Name %d %d", i, j),
				AvatarURL:     "https://s3.codeandcafe.com/cnc-blog/avatars/default.webp",
				Role:          "member",
				IsOnline:      j%2 == 0,
				LastSeenAt:    &ts,
				OnlineClients: []string{"web"},
			}
		}
		doc := ChatConversationDoc{
			ID:                 uuidFromLow(uint64(10000 + i)),
			Kind:               "group",
			Title:              fmt.Sprintf("CNC Group <%d> & Friends", i),
			AvatarURL:          "https://s3.codeandcafe.com/cnc-blog/avatars/group.webp",
			LastMessagePreview: fmt.Sprintf("Latest message preview for conversation %d", i),
			LastMessageAt:      dt,
			CreatedAt:          dt,
			UpdatedAt:          dt,
		}
		convs[i] = doc.ToViewJSON(viewerID, members, uint64(i%5))
	}

	payload := struct {
		TotalUnread   uint64                     `json:"totalUnread"`
		Conversations []ChatConversationViewJSON `json:"conversations"`
	}{
		TotalUnread:   42,
		Conversations: convs,
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		out, err := apperr.MarshalJSONNoEscape(payload)
		if err != nil {
			b.Fatal(err)
		}
		if len(out) == 0 {
			b.Fatal("empty json")
		}
	}
}
