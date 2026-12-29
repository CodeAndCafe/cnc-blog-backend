package minigame

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

// LookupUnoPlayerStats batch-fetches current ELO ratings and matches played from minigame_uno_leaderboard.
func LookupUnoPlayerStats(ctx context.Context, q base.DBTX, keys []PlayerKey) map[PlayerKey]UnoPlayerStats {
	out := make(map[PlayerKey]UnoPlayerStats, len(keys))
	if q == nil || len(keys) == 0 {
		return out
	}
	ids := make([]uuid.UUID, 0, len(keys))
	for _, k := range keys {
		if k.PlayerID != uuid.Nil {
			ids = append(ids, k.PlayerID)
		}
	}
	if len(ids) == 0 {
		return out
	}
	rows, err := q.Query(
		ctx,
		`SELECT player_type, player_id, elo_rating, matches_played
		 FROM minigame_uno_leaderboard
		 WHERE player_id = ANY($1)`,
		ids,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var pt string
		var pid uuid.UUID
		var elo, played int
		if rows.Scan(&pt, &pid, &elo, &played) == nil {
			out[PlayerKey{PlayerType: pt, PlayerID: pid}] = UnoPlayerStats{
				EloRating:     elo,
				MatchesPlayed: played,
			}
		}
	}
	return out
}

// LookupUnoPlayerELOs batch-fetches current ELO ratings from minigame_uno_leaderboard.
func LookupUnoPlayerELOs(ctx context.Context, q base.DBTX, keys []PlayerKey) map[PlayerKey]int {
	stats := LookupUnoPlayerStats(ctx, q, keys)
	out := make(map[PlayerKey]int, len(stats))
	for k, v := range stats {
		out[k] = v.EloRating
	}
	return out
}

// RecordCompletedUnoMatch persists a finished UNO match, all player results, and
// atomically upserts minigame_uno_leaderboard for every human (registered user or guest).
func RecordCompletedUnoMatch(ctx context.Context, pool *pgxpool.Pool, rec UnoMatchRecordInput) *apperr.AppError {
	if pool == nil {
		return nil
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return apperr.FromError(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rulesRaw := rec.RulesJSON
	if len(rulesRaw) == 0 {
		rulesRaw = []byte("{}")
	}
	status := rec.Status
	if status != "aborted" {
		status = "finished"
	}
	rounds := rec.RoundsPlayed
	if rounds < 1 {
		rounds = 1
	}

	tag, err := tx.Exec(
		ctx,
		`INSERT INTO minigame_uno_matches (
		     id, room_code, mode, rules_json, status,
		     rounds_played, turns_played,
		     winner_player_type, winner_player_id, winner_name,
		     winning_score, duration_sec, started_at, finished_at, created_at
		 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $14)
		 ON CONFLICT (id) DO NOTHING`,
		rec.MatchID, rec.RoomCode, rec.Mode, rulesRaw, status,
		rounds, rec.TurnsPlayed,
		rec.WinnerPlayerType, rec.WinnerPlayerID, rec.WinnerName,
		rec.WinningScore, rec.DurationSec, rec.StartedAt.UTC(), rec.FinishedAt.UTC(),
	)
	if err != nil {
		return apperr.FromError(err)
	}
	if tag.RowsAffected() == 0 {
		if err := tx.Commit(ctx); err != nil {
			return apperr.FromError(err)
		}
		return nil
	}

	for _, pl := range rec.Players {
		if _, err := tx.Exec(
			ctx,
			`INSERT INTO minigame_uno_match_players (
			     id, match_id, seat_index, player_type, player_id, display_name,
			     avatar_id, is_ai, ai_difficulty, final_rank, final_score,
			     cards_remaining, cards_played, uno_calls, uno_catches,
			     mercy_eliminated, elo_before, elo_after, elo_delta, created_at
			 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20)`,
			base.GenerateUUID(), rec.MatchID, pl.SeatIndex, pl.PlayerType, pl.PlayerID, pl.DisplayName,
			pl.AvatarID, pl.IsAI, pl.AIDifficulty, pl.FinalRank, pl.FinalScore,
			pl.CardsRemaining, pl.CardsPlayed, pl.UnoCalls, pl.UnoCatches,
			pl.MercyEliminated, pl.EloBefore, pl.EloAfter, pl.EloDelta, rec.FinishedAt.UTC(),
		); err != nil {
			return apperr.FromError(err)
		}

		if pl.IsAI || (pl.PlayerType != "user" && pl.PlayerType != "guest") || pl.PlayerID == nil || *pl.PlayerID == uuid.Nil {
			continue
		}

		winInc := 0
		lossInc := 1
		classicWin := 0
		partyWin := 0
		noMercyWin := 0
		if pl.FinalRank == 1 {
			winInc = 1
			lossInc = 0
			switch rec.Mode {
			case "classic":
				classicWin = 1
			case "party":
				partyWin = 1
			case "no_mercy":
				noMercyWin = 1
			}
		}

		initialELO := pl.EloAfter
		if initialELO <= 0 {
			initialELO = 1200 + pl.EloDelta
		}
		if initialELO < 100 {
			initialELO = 100
		}
		initialPeak := initialELO
		if initialPeak < 1200 {
			initialPeak = 1200
		}
		bestRound := pl.BestRoundScore
		if bestRound < pl.FinalScore {
			bestRound = pl.FinalScore
		}

		if _, err := tx.Exec(
			ctx,
			`INSERT INTO minigame_uno_leaderboard (
			     player_type, player_id, display_name, username, avatar_seed, avatar_url,
			     elo_rating, peak_elo, matches_played, wins, losses,
			     classic_wins, party_wins, no_mercy_wins,
			     uno_catches, mercy_kos, best_round_score, total_points,
			     current_streak, best_streak, last_played_at, updated_at
			 ) VALUES (
			     $1, $2, $3, $4, $5, $6,
			     $7, $8, 1, $9, $10,
			     $11, $12, $13,
			     $14, $15, $16, $17,
			     $9, $9, $18, NOW()
			 )
			 ON CONFLICT (player_type, player_id) DO UPDATE SET
			     display_name = EXCLUDED.display_name,
			     username = CASE WHEN EXCLUDED.username <> '' THEN EXCLUDED.username ELSE minigame_uno_leaderboard.username END,
			     avatar_seed = CASE WHEN EXCLUDED.avatar_seed <> '' THEN EXCLUDED.avatar_seed ELSE minigame_uno_leaderboard.avatar_seed END,
			     avatar_url = CASE WHEN EXCLUDED.avatar_url <> '' THEN EXCLUDED.avatar_url ELSE minigame_uno_leaderboard.avatar_url END,
			     elo_rating = GREATEST(100, minigame_uno_leaderboard.elo_rating + $19),
			     peak_elo = GREATEST(minigame_uno_leaderboard.peak_elo, GREATEST(100, minigame_uno_leaderboard.elo_rating + $19)),
			     matches_played = minigame_uno_leaderboard.matches_played + 1,
			     wins = minigame_uno_leaderboard.wins + EXCLUDED.wins,
			     losses = minigame_uno_leaderboard.losses + EXCLUDED.losses,
			     classic_wins = minigame_uno_leaderboard.classic_wins + EXCLUDED.classic_wins,
			     party_wins = minigame_uno_leaderboard.party_wins + EXCLUDED.party_wins,
			     no_mercy_wins = minigame_uno_leaderboard.no_mercy_wins + EXCLUDED.no_mercy_wins,
			     uno_catches = minigame_uno_leaderboard.uno_catches + EXCLUDED.uno_catches,
			     mercy_kos = minigame_uno_leaderboard.mercy_kos + EXCLUDED.mercy_kos,
			     best_round_score = GREATEST(minigame_uno_leaderboard.best_round_score, EXCLUDED.best_round_score),
			     total_points = minigame_uno_leaderboard.total_points + EXCLUDED.total_points,
			     current_streak = CASE WHEN EXCLUDED.wins > 0 THEN minigame_uno_leaderboard.current_streak + 1 ELSE 0 END,
			     best_streak = GREATEST(
			         minigame_uno_leaderboard.best_streak,
			         CASE WHEN EXCLUDED.wins > 0 THEN minigame_uno_leaderboard.current_streak + 1 ELSE 0 END
			     ),
			     last_played_at = EXCLUDED.last_played_at,
			     updated_at = NOW()`,
			pl.PlayerType, *pl.PlayerID, pl.DisplayName, pl.Username, pl.AvatarSeed, pl.AvatarURL,
			initialELO, initialPeak, winInc, lossInc,
			classicWin, partyWin, noMercyWin,
			pl.UnoCatches, pl.MercyKOs, bestRound, int64(pl.FinalScore),
			rec.FinishedAt.UTC(), pl.EloDelta,
		); err != nil {
			return apperr.FromError(err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return apperr.FromError(err)
	}
	return nil
}

// claimUnoGuestInTx atomically reassigns UNO match rows and merges UNO leaderboard stats
// inside the parent ClaimGuestProfileToUser transaction.
func claimUnoGuestInTx(
	ctx context.Context,
	tx pgx.Tx,
	guestID, userID uuid.UUID,
	username, displayName, avatarURL string,
) (int, error) {
	unoTag, err := tx.Exec(
		ctx,
		`UPDATE minigame_uno_match_players
		 SET player_type = 'user', player_id = $1, display_name = $2
		 WHERE player_type = 'guest' AND player_id = $3`,
		userID, displayName, guestID,
	)
	if err != nil {
		return 0, err
	}
	unoMerged := int(unoTag.RowsAffected())

	if _, err := tx.Exec(
		ctx,
		`UPDATE minigame_uno_matches
		 SET winner_player_type = 'user', winner_player_id = $1, winner_name = $2
		 WHERE winner_player_type = 'guest' AND winner_player_id = $3`,
		userID, displayName, guestID,
	); err != nil {
		return 0, err
	}

	var (
		uELO, uPeak, uMatches, uWins, uLosses             int
		uClassic, uParty, uNoMercy, uCatches, uMercyKOs   int
		uBestRound, uCurStreak, uBestStreak               int
		uTotalPoints                                      int64
		uLastPlayed                                       time.Time
	)
	ulbErr := tx.QueryRow(
		ctx,
		`SELECT elo_rating, peak_elo, matches_played, wins, losses,
		        classic_wins, party_wins, no_mercy_wins, uno_catches, mercy_kos,
		        best_round_score, total_points, current_streak, best_streak, last_played_at
		 FROM minigame_uno_leaderboard
		 WHERE player_type = 'guest' AND player_id = $1 FOR UPDATE`,
		guestID,
	).Scan(
		&uELO, &uPeak, &uMatches, &uWins, &uLosses,
		&uClassic, &uParty, &uNoMercy, &uCatches, &uMercyKOs,
		&uBestRound, &uTotalPoints, &uCurStreak, &uBestStreak, &uLastPlayed,
	)
	if ulbErr == nil {
		if unoMerged < uMatches {
			unoMerged = uMatches
		}
		_, err = tx.Exec(
			ctx,
			`INSERT INTO minigame_uno_leaderboard (
			     player_type, player_id, display_name, username, avatar_seed, avatar_url,
			     elo_rating, peak_elo, matches_played, wins, losses,
			     classic_wins, party_wins, no_mercy_wins, uno_catches, mercy_kos,
			     best_round_score, total_points, current_streak, best_streak, last_played_at, updated_at
			 ) VALUES (
			     'user', $1, $2, $3, '', $4,
			     $5, $6, $7, $8, $9,
			     $10, $11, $12, $13, $14,
			     $15, $16, $17, $18, $19, NOW()
			 )
			 ON CONFLICT (player_type, player_id) DO UPDATE SET
			     display_name = EXCLUDED.display_name,
			     username = EXCLUDED.username,
			     avatar_url = CASE WHEN EXCLUDED.avatar_url <> '' THEN EXCLUDED.avatar_url ELSE minigame_uno_leaderboard.avatar_url END,
			     elo_rating = GREATEST(minigame_uno_leaderboard.elo_rating, EXCLUDED.elo_rating),
			     peak_elo = GREATEST(minigame_uno_leaderboard.peak_elo, EXCLUDED.peak_elo),
			     matches_played = minigame_uno_leaderboard.matches_played + EXCLUDED.matches_played,
			     wins = minigame_uno_leaderboard.wins + EXCLUDED.wins,
			     losses = minigame_uno_leaderboard.losses + EXCLUDED.losses,
			     classic_wins = minigame_uno_leaderboard.classic_wins + EXCLUDED.classic_wins,
			     party_wins = minigame_uno_leaderboard.party_wins + EXCLUDED.party_wins,
			     no_mercy_wins = minigame_uno_leaderboard.no_mercy_wins + EXCLUDED.no_mercy_wins,
			     uno_catches = minigame_uno_leaderboard.uno_catches + EXCLUDED.uno_catches,
			     mercy_kos = minigame_uno_leaderboard.mercy_kos + EXCLUDED.mercy_kos,
			     best_round_score = GREATEST(minigame_uno_leaderboard.best_round_score, EXCLUDED.best_round_score),
			     total_points = minigame_uno_leaderboard.total_points + EXCLUDED.total_points,
			     current_streak = CASE
			         WHEN EXCLUDED.last_played_at > minigame_uno_leaderboard.last_played_at THEN EXCLUDED.current_streak
			         ELSE minigame_uno_leaderboard.current_streak
			     END,
			     best_streak = GREATEST(minigame_uno_leaderboard.best_streak, EXCLUDED.best_streak),
			     last_played_at = GREATEST(minigame_uno_leaderboard.last_played_at, EXCLUDED.last_played_at),
			     updated_at = NOW()`,
			userID, displayName, username, avatarURL,
			uELO, uPeak, uMatches, uWins, uLosses,
			uClassic, uParty, uNoMercy, uCatches, uMercyKOs,
			uBestRound, uTotalPoints, uCurStreak, uBestStreak, uLastPlayed,
		)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(
			ctx,
			`DELETE FROM minigame_uno_leaderboard WHERE player_type = 'guest' AND player_id = $1`,
			guestID,
		); err != nil {
			return 0, err
		}
	} else if !errors.Is(ulbErr, pgx.ErrNoRows) {
		return 0, ulbErr
	}
	return unoMerged, nil
}

func escapeLikePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
}

func unoLeaderboardWhereAndOrder(params UnoLeaderboardQuery, argStart int) (whereClause string, orderClause string, args []any) {
	whereParts := []string{"matches_played > 0"}
	switch params.Filter {
	case "member":
		whereParts = append(whereParts, "player_type = 'user'")
	case "guest":
		whereParts = append(whereParts, "player_type = 'guest'")
	}
	switch params.Mode {
	case "classic":
		whereParts = append(whereParts, "classic_wins > 0")
	case "party":
		whereParts = append(whereParts, "party_wins > 0")
	case "no_mercy":
		whereParts = append(whereParts, "no_mercy_wins > 0")
	}
	if params.Search != "" {
		whereParts = append(whereParts, fmt.Sprintf("(display_name ILIKE $%d ESCAPE '\\' OR username ILIKE $%d ESCAPE '\\')", argStart, argStart))
		args = append(args, escapeLikePattern(params.Search))
	}
	whereClause = strings.Join(whereParts, " AND ")

	switch params.Sort {
	case "wins":
		orderClause = "wins DESC, elo_rating DESC, player_id ASC"
	case "no_mercy_wins":
		orderClause = "no_mercy_wins DESC, elo_rating DESC, player_id ASC"
	case "uno_catches":
		orderClause = "uno_catches DESC, elo_rating DESC, player_id ASC"
	case "best_round_score":
		orderClause = "best_round_score DESC, elo_rating DESC, player_id ASC"
	case "best_streak":
		orderClause = "best_streak DESC, elo_rating DESC, player_id ASC"
	default:
		orderClause = "elo_rating DESC, best_round_score DESC, player_id ASC"
	}
	return whereClause, orderClause, args
}

func scanUnoLeaderboardRow(row pgx.Row, rank int) (UnoLeaderboardEntry, error) {
	var (
		e          UnoLeaderboardEntry
		pid        uuid.UUID
		username   string
		avatarSeed string
		avatarURL  string
		lastPlayed *time.Time
	)
	err := row.Scan(
		&e.PlayerType, &pid, &e.DisplayName, &username, &avatarSeed, &avatarURL,
		&e.EloRating, &e.PeakElo, &e.MatchesPlayed, &e.Wins, &e.Losses,
		&e.ClassicWins, &e.PartyWins, &e.NoMercyWins,
		&e.UnoCatches, &e.MercyKOs, &e.BestRoundScore, &e.TotalPoints,
		&e.CurrentStreak, &e.BestStreak, &lastPlayed,
	)
	if err != nil {
		return UnoLeaderboardEntry{}, err
	}
	e.Rank = rank
	e.PlayerID = pid.String()
	if username != "" {
		u := username
		e.Username = &u
	}
	if avatarURL != "" {
		a := avatarURL
		e.AvatarURL = &a
	}
	if avatarSeed != "" {
		s := avatarSeed
		e.AvatarSeed = &s
	}
	if lastPlayed != nil {
		formatted := base.FormatJSISO(lastPlayed.UTC())
		e.LastPlayedAt = &formatted
	}
	e.WinRate = computeWinRate(e.Wins, e.MatchesPlayed)
	return e, nil
}

// QueryUnoLeaderboard returns a paginated, filtered, mode-scoped, searchable UNO leaderboard page.
func QueryUnoLeaderboard(ctx context.Context, q base.DBTX, rawParams UnoLeaderboardQuery) (UnoLeaderboardPage, *apperr.AppError) {
	params := rawParams.Normalize()
	page := UnoLeaderboardPage{
		Entries: []UnoLeaderboardEntry{},
		Limit:   params.Limit,
		Offset:  params.Offset,
		Filter:  params.Filter,
		Mode:    params.Mode,
		Sort:    params.Sort,
		Search:  params.Search,
	}
	if q == nil {
		return page, nil
	}

	whereCount, _, countArgs := unoLeaderboardWhereAndOrder(params, 1)
	if err := q.QueryRow(
		ctx,
		"SELECT COUNT(*) FROM minigame_uno_leaderboard WHERE "+whereCount,
		countArgs...,
	).Scan(&page.Total); err != nil {
		return page, apperr.FromError(err)
	}
	if page.Total == 0 {
		return page, nil
	}

	whereList, orderClause, filterArgs := unoLeaderboardWhereAndOrder(params, 3)
	queryArgs := append([]any{params.Limit, params.Offset}, filterArgs...)
	sql := fmt.Sprintf(
		`SELECT player_type, player_id, display_name, username, avatar_seed, avatar_url,
		        elo_rating, peak_elo, matches_played, wins, losses,
		        classic_wins, party_wins, no_mercy_wins,
		        uno_catches, mercy_kos, best_round_score, total_points,
		        current_streak, best_streak, last_played_at
		 FROM minigame_uno_leaderboard
		 WHERE %s
		 ORDER BY %s
		 LIMIT $1 OFFSET $2`,
		whereList, orderClause,
	)
	rows, err := q.Query(ctx, sql, queryArgs...)
	if err != nil {
		return page, apperr.FromError(err)
	}
	defer rows.Close()

	idx := 0
	for rows.Next() {
		entry, scanErr := scanUnoLeaderboardRow(rows, params.Offset+idx+1)
		if scanErr != nil {
			return page, apperr.FromError(scanErr)
		}
		page.Entries = append(page.Entries, entry)
		idx++
	}
	if err := rows.Err(); err != nil {
		return page, apperr.FromError(err)
	}
	return page, nil
}

// QueryMyUnoLeaderboardEntry fetches the viewer's own UNO leaderboard entry and exact rank.
func QueryMyUnoLeaderboardEntry(
	ctx context.Context,
	q base.DBTX,
	rawParams UnoLeaderboardQuery,
	playerType string,
	playerID uuid.UUID,
) (*UnoLeaderboardEntry, *apperr.AppError) {
	if q == nil || playerID == uuid.Nil || (playerType != "user" && playerType != "guest") {
		return nil, nil
	}
	params := rawParams.Normalize()
	if params.Filter == "member" && playerType != "user" {
		return nil, nil
	}
	if params.Filter == "guest" && playerType != "guest" {
		return nil, nil
	}

	row := q.QueryRow(
		ctx,
		`SELECT player_type, player_id, display_name, username, avatar_seed, avatar_url,
		        elo_rating, peak_elo, matches_played, wins, losses,
		        classic_wins, party_wins, no_mercy_wins,
		        uno_catches, mercy_kos, best_round_score, total_points,
		        current_streak, best_streak, last_played_at
		 FROM minigame_uno_leaderboard
		 WHERE player_type = $1 AND player_id = $2`,
		playerType, playerID,
	)
	entry, err := scanUnoLeaderboardRow(row, 1)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.FromError(err)
	}
	if entry.MatchesPlayed <= 0 {
		return nil, nil
	}
	if params.Mode == "classic" && entry.ClassicWins <= 0 {
		return nil, nil
	}
	if params.Mode == "party" && entry.PartyWins <= 0 {
		return nil, nil
	}
	if params.Mode == "no_mercy" && entry.NoMercyWins <= 0 {
		return nil, nil
	}

	// Compute global rank inside current filter+mode (ignoring search text so viewer sees true standing).
	rankParams := params
	rankParams.Search = ""
	whereClause, _, _ := unoLeaderboardWhereAndOrder(rankParams, 4)

	var rankCond string
	var args []any
	switch params.Sort {
	case "wins":
		rankCond = "(wins > $1 OR (wins = $1 AND elo_rating > $2) OR (wins = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.Wins, entry.EloRating, playerID}
	case "no_mercy_wins":
		rankCond = "(no_mercy_wins > $1 OR (no_mercy_wins = $1 AND elo_rating > $2) OR (no_mercy_wins = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.NoMercyWins, entry.EloRating, playerID}
	case "uno_catches":
		rankCond = "(uno_catches > $1 OR (uno_catches = $1 AND elo_rating > $2) OR (uno_catches = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.UnoCatches, entry.EloRating, playerID}
	case "best_round_score":
		rankCond = "(best_round_score > $1 OR (best_round_score = $1 AND elo_rating > $2) OR (best_round_score = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.BestRoundScore, entry.EloRating, playerID}
	case "best_streak":
		rankCond = "(best_streak > $1 OR (best_streak = $1 AND elo_rating > $2) OR (best_streak = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.BestStreak, entry.EloRating, playerID}
	default:
		rankCond = "(elo_rating > $1 OR (elo_rating = $1 AND best_round_score > $2) OR (elo_rating = $1 AND best_round_score = $2 AND player_id < $3))"
		args = []any{entry.EloRating, entry.BestRoundScore, playerID}
	}

	var rank int
	rankSQL := fmt.Sprintf("SELECT 1 + COUNT(*) FROM minigame_uno_leaderboard WHERE %s AND %s", whereClause, rankCond)
	if rErr := q.QueryRow(ctx, rankSQL, args...).Scan(&rank); rErr == nil {
		entry.Rank = rank
	}
	return &entry, nil
}

// QueryUnoMatchHistory returns recent finished UNO matches for playerType + playerID.
func QueryUnoMatchHistory(
	ctx context.Context,
	q base.DBTX,
	playerType string,
	playerID uuid.UUID,
	limit, offset int,
) ([]UnoMatchHistoryItem, *apperr.AppError) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	out := []UnoMatchHistoryItem{}
	if q == nil || playerID == uuid.Nil || (playerType != "user" && playerType != "guest") {
		return out, nil
	}

	rows, err := q.Query(
		ctx,
		`SELECT m.id, m.room_code, m.mode, m.status, m.rounds_played, m.turns_played,
		        m.winner_name, m.winner_player_type, m.winning_score, m.duration_sec,
		        mp.seat_index, mp.avatar_id, mp.final_rank, mp.final_score,
		        mp.cards_remaining, mp.cards_played, mp.uno_calls, mp.uno_catches,
		        mp.mercy_eliminated, mp.elo_before, mp.elo_after, mp.elo_delta, m.finished_at
		 FROM minigame_uno_match_players mp
		 JOIN minigame_uno_matches m ON m.id = mp.match_id
		 WHERE mp.player_type = $1 AND mp.player_id = $2
		 ORDER BY m.finished_at DESC, m.id DESC
		 LIMIT $3 OFFSET $4`,
		playerType, playerID, limit, offset,
	)
	if err != nil {
		return out, apperr.FromError(err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			item       UnoMatchHistoryItem
			matchID    uuid.UUID
			finishedAt time.Time
		)
		if err := rows.Scan(
			&matchID, &item.RoomCode, &item.Mode, &item.Status, &item.RoundsPlayed, &item.TurnsPlayed,
			&item.WinnerName, &item.WinnerPlayerType, &item.WinningScore, &item.DurationSec,
			&item.SeatIndex, &item.AvatarID, &item.FinalRank, &item.FinalScore,
			&item.CardsRemaining, &item.CardsPlayed, &item.UnoCalls, &item.UnoCatches,
			&item.MercyEliminated, &item.EloBefore, &item.EloAfter, &item.EloDelta, &finishedAt,
		); err != nil {
			return out, apperr.FromError(err)
		}
		item.ID = matchID.String()
		item.MatchID = matchID.String()
		item.Won = item.FinalRank == 1
		item.FinishedAt = base.FormatJSISO(finishedAt.UTC())
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return out, apperr.FromError(err)
	}
	return out, nil
}
