// Package call provides PostgreSQL chat_calls and chat_call_participants models, viewer-tailored
// camelCase JSON DTOs, atomic state transitions, and Vietnamese call summary formatting ported
// from rust/app/src/units/util/models/call.rs.
package call

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/livekit"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/chat"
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
