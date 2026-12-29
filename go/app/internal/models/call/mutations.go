package call

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/livekit"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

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
