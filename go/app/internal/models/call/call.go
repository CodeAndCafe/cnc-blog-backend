// Package call provides PostgreSQL chat_calls and chat_call_participants models, viewer-tailored
// camelCase JSON DTOs, atomic state transitions, and Vietnamese call summary formatting ported
// from rust/app/src/units/util/models/call.rs.
package call

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/livekit"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

const callSelectColumns = "id, conversation_id, room_name, call_type, status, " +
	"initiator_id, started_at, answered_at, ended_at, end_reason"

// TxBeginner aliases chat.TxBeginner (*pgxpool.Pool, *pgxpool.Conn, *pgx.Conn, or pgx.Tx).
type TxBeginner = chat.TxBeginner

// RoomNameForCall builds the canonical LiveKit room name (cnc-call-{callID}).
func RoomNameForCall(callID uuid.UUID) string {
	return livekit.RoomNameForCall(callID)
}

// ChatCallParticipantViewJSON is a participant entry inside a ChatCallViewJSON payload.
type ChatCallParticipantViewJSON struct {
	UserID    uuid.UUID `json:"userId"`
	Username  string    `json:"username"`
	FullName  string    `json:"fullName"`
	AvatarURL string    `json:"avatarUrl"`
	State     string    `json:"state"`
	JoinedAt  *string   `json:"joinedAt,omitempty"`
	LeftAt    *string   `json:"leftAt,omitempty"`
}

// ChatCallViewJSON is the viewer-tailored JSON DTO for a 1-1 or group LiveKit call returned by REST and SSE.
type ChatCallViewJSON struct {
	ID                     uuid.UUID                     `json:"id"`
	ConversationID         uuid.UUID                     `json:"conversationId"`
	ConversationKind       string                        `json:"conversationKind"`
	ConversationTitle      string                        `json:"conversationTitle"`
	RoomName               string                        `json:"roomName"`
	CallType               string                        `json:"callType"`
	Status                 string                        `json:"status"`
	Initiator              chat.ChatUserDirectoryJSON    `json:"initiator"`
	Participants           []ChatCallParticipantViewJSON `json:"participants"`
	ActiveParticipantCount int                           `json:"activeParticipantCount"`
	StartedAt              string                        `json:"startedAt"`
	AnsweredAt             *string                       `json:"answeredAt,omitempty"`
	EndedAt                *string                       `json:"endedAt,omitempty"`
	EndReason              *string                       `json:"endReason,omitempty"`
}

// MarshalJSON ensures Participants always serializes as [] instead of null.
func (c ChatCallViewJSON) MarshalJSON() ([]byte, error) {
	type alias ChatCallViewJSON
	a := alias(c)
	if a.Participants == nil {
		a.Participants = []ChatCallParticipantViewJSON{}
	}
	return apperr.MarshalJSONNoEscape(a)
}

// ChatCallDoc is a persistent row inside PostgreSQL chat_calls.
type ChatCallDoc struct {
	ID             uuid.UUID  `json:"id"`
	ConversationID uuid.UUID  `json:"conversationId"`
	RoomName       string     `json:"roomName"`
	CallType       string     `json:"callType"`
	Status         string     `json:"status"`
	InitiatorID    uuid.UUID  `json:"initiatorId"`
	StartedAt      time.Time  `json:"startedAt"`
	AnsweredAt     *time.Time `json:"answeredAt,omitempty"`
	EndedAt        *time.Time `json:"endedAt,omitempty"`
	EndReason      *string    `json:"endReason,omitempty"`
}

// CallWithConversation pairs a live call row with its parent conversation row.
type CallWithConversation struct {
	Call         ChatCallDoc
	Conversation chat.ChatConversationDoc
}

// JoinCallOutcomeKind enumerates the possible outcomes of JoinExistingClient.
type JoinCallOutcomeKind int

const (
	JoinCallNotFound JoinCallOutcomeKind = iota
	JoinCallAlreadyEnded
	JoinCallJoined
)

// JoinCallOutcome is the result of attempting to join an existing call by ID.
type JoinCallOutcome struct {
	Kind JoinCallOutcomeKind
	Call *ChatCallDoc
}

// CallMutationOutcomeKind enumerates the possible outcomes of decline, leave, end, and webhook mutations.
type CallMutationOutcomeKind int

const (
	CallMutationNotFound CallMutationOutcomeKind = iota
	CallMutationAlreadyTerminal
	CallMutationNoOp
	CallMutationUpdated
	CallMutationFinalized
)

// CallMutationOutcome is the result of a state-mutating call transition (decline, leave, end, webhook).
type CallMutationOutcome struct {
	Kind CallMutationOutcomeKind
	Call *ChatCallDoc
}

// CallLeaveSource identifies the origin of a participant leave transition (POST /leave vs LiveKit webhook).
type CallLeaveSource int

const (
	// CallLeaveExplicit represents an explicit user hang-up via POST /api/chat/calls/{callId}/leave.
	CallLeaveExplicit CallLeaveSource = iota
	// CallLeaveWebhook represents a passive LiveKit Server participant_left webhook (may be a transient drop).
	CallLeaveWebhook
)

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	cp := *p
	return &cp
}

func cloneNonNilStrings(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	out := make([]string, len(in))
	copy(out, in)
	return out
}

func formatOptTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := base.FormatJSISO(t.UTC())
	return &s
}

func normalizeOptUTC(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func i64ToIntClamped(v int64) int {
	if v <= 0 {
		return 0
	}
	return int(v)
}

// ParseCallType validates and normalizes callType ("audio" or "video", defaulting to "audio" when nil).
func ParseCallType(raw *string) (string, *apperr.AppError) {
	if raw == nil {
		return "audio", nil
	}
	switch strings.TrimSpace(*raw) {
	case "audio":
		return "audio", nil
	case "video":
		return "video", nil
	default:
		return "", apperr.StatusMessage(http.StatusBadRequest, "callType must be 'audio' or 'video'")
	}
}

// IsLiveCallStatus reports whether a call status is still live ("ringing" or "active").
func IsLiveCallStatus(status string) bool {
	return status == "ringing" || status == "active"
}

// ShouldPromoteToActive determines whether a joining participant should promote a "ringing" call to "active".
func ShouldPromoteToActive(callStatus string, initiatorID, joiningUserID uuid.UUID, joinedCount int) bool {
	return callStatus == "ringing" && (joiningUserID != initiatorID || joinedCount >= 2)
}

// DecideDeclineOutcome decides whether declining a call transitions it to terminal.
// Returns (newStatus, endReason, true) to finalize, or ("", "", false) if the call stays live.
func DecideDeclineOutcome(callStatus, convKind string, remainingInvited, remainingJoined int) (string, string, bool) {
	if callStatus != "ringing" {
		return "", "", false
	}
	if convKind == "direct" {
		return "declined", "declined", true
	}
	if remainingInvited == 0 && remainingJoined <= 1 {
		return "declined", "declined", true
	}
	return "", "", false
}

// DecideLeaveOutcome decides whether an explicit user leave (POST /api/chat/calls/{callId}/leave)
// transitions the call to terminal.
func DecideLeaveOutcome(
	callStatus string,
	answered bool,
	convKind string,
	initiatorID, leavingUserID uuid.UUID,
	remainingJoined int,
) (string, string, bool) {
	if callStatus == "ringing" && leavingUserID == initiatorID {
		return "missed", "cancelled", true
	}
	if convKind == "direct" && remainingJoined <= 1 {
		if answered || callStatus == "active" {
			return "ended", "completed", true
		}
		if remainingJoined == 0 {
			return "missed", "cancelled", true
		}
		return "", "", false
	}
	if remainingJoined == 0 {
		if answered || callStatus == "active" {
			return "ended", "completed", true
		}
		return "missed", "cancelled", true
	}
	return "", "", false
}

// DecideWebhookLeaveOutcome decides whether a LiveKit participant_left webhook finalizes the call.
// Transient mobile/network drops must NOT tear down a live 1-1 or group call while another
// participant is still joined, nor kill a "ringing" call if the initiator briefly reconnects.
func DecideWebhookLeaveOutcome(callStatus string, remainingJoined int) (string, string, bool) {
	if callStatus == "active" && remainingJoined == 0 {
		return "ended", "completed", true
	}
	return "", "", false
}

// DecideLeaveOutcomeForSource dispatches the leave finalization decision based on source.
func DecideLeaveOutcomeForSource(
	source CallLeaveSource,
	callStatus string,
	answered bool,
	convKind string,
	initiatorID, leavingUserID uuid.UUID,
	remainingJoined int,
) (string, string, bool) {
	switch source {
	case CallLeaveExplicit:
		return DecideLeaveOutcome(callStatus, answered, convKind, initiatorID, leavingUserID, remainingJoined)
	case CallLeaveWebhook:
		return DecideWebhookLeaveOutcome(callStatus, remainingJoined)
	default:
		return "", "", false
	}
}

// ShouldReapRingingCall guards the ringing-timeout reaper after locking the call row FOR UPDATE.
func ShouldReapRingingCall(callStatus string) bool {
	return callStatus == "ringing"
}

// ShouldReapEmptyActiveCall guards the empty-active reaper after locking the call row FOR UPDATE.
func ShouldReapEmptyActiveCall(callStatus string, joinedCount int) bool {
	return callStatus == "active" && joinedCount == 0
}

// DecideEndOutcome decides the terminal (status, endReason) for POST /api/chat/calls/{callId}/end.
func DecideEndOutcome(callStatus string, answered bool) (string, string) {
	if answered || callStatus == "active" {
		return "ended", "completed"
	}
	return "missed", "cancelled"
}

// CanEndCall reports whether callerID is authorized to end a call (initiator, group admin, or direct member).
func CanEndCall(convKind string, initiatorID, callerID uuid.UUID, callerRole string) bool {
	return callerID == initiatorID || convKind == "direct" || callerRole == "admin"
}

// FormatCallDuration formats elapsed call duration as MM:SS (or HH:MM:SS if at least 1 hour).
func FormatCallDuration(answeredAt, endedAt time.Time) string {
	if !endedAt.After(answeredAt) {
		return "00:00"
	}
	totalSecs := endedAt.Unix() - answeredAt.Unix()
	if endedAt.Nanosecond() < answeredAt.Nanosecond() {
		totalSecs--
	}
	if totalSecs < 0 {
		totalSecs = 0
	}
	hours := totalSecs / 3600
	mins := (totalSecs % 3600) / 60
	secs := totalSecs % 60
	if hours > 0 {
		return fmt.Sprintf("%02d:%02d:%02d", hours, mins, secs)
	}
	return fmt.Sprintf("%02d:%02d", mins, secs)
}

// FormatCallSummaryMessage builds the Vietnamese summary message persisted into chat_messages
// when a call ends (uses middle dot '·', zero em-dashes or en-dashes).
func FormatCallSummaryMessage(c *ChatCallDoc) string {
	prefix := "📞 Cuộc gọi thoại"
	if c.CallType == "video" {
		prefix = "📹 Cuộc gọi video"
	}
	switch c.Status {
	case "ended":
		if c.AnsweredAt != nil && c.EndedAt != nil {
			return fmt.Sprintf("%s · %s", prefix, FormatCallDuration(*c.AnsweredAt, *c.EndedAt))
		}
		return prefix + " đã kết thúc"
	case "declined":
		return prefix + " bị từ chối"
	case "missed":
		return prefix + " nhỡ"
	default:
		return prefix + " đã kết thúc"
	}
}

// ResolveViewerConversationTitle resolves viewer-tailored conversationTitle identically to
// ChatConversationDoc.ToViewJSON.
func ResolveViewerConversationTitle(
	conv *chat.ChatConversationDoc,
	viewerUserID uuid.UUID,
	members []chat.ChatParticipantJSON,
) string {
	if conv.Kind == "direct" {
		for i := range members {
			m := &members[i]
			if m.ID != viewerUserID {
				if strings.TrimSpace(m.FullName) == "" {
					return m.Username
				}
				return m.FullName
			}
		}
		return conv.Title
	}
	return conv.Title
}

func scanCallRow(row pgx.Row) (*ChatCallDoc, error) {
	var c ChatCallDoc
	err := row.Scan(
		&c.ID,
		&c.ConversationID,
		&c.RoomName,
		&c.CallType,
		&c.Status,
		&c.InitiatorID,
		&c.StartedAt,
		&c.AnsweredAt,
		&c.EndedAt,
		&c.EndReason,
	)
	if err != nil {
		return nil, err
	}
	if c.CallType == "" {
		c.CallType = "audio"
	}
	if c.Status == "" {
		c.Status = "ended"
	}
	c.StartedAt = c.StartedAt.UTC()
	c.AnsweredAt = normalizeOptUTC(c.AnsweredAt)
	c.EndedAt = normalizeOptUTC(c.EndedAt)
	return &c, nil
}

func countParticipantsByStateTx(ctx context.Context, tx pgx.Tx, callID uuid.UUID) (int, int, *apperr.AppError) {
	var (
		joinedI64  int64
		invitedI64 int64
	)
	err := tx.QueryRow(
		ctx,
		"SELECT "+
			"COUNT(*) FILTER (WHERE state = 'joined')::BIGINT AS joined_cnt, "+
			"COUNT(*) FILTER (WHERE state = 'invited')::BIGINT AS invited_cnt "+
			"FROM chat_call_participants "+
			"WHERE call_id = $1",
		callID,
	).Scan(&joinedI64, &invitedI64)
	if err != nil {
		return 0, 0, apperr.Internal(err.Error())
	}
	return i64ToIntClamped(joinedI64), i64ToIntClamped(invitedI64), nil
}

func upsertParticipantJoinedTx(ctx context.Context, tx pgx.Tx, callID, userID uuid.UUID) *apperr.AppError {
	if _, err := tx.Exec(
		ctx,
		"INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) "+
			"VALUES ($1, $2, 'joined', clock_timestamp(), NULL, clock_timestamp()) "+
			"ON CONFLICT (call_id, user_id) DO UPDATE "+
			"SET state = 'joined', "+
			"joined_at = COALESCE(chat_call_participants.joined_at, clock_timestamp()), "+
			"left_at = NULL, "+
			"updated_at = clock_timestamp()",
		callID,
		userID,
	); err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

func maybePromoteCallTx(
	ctx context.Context,
	tx pgx.Tx,
	c *ChatCallDoc,
	joiningUserID uuid.UUID,
) (*ChatCallDoc, *apperr.AppError) {
	joinedCnt, _, appErr := countParticipantsByStateTx(ctx, tx, c.ID)
	if appErr != nil {
		return nil, appErr
	}
	if !ShouldPromoteToActive(c.Status, c.InitiatorID, joiningUserID, joinedCnt) {
		touchSQL := "UPDATE chat_calls SET updated_at = clock_timestamp() WHERE id = $1 RETURNING " + callSelectColumns
		updated, err := scanCallRow(tx.QueryRow(ctx, touchSQL, c.ID))
		if errors.Is(err, pgx.ErrNoRows) {
			return c, nil
		}
		if err != nil {
			return nil, apperr.Internal(err.Error())
		}
		return updated, nil
	}

	sql := "UPDATE chat_calls " +
		"SET status = 'active', " +
		"answered_at = COALESCE(answered_at, clock_timestamp()), " +
		"updated_at = clock_timestamp() " +
		"WHERE id = $1 AND status = 'ringing' " +
		"RETURNING " + callSelectColumns
	updated, err := scanCallRow(tx.QueryRow(ctx, sql, c.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return updated, nil
}

func finalizeCallInTx(
	ctx context.Context,
	tx pgx.Tx,
	callID uuid.UUID,
	targetStatus, endReason string,
) (*ChatCallDoc, *apperr.AppError) {
	sql := "UPDATE chat_calls " +
		"SET status = $2, " +
		"ended_at = clock_timestamp(), " +
		"end_reason = $3, " +
		"updated_at = clock_timestamp() " +
		"WHERE id = $1 " +
		"AND status IN ('ringing', 'active') " +
		"RETURNING " + callSelectColumns
	doc, err := scanCallRow(tx.QueryRow(ctx, sql, callID, targetStatus, endReason))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	if _, err := tx.Exec(
		ctx,
		"UPDATE chat_call_participants "+
			"SET state = 'left', "+
			"left_at = COALESCE(left_at, clock_timestamp()), "+
			"updated_at = clock_timestamp() "+
			"WHERE call_id = $1 AND state = 'joined'",
		callID,
	); err != nil {
		return nil, apperr.Internal(err.Error())
	}

	if _, err := tx.Exec(
		ctx,
		"UPDATE chat_call_participants "+
			"SET state = 'missed', "+
			"updated_at = clock_timestamp() "+
			"WHERE call_id = $1 AND state = 'invited'",
		callID,
	); err != nil {
		return nil, apperr.Internal(err.Error())
	}

	return doc, nil
}

// ToViewJSON builds a viewer-tailored ChatCallViewJSON DTO.
func (c *ChatCallDoc) ToViewJSON(
	conv *chat.ChatConversationDoc,
	viewerUserID uuid.UUID,
	convMembers []chat.ChatParticipantJSON,
	participants []ChatCallParticipantViewJSON,
	initiatorFallback *chat.ChatUserDirectoryJSON,
) ChatCallViewJSON {
	conversationTitle := ResolveViewerConversationTitle(conv, viewerUserID, convMembers)

	var initiator chat.ChatUserDirectoryJSON
	foundInitiator := false
	for i := range convMembers {
		m := &convMembers[i]
		if m.ID == c.InitiatorID {
			initiator = chat.ChatUserDirectoryJSON{
				ID:            m.ID,
				Username:      m.Username,
				FullName:      m.FullName,
				AvatarURL:     user.SanitizeImageURL(m.AvatarURL),
				IsOnline:      m.IsOnline,
				LastSeenAt:    cloneStringPtr(m.LastSeenAt),
				OnlineClients: cloneNonNilStrings(m.OnlineClients),
			}
			foundInitiator = true
			break
		}
	}
	if !foundInitiator {
		for i := range participants {
			p := &participants[i]
			if p.UserID == c.InitiatorID {
				initiator = chat.ChatUserDirectoryJSON{
					ID:            p.UserID,
					Username:      p.Username,
					FullName:      p.FullName,
					AvatarURL:     user.SanitizeImageURL(p.AvatarURL),
					IsOnline:      false,
					LastSeenAt:    nil,
					OnlineClients: []string{},
				}
				foundInitiator = true
				break
			}
		}
	}
	if !foundInitiator && initiatorFallback != nil {
		initiator = *initiatorFallback
		initiator.LastSeenAt = cloneStringPtr(initiatorFallback.LastSeenAt)
		initiator.OnlineClients = cloneNonNilStrings(initiatorFallback.OnlineClients)
		foundInitiator = true
	}
	if !foundInitiator {
		initiator = chat.ChatUserDirectoryJSON{
			ID:            c.InitiatorID,
			Username:      "",
			FullName:      "",
			AvatarURL:     "",
			IsOnline:      false,
			LastSeenAt:    nil,
			OnlineClients: []string{},
		}
	}

	outParticipants := make([]ChatCallParticipantViewJSON, len(participants))
	activeCount := 0
	for i := range participants {
		p := participants[i]
		p.JoinedAt = cloneStringPtr(p.JoinedAt)
		p.LeftAt = cloneStringPtr(p.LeftAt)
		if p.State == "joined" {
			activeCount++
		}
		outParticipants[i] = p
	}

	return ChatCallViewJSON{
		ID:                     c.ID,
		ConversationID:         c.ConversationID,
		ConversationKind:       conv.Kind,
		ConversationTitle:      conversationTitle,
		RoomName:               c.RoomName,
		CallType:               c.CallType,
		Status:                 c.Status,
		Initiator:              initiator,
		Participants:           outParticipants,
		ActiveParticipantCount: activeCount,
		StartedAt:              base.FormatJSISO(c.StartedAt),
		AnsweredAt:             formatOptTime(c.AnsweredAt),
		EndedAt:                formatOptTime(c.EndedAt),
		EndReason:              cloneStringPtr(c.EndReason),
	}
}

// FindByIDClient finds a call by UUID callID using an existing DB client.
func FindByIDClient(ctx context.Context, q base.DBTX, callID uuid.UUID) (*ChatCallDoc, *apperr.AppError) {
	sql := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 LIMIT 1"
	doc, err := scanCallRow(q.QueryRow(ctx, sql, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// FindByRoomNameClient finds a call by LiveKit roomName using an existing DB client.
func FindByRoomNameClient(ctx context.Context, q base.DBTX, roomName string) (*ChatCallDoc, *apperr.AppError) {
	sql := "SELECT " + callSelectColumns + " FROM chat_calls WHERE room_name = $1 LIMIT 1"
	doc, err := scanCallRow(q.QueryRow(ctx, sql, roomName))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// FindLiveForConversationClient finds the live ("ringing" or "active") call in conversationID, if any.
func FindLiveForConversationClient(
	ctx context.Context,
	q base.DBTX,
	conversationID uuid.UUID,
) (*ChatCallDoc, *apperr.AppError) {
	sql := "SELECT " + callSelectColumns + " " +
		"FROM chat_calls " +
		"WHERE conversation_id = $1 AND status IN ('ringing', 'active') " +
		"ORDER BY started_at DESC, id DESC " +
		"LIMIT 1"
	doc, err := scanCallRow(q.QueryRow(ctx, sql, conversationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return doc, nil
}

// ListLiveForUserClient lists all live ("ringing" or "active") calls across conversations where
// userID is a member.
func ListLiveForUserClient(
	ctx context.Context,
	q base.DBTX,
	userID uuid.UUID,
) ([]CallWithConversation, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT "+
			"cc.id, cc.conversation_id, cc.room_name, cc.call_type, cc.status, "+
			"cc.initiator_id, cc.started_at, cc.answered_at, cc.ended_at, cc.end_reason, "+
			"conv.kind AS conv_kind, conv.title AS conv_title, "+
			"conv.avatar_url AS conv_avatar_url, "+
			"conv.last_message_preview AS conv_last_message_preview, "+
			"conv.last_message_sender_id AS conv_last_message_sender_id, "+
			"conv.last_message_at AS conv_last_message_at, "+
			"conv.created_at AS conv_created_at, "+
			"conv.updated_at AS conv_updated_at "+
			"FROM chat_calls cc "+
			"JOIN chat_conversations conv ON conv.id = cc.conversation_id "+
			"JOIN chat_members cm ON cm.conversation_id = cc.conversation_id AND cm.user_id = $1 "+
			"WHERE cc.status IN ('ringing', 'active') "+
			"ORDER BY cc.started_at DESC, cc.id DESC",
		userID,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	results := []CallWithConversation{}
	for rows.Next() {
		var (
			c    ChatCallDoc
			conv chat.ChatConversationDoc
		)
		if err := rows.Scan(
			&c.ID,
			&c.ConversationID,
			&c.RoomName,
			&c.CallType,
			&c.Status,
			&c.InitiatorID,
			&c.StartedAt,
			&c.AnsweredAt,
			&c.EndedAt,
			&c.EndReason,
			&conv.Kind,
			&conv.Title,
			&conv.AvatarURL,
			&conv.LastMessagePreview,
			&conv.LastMessageSenderID,
			&conv.LastMessageAt,
			&conv.CreatedAt,
			&conv.UpdatedAt,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if c.CallType == "" {
			c.CallType = "audio"
		}
		if c.Status == "" {
			c.Status = "ended"
		}
		c.StartedAt = c.StartedAt.UTC()
		c.AnsweredAt = normalizeOptUTC(c.AnsweredAt)
		c.EndedAt = normalizeOptUTC(c.EndedAt)
		conv.ID = c.ConversationID
		conv.LastMessageAt = conv.LastMessageAt.UTC()
		conv.CreatedAt = conv.CreatedAt.UTC()
		conv.UpdatedAt = conv.UpdatedAt.UTC()
		results = append(results, CallWithConversation{
			Call:         c,
			Conversation: conv,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return results, nil
}

// ListParticipantsForCallsClient batch-fetches participants (joined with users) for callIDs.
func ListParticipantsForCallsClient(
	ctx context.Context,
	q base.DBTX,
	callIDs []uuid.UUID,
) (map[uuid.UUID][]ChatCallParticipantViewJSON, *apperr.AppError) {
	grouped := make(map[uuid.UUID][]ChatCallParticipantViewJSON)
	if len(callIDs) == 0 {
		return grouped, nil
	}
	rows, err := q.Query(
		ctx,
		"SELECT p.call_id, p.user_id, p.state, p.joined_at, p.left_at, "+
			"u.username, u.full_name, u.avatar_image_url "+
			"FROM chat_call_participants p "+
			"JOIN users u ON u.id = p.user_id "+
			"WHERE p.call_id = ANY($1) "+
			"ORDER BY (p.state = 'joined') DESC, p.joined_at ASC NULLS LAST, p.updated_at ASC, p.user_id ASC",
		callIDs,
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	for rows.Next() {
		var (
			callID      uuid.UUID
			userID      uuid.UUID
			state       string
			joinedTS    *time.Time
			leftTS      *time.Time
			username    string
			rawFullName string
			rawAvatar   *string
		)
		if err := rows.Scan(
			&callID,
			&userID,
			&state,
			&joinedTS,
			&leftTS,
			&username,
			&rawFullName,
			&rawAvatar,
		); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		if state == "" {
			state = "invited"
		}
		fullName := rawFullName
		if strings.TrimSpace(fullName) == "" {
			fullName = username
		}
		avatarRaw := ""
		if rawAvatar != nil {
			avatarRaw = *rawAvatar
		}
		grouped[callID] = append(grouped[callID], ChatCallParticipantViewJSON{
			UserID:    userID,
			Username:  username,
			FullName:  fullName,
			AvatarURL: user.SanitizeImageURL(avatarRaw),
			State:     state,
			JoinedAt:  formatOptTime(joinedTS),
			LeftAt:    formatOptTime(leftTS),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return grouped, nil
}

// GetMemberRoleClient looks up a user's membership role in conversationID (nil if not a member).
func GetMemberRoleClient(
	ctx context.Context,
	q base.DBTX,
	conversationID, userID uuid.UUID,
) (*string, *apperr.AppError) {
	var role string
	err := q.QueryRow(
		ctx,
		"SELECT role FROM chat_members WHERE conversation_id = $1 AND user_id = $2 LIMIT 1",
		conversationID,
		userID,
	).Scan(&role)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	if role == "" {
		role = "member"
	}
	return &role, nil
}

// StartOrJoinClient atomically starts a new ringing call or joins an existing live call in conversationID.
// Returns (call, joinedExisting, err).
func StartOrJoinClient(
	ctx context.Context,
	db TxBeginner,
	conversationID, callerID uuid.UUID,
	callType string,
) (*ChatCallDoc, bool, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, false, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Lock conversation row to serialize concurrent start requests on the same conversation.
	var lockedID uuid.UUID
	err = tx.QueryRow(
		ctx,
		"SELECT id FROM chat_conversations WHERE id = $1 FOR UPDATE",
		conversationID,
	).Scan(&lockedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, apperr.StatusMessage(http.StatusNotFound, "Conversation not found")
	}
	if err != nil {
		return nil, false, apperr.Internal(err.Error())
	}

	liveSQL := "SELECT " + callSelectColumns + " " +
		"FROM chat_calls " +
		"WHERE conversation_id = $1 AND status IN ('ringing', 'active') " +
		"LIMIT 1 " +
		"FOR UPDATE"
	existing, err := scanCallRow(tx.QueryRow(ctx, liveSQL, conversationID))
	if err == nil {
		if appErr := upsertParticipantJoinedTx(ctx, tx, existing.ID, callerID); appErr != nil {
			return nil, false, appErr
		}
		updated, appErr := maybePromoteCallTx(ctx, tx, existing, callerID)
		if appErr != nil {
			return nil, false, appErr
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, false, apperr.Internal(err.Error())
		}
		return updated, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, apperr.Internal(err.Error())
	}

	callID := base.GenerateUUID()
	roomName := livekit.RoomNameForCall(callID)
	insertSQL := "INSERT INTO chat_calls ( " +
		"id, conversation_id, room_name, call_type, status, initiator_id, " +
		"started_at, created_at, updated_at " +
		") VALUES ( " +
		"$1, $2, $3, $4, 'ringing', $5, " +
		"clock_timestamp(), clock_timestamp(), clock_timestamp() " +
		") " +
		"ON CONFLICT (conversation_id) WHERE status IN ('ringing', 'active') DO NOTHING " +
		"RETURNING " + callSelectColumns
	created, err := scanCallRow(tx.QueryRow(ctx, insertSQL, callID, conversationID, roomName, callType, callerID))
	if err == nil {
		if appErr := upsertParticipantJoinedTx(ctx, tx, created.ID, callerID); appErr != nil {
			return nil, false, appErr
		}
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) "+
				"SELECT $1, cm.user_id, 'invited', NULL, NULL, clock_timestamp() "+
				"FROM chat_members cm "+
				"WHERE cm.conversation_id = $2 AND cm.user_id <> $3 "+
				"ON CONFLICT (call_id, user_id) DO NOTHING",
			created.ID,
			conversationID,
			callerID,
		); err != nil {
			return nil, false, apperr.Internal(err.Error())
		}
		if err := tx.Commit(ctx); err != nil {
			return nil, false, apperr.Internal(err.Error())
		}
		return created, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, false, apperr.Internal(err.Error())
	}

	// Defense-in-depth fallback if partial unique index caught a concurrent insert.
	existing, err = scanCallRow(tx.QueryRow(ctx, liveSQL, conversationID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, apperr.Internal("Live call lookup failed after partial unique conflict")
	}
	if err != nil {
		return nil, false, apperr.Internal(err.Error())
	}
	if appErr := upsertParticipantJoinedTx(ctx, tx, existing.ID, callerID); appErr != nil {
		return nil, false, appErr
	}
	updated, appErr := maybePromoteCallTx(ctx, tx, existing, callerID)
	if appErr != nil {
		return nil, false, appErr
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, false, apperr.Internal(err.Error())
	}
	return updated, true, nil
}

// JoinExistingClient atomically marks callerID joined on an existing live call (or returns JoinCallAlreadyEnded).
func JoinExistingClient(
	ctx context.Context,
	db TxBeginner,
	callID, callerID uuid.UUID,
) (JoinCallOutcome, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return JoinCallOutcome{}, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	lockSQL := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 FOR UPDATE"
	c, err := scanCallRow(tx.QueryRow(ctx, lockSQL, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return JoinCallOutcome{Kind: JoinCallNotFound}, nil
	}
	if err != nil {
		return JoinCallOutcome{}, apperr.Internal(err.Error())
	}
	if !IsLiveCallStatus(c.Status) {
		return JoinCallOutcome{Kind: JoinCallAlreadyEnded}, nil
	}

	if appErr := upsertParticipantJoinedTx(ctx, tx, c.ID, callerID); appErr != nil {
		return JoinCallOutcome{}, appErr
	}
	updated, appErr := maybePromoteCallTx(ctx, tx, c, callerID)
	if appErr != nil {
		return JoinCallOutcome{}, appErr
	}
	if err := tx.Commit(ctx); err != nil {
		return JoinCallOutcome{}, apperr.Internal(err.Error())
	}
	return JoinCallOutcome{Kind: JoinCallJoined, Call: updated}, nil
}

// DeclineClient atomically records callerID declining callID and finalizes the call when appropriate.
func DeclineClient(
	ctx context.Context,
	db TxBeginner,
	callID uuid.UUID,
	convKind string,
	callerID uuid.UUID,
) (CallMutationOutcome, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	lockSQL := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 FOR UPDATE"
	c, err := scanCallRow(tx.QueryRow(ctx, lockSQL, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return CallMutationOutcome{Kind: CallMutationNotFound}, nil
	}
	if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	if !IsLiveCallStatus(c.Status) {
		return CallMutationOutcome{Kind: CallMutationAlreadyTerminal, Call: c}, nil
	}

	if _, err := tx.Exec(
		ctx,
		"INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) "+
			"VALUES ($1, $2, 'declined', NULL, NULL, clock_timestamp()) "+
			"ON CONFLICT (call_id, user_id) DO UPDATE "+
			"SET state = 'declined', "+
			"left_at = CASE "+
			"WHEN chat_call_participants.state = 'joined' THEN clock_timestamp() "+
			"ELSE chat_call_participants.left_at "+
			"END, "+
			"updated_at = clock_timestamp()",
		c.ID,
		callerID,
	); err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}

	joinedCnt, invitedCnt, appErr := countParticipantsByStateTx(ctx, tx, c.ID)
	if appErr != nil {
		return CallMutationOutcome{}, appErr
	}
	if newStatus, endReason, finalize := DecideDeclineOutcome(c.Status, convKind, invitedCnt, joinedCnt); finalize {
		finalized, appErr := finalizeCallInTx(ctx, tx, c.ID, newStatus, endReason)
		if appErr != nil {
			return CallMutationOutcome{}, appErr
		}
		if finalized != nil {
			if err := tx.Commit(ctx); err != nil {
				return CallMutationOutcome{}, apperr.Internal(err.Error())
			}
			return CallMutationOutcome{Kind: CallMutationFinalized, Call: finalized}, nil
		}
	}

	touchSQL := "UPDATE chat_calls SET updated_at = clock_timestamp() WHERE id = $1 RETURNING " + callSelectColumns
	updated, err := scanCallRow(tx.QueryRow(ctx, touchSQL, c.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		updated = c
	} else if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	return CallMutationOutcome{Kind: CallMutationUpdated, Call: updated}, nil
}

// LeaveClient atomically records userID leaving callID and finalizes the call when appropriate.
//
//   - CallLeaveExplicit (POST /api/chat/calls/{callId}/leave): upserts "left" and applies
//     DecideLeaveOutcome (immediately ends direct calls when remainingJoined <= 1 and cancels
//     ringing calls when the initiator hangs up).
//   - CallLeaveWebhook (LiveKit participant_left): updates "left" only if the user was currently
//     "joined" (otherwise CallMutationNoOp) and applies DecideWebhookLeaveOutcome so transient
//     disconnects keep ringing and 1-1/group active calls alive while peers can reconnect.
func LeaveClient(
	ctx context.Context,
	db TxBeginner,
	callID uuid.UUID,
	convKind string,
	userID uuid.UUID,
	source CallLeaveSource,
) (CallMutationOutcome, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	lockSQL := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 FOR UPDATE"
	c, err := scanCallRow(tx.QueryRow(ctx, lockSQL, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return CallMutationOutcome{Kind: CallMutationNotFound}, nil
	}
	if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	if !IsLiveCallStatus(c.Status) {
		return CallMutationOutcome{Kind: CallMutationAlreadyTerminal, Call: c}, nil
	}

	switch source {
	case CallLeaveWebhook:
		tag, err := tx.Exec(
			ctx,
			"UPDATE chat_call_participants "+
				"SET state = 'left', "+
				"left_at = clock_timestamp(), "+
				"updated_at = clock_timestamp() "+
				"WHERE call_id = $1 AND user_id = $2 AND state = 'joined'",
			c.ID,
			userID,
		)
		if err != nil {
			return CallMutationOutcome{}, apperr.Internal(err.Error())
		}
		if tag.RowsAffected() == 0 {
			if err := tx.Commit(ctx); err != nil {
				return CallMutationOutcome{}, apperr.Internal(err.Error())
			}
			return CallMutationOutcome{Kind: CallMutationNoOp, Call: c}, nil
		}
	case CallLeaveExplicit:
		if _, err := tx.Exec(
			ctx,
			"INSERT INTO chat_call_participants (call_id, user_id, state, joined_at, left_at, updated_at) "+
				"VALUES ($1, $2, 'left', NULL, clock_timestamp(), clock_timestamp()) "+
				"ON CONFLICT (call_id, user_id) DO UPDATE "+
				"SET state = 'left', "+
				"left_at = clock_timestamp(), "+
				"updated_at = clock_timestamp()",
			c.ID,
			userID,
		); err != nil {
			return CallMutationOutcome{}, apperr.Internal(err.Error())
		}
	}

	remainingJoined, _, appErr := countParticipantsByStateTx(ctx, tx, c.ID)
	if appErr != nil {
		return CallMutationOutcome{}, appErr
	}
	if newStatus, endReason, finalize := DecideLeaveOutcomeForSource(
		source,
		c.Status,
		c.AnsweredAt != nil,
		convKind,
		c.InitiatorID,
		userID,
		remainingJoined,
	); finalize {
		finalized, appErr := finalizeCallInTx(ctx, tx, c.ID, newStatus, endReason)
		if appErr != nil {
			return CallMutationOutcome{}, appErr
		}
		if finalized != nil {
			if err := tx.Commit(ctx); err != nil {
				return CallMutationOutcome{}, apperr.Internal(err.Error())
			}
			return CallMutationOutcome{Kind: CallMutationFinalized, Call: finalized}, nil
		}
	}

	touchSQL := "UPDATE chat_calls SET updated_at = clock_timestamp() WHERE id = $1 RETURNING " + callSelectColumns
	updated, err := scanCallRow(tx.QueryRow(ctx, touchSQL, c.ID))
	if errors.Is(err, pgx.ErrNoRows) {
		updated = c
	} else if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	if err := tx.Commit(ctx); err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	return CallMutationOutcome{Kind: CallMutationUpdated, Call: updated}, nil
}

// EndClient atomically ends a live call on explicit user request (POST /api/chat/calls/{callId}/end).
func EndClient(ctx context.Context, db TxBeginner, callID uuid.UUID) (CallMutationOutcome, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	lockSQL := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 FOR UPDATE"
	c, err := scanCallRow(tx.QueryRow(ctx, lockSQL, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return CallMutationOutcome{Kind: CallMutationNotFound}, nil
	}
	if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	if !IsLiveCallStatus(c.Status) {
		return CallMutationOutcome{Kind: CallMutationAlreadyTerminal, Call: c}, nil
	}

	newStatus, endReason := DecideEndOutcome(c.Status, c.AnsweredAt != nil)
	finalized, appErr := finalizeCallInTx(ctx, tx, c.ID, newStatus, endReason)
	if appErr != nil {
		return CallMutationOutcome{}, appErr
	}
	if err := tx.Commit(ctx); err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	if finalized != nil {
		return CallMutationOutcome{Kind: CallMutationFinalized, Call: finalized}, nil
	}
	return CallMutationOutcome{Kind: CallMutationAlreadyTerminal, Call: c}, nil
}

// FinishFromWebhookClient atomically finishes a live call when LiveKit emits a room_finished webhook.
func FinishFromWebhookClient(
	ctx context.Context,
	db TxBeginner,
	callID uuid.UUID,
) (CallMutationOutcome, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	lockSQL := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 FOR UPDATE"
	c, err := scanCallRow(tx.QueryRow(ctx, lockSQL, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return CallMutationOutcome{Kind: CallMutationNotFound}, nil
	}
	if err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	if !IsLiveCallStatus(c.Status) {
		return CallMutationOutcome{Kind: CallMutationAlreadyTerminal, Call: c}, nil
	}

	newStatus, endReason := "missed", "timeout"
	if c.AnsweredAt != nil || c.Status == "active" {
		newStatus, endReason = "ended", "completed"
	}

	finalized, appErr := finalizeCallInTx(ctx, tx, c.ID, newStatus, endReason)
	if appErr != nil {
		return CallMutationOutcome{}, appErr
	}
	if err := tx.Commit(ctx); err != nil {
		return CallMutationOutcome{}, apperr.Internal(err.Error())
	}
	if finalized != nil {
		return CallMutationOutcome{Kind: CallMutationFinalized, Call: finalized}, nil
	}
	return CallMutationOutcome{Kind: CallMutationAlreadyTerminal, Call: c}, nil
}

// ReapStaleRingingClient atomically reaps a stale "ringing" call only if, after locking the row
// FOR UPDATE, it is still "ringing" and older than ringingTimeoutSecs.
func ReapStaleRingingClient(
	ctx context.Context,
	db TxBeginner,
	callID uuid.UUID,
	ringingTimeoutSecs int64,
) (*ChatCallDoc, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	lockSQL := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 FOR UPDATE"
	c, err := scanCallRow(tx.QueryRow(ctx, lockSQL, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	if !ShouldReapRingingCall(c.Status) {
		return nil, nil
	}

	var one int
	err = tx.QueryRow(
		ctx,
		"SELECT 1 FROM chat_calls "+
			"WHERE id = $1 "+
			"AND status = 'ringing' "+
			"AND started_at < clock_timestamp() - make_interval(secs => $2::double precision)",
		c.ID,
		float64(ringingTimeoutSecs),
	).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	finalized, appErr := finalizeCallInTx(ctx, tx, c.ID, "missed", "timeout")
	if appErr != nil {
		return nil, appErr
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return finalized, nil
}

// ReapStaleEmptyActiveClient atomically reaps a zombie empty "active" call only if, after locking
// the row FOR UPDATE, it is still "active", has zero "joined" participants, and remains older than
// emptyTimeoutSecs.
func ReapStaleEmptyActiveClient(
	ctx context.Context,
	db TxBeginner,
	callID uuid.UUID,
	emptyTimeoutSecs int64,
) (*ChatCallDoc, *apperr.AppError) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer func() { _ = tx.Rollback(ctx) }()

	lockSQL := "SELECT " + callSelectColumns + " FROM chat_calls WHERE id = $1 FOR UPDATE"
	c, err := scanCallRow(tx.QueryRow(ctx, lockSQL, callID))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	joinedCnt, _, appErr := countParticipantsByStateTx(ctx, tx, c.ID)
	if appErr != nil {
		return nil, appErr
	}
	if !ShouldReapEmptyActiveCall(c.Status, joinedCnt) {
		return nil, nil
	}

	var one int
	err = tx.QueryRow(
		ctx,
		"SELECT 1 FROM chat_calls cc "+
			"WHERE cc.id = $1 "+
			"AND cc.status = 'active' "+
			"AND COALESCE( "+
			"(SELECT MAX(p.left_at) FROM chat_call_participants p WHERE p.call_id = cc.id), "+
			"cc.updated_at "+
			") < clock_timestamp() - make_interval(secs => $2::double precision)",
		c.ID,
		float64(emptyTimeoutSecs),
	).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}

	finalized, appErr := finalizeCallInTx(ctx, tx, c.ID, "ended", "empty_timeout")
	if appErr != nil {
		return nil, appErr
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return finalized, nil
}

// ListStaleRingingIDsClient finds up to 50 "ringing" calls older than ringingTimeoutSecs seconds.
func ListStaleRingingIDsClient(
	ctx context.Context,
	q base.DBTX,
	ringingTimeoutSecs int64,
) ([]uuid.UUID, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT id FROM chat_calls "+
			"WHERE status = 'ringing' "+
			"AND started_at < clock_timestamp() - make_interval(secs => $1::double precision) "+
			"ORDER BY started_at ASC "+
			"LIMIT 50",
		float64(ringingTimeoutSecs),
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return ids, nil
}

// ListStaleEmptyActiveIDsClient finds up to 50 zombie "active" calls with zero "joined" participants
// for longer than emptyTimeoutSecs seconds.
func ListStaleEmptyActiveIDsClient(
	ctx context.Context,
	q base.DBTX,
	emptyTimeoutSecs int64,
) ([]uuid.UUID, *apperr.AppError) {
	rows, err := q.Query(
		ctx,
		"SELECT cc.id FROM chat_calls cc "+
			"WHERE cc.status = 'active' "+
			"AND NOT EXISTS ( "+
			"SELECT 1 FROM chat_call_participants p "+
			"WHERE p.call_id = cc.id AND p.state = 'joined' "+
			") "+
			"AND COALESCE( "+
			"(SELECT MAX(p.left_at) FROM chat_call_participants p WHERE p.call_id = cc.id), "+
			"cc.updated_at "+
			") < clock_timestamp() - make_interval(secs => $1::double precision) "+
			"ORDER BY cc.updated_at ASC "+
			"LIMIT 50",
		float64(emptyTimeoutSecs),
	)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	ids := []uuid.UUID{}
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, apperr.Internal(err.Error())
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return ids, nil
}
