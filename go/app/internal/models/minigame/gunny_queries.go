package minigame

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

// LookupGunnyPlayerELOs batch-fetches current ELO ratings from minigame_gunny_leaderboard.
func LookupGunnyPlayerELOs(ctx context.Context, q base.DBTX, keys []PlayerKey) map[PlayerKey]int {
	out := make(map[PlayerKey]int, len(keys))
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
		`SELECT player_type, player_id, elo_rating
		 FROM minigame_gunny_leaderboard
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
		var elo int
		if rows.Scan(&pt, &pid, &elo) == nil {
			out[PlayerKey{PlayerType: pt, PlayerID: pid}] = elo
		}
	}
	return out
}

// RecordCompletedGunnyMatch persists a finished Gunny match, all player results, and
// atomically upserts minigame_gunny_leaderboard for every human (registered user or guest).
func RecordCompletedGunnyMatch(ctx context.Context, pool *pgxpool.Pool, rec GunnyMatchRecordInput) *apperr.AppError {
	if pool == nil {
		return nil
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return apperr.FromError(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	tag, err := tx.Exec(
		ctx,
		`INSERT INTO minigame_gunny_matches (
		     id, room_code, mode, map_id, boss_id, bot_difficulty,
		     winner_player_type, winner_player_id, winner_name,
		     total_turns, duration_seconds, created_at, finished_at
		 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		 ON CONFLICT (id) DO NOTHING`,
		rec.MatchID, rec.RoomCode, rec.Mode, rec.MapID, rec.BossID, rec.BotDifficulty,
		rec.WinnerPlayerType, rec.WinnerPlayerID, rec.WinnerName,
		rec.TotalTurns, rec.DurationSeconds, rec.CreatedAt.UTC(), rec.FinishedAt.UTC(),
	)
	if err != nil {
		return apperr.FromError(err)
	}
	if tag.RowsAffected() == 0 {
		// Idempotent replay guard: never double-insert players or double-bump leaderboard.
		if err := tx.Commit(ctx); err != nil {
			return apperr.FromError(err)
		}
		return nil
	}

	for _, pl := range rec.Players {
		if _, err := tx.Exec(
			ctx,
			`INSERT INTO minigame_gunny_match_players (
			     id, match_id, player_type, player_id, display_name,
			     team, weapon_id, avatar_id, placement,
			     damage_dealt, kills, pit_kos, boss_killed,
			     score, elo_delta, is_bot, created_at
			 ) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17)`,
			base.GenerateUUID(), rec.MatchID, pl.PlayerType, pl.PlayerID, pl.DisplayName,
			pl.Team, pl.WeaponID, pl.AvatarID, pl.Placement,
			pl.DamageDealt, pl.Kills, pl.PitKOs, pl.BossKilled,
			pl.Score, pl.EloDelta, pl.IsBot, rec.FinishedAt.UTC(),
		); err != nil {
			return apperr.FromError(err)
		}

		if (pl.PlayerType != "user" && pl.PlayerType != "guest") || pl.PlayerID == nil || *pl.PlayerID == uuid.Nil || pl.IsBot {
			continue
		}

		winInc := 0
		if pl.Placement == 1 {
			winInc = 1
		}
		bossInc := 0
		if pl.BossKilled {
			bossInc = 1
		}
		initialELO := 1200 + pl.EloDelta
		if initialELO < 100 {
			initialELO = 100
		}

		if _, err := tx.Exec(
			ctx,
			`INSERT INTO minigame_gunny_leaderboard (
			     player_type, player_id, display_name, username, avatar_url, avatar_seed,
			     elo_rating, games_played, wins, boss_clears,
			     total_damage, pit_kos, best_hit, best_score, last_played_at, updated_at
			 ) VALUES (
			     $1, $2, $3, $4, $5, $6,
			     $7, 1, $8, $9,
			     $10, $11, $12, $13, $14, NOW()
			 )
			 ON CONFLICT (player_type, player_id) DO UPDATE SET
			     display_name = EXCLUDED.display_name,
			     username = CASE WHEN EXCLUDED.username <> '' THEN EXCLUDED.username ELSE minigame_gunny_leaderboard.username END,
			     avatar_url = CASE WHEN EXCLUDED.avatar_url <> '' THEN EXCLUDED.avatar_url ELSE minigame_gunny_leaderboard.avatar_url END,
			     avatar_seed = CASE WHEN EXCLUDED.avatar_seed <> '' THEN EXCLUDED.avatar_seed ELSE minigame_gunny_leaderboard.avatar_seed END,
			     elo_rating = GREATEST(100, minigame_gunny_leaderboard.elo_rating + $15),
			     games_played = minigame_gunny_leaderboard.games_played + 1,
			     wins = minigame_gunny_leaderboard.wins + EXCLUDED.wins,
			     boss_clears = minigame_gunny_leaderboard.boss_clears + EXCLUDED.boss_clears,
			     total_damage = minigame_gunny_leaderboard.total_damage + EXCLUDED.total_damage,
			     pit_kos = minigame_gunny_leaderboard.pit_kos + EXCLUDED.pit_kos,
			     best_hit = GREATEST(minigame_gunny_leaderboard.best_hit, EXCLUDED.best_hit),
			     best_score = GREATEST(minigame_gunny_leaderboard.best_score, EXCLUDED.best_score),
			     last_played_at = EXCLUDED.last_played_at,
			     updated_at = NOW()`,
			pl.PlayerType, *pl.PlayerID, pl.DisplayName, pl.Username, pl.AvatarURL, pl.AvatarSeed,
			initialELO, winInc, bossInc,
			int64(pl.DamageDealt), pl.PitKOs, pl.BestHit, pl.Score, rec.FinishedAt.UTC(), pl.EloDelta,
		); err != nil {
			return apperr.FromError(err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return apperr.FromError(err)
	}
	return nil
}

func gunnyLeaderboardWhereAndOrder(params GunnyLeaderboardQuery) (whereClause string, orderClause string) {
	whereParts := []string{"games_played > 0"}
	switch params.Filter {
	case "member":
		whereParts = append(whereParts, "player_type = 'user'")
	case "guest":
		whereParts = append(whereParts, "player_type = 'guest'")
	}
	whereClause = whereParts[0]
	for i := 1; i < len(whereParts); i++ {
		whereClause += " AND " + whereParts[i]
	}

	switch params.Sort {
	case "wins":
		orderClause = "wins DESC, elo_rating DESC, player_id ASC"
	case "boss_clears":
		orderClause = "boss_clears DESC, elo_rating DESC, player_id ASC"
	case "pit_kos":
		orderClause = "pit_kos DESC, elo_rating DESC, player_id ASC"
	case "best_score":
		orderClause = "best_score DESC, elo_rating DESC, player_id ASC"
	default:
		orderClause = "elo_rating DESC, best_score DESC, player_id ASC"
	}
	return whereClause, orderClause
}

func scanGunnyLeaderboardRow(row pgx.Row, rank int) (GunnyLeaderboardEntry, error) {
	var (
		e          GunnyLeaderboardEntry
		pid        uuid.UUID
		username   string
		avatarURL  string
		avatarSeed string
		lastPlayed *time.Time
	)
	err := row.Scan(
		&e.PlayerType, &pid, &e.DisplayName, &username, &avatarURL, &avatarSeed,
		&e.EloRating, &e.GamesPlayed, &e.Wins, &e.BossClears,
		&e.TotalDamage, &e.PitKOs, &e.BestHit, &e.BestScore, &lastPlayed,
	)
	if err != nil {
		return GunnyLeaderboardEntry{}, err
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
	e.WinRate = computeWinRate(e.Wins, e.GamesPlayed)
	return e, nil
}

// QueryGunnyLeaderboard returns a paginated, filtered, sorted Gunny leaderboard page.
func QueryGunnyLeaderboard(ctx context.Context, q base.DBTX, rawParams GunnyLeaderboardQuery) (GunnyLeaderboardPage, *apperr.AppError) {
	params := rawParams.Normalize()
	page := GunnyLeaderboardPage{
		Entries: []GunnyLeaderboardEntry{},
		Limit:   params.Limit,
		Offset:  params.Offset,
		Filter:  params.Filter,
		Sort:    params.Sort,
	}
	if q == nil {
		return page, nil
	}

	whereClause, orderClause := gunnyLeaderboardWhereAndOrder(params)
	if err := q.QueryRow(
		ctx,
		"SELECT COUNT(*) FROM minigame_gunny_leaderboard WHERE "+whereClause,
	).Scan(&page.Total); err != nil {
		return page, apperr.FromError(err)
	}
	if page.Total == 0 {
		return page, nil
	}

	sql := fmt.Sprintf(
		`SELECT player_type, player_id, display_name, username, avatar_url, avatar_seed,
		        elo_rating, games_played, wins, boss_clears,
		        total_damage, pit_kos, best_hit, best_score, last_played_at
		 FROM minigame_gunny_leaderboard
		 WHERE %s
		 ORDER BY %s
		 LIMIT $1 OFFSET $2`,
		whereClause, orderClause,
	)
	rows, err := q.Query(ctx, sql, params.Limit, params.Offset)
	if err != nil {
		return page, apperr.FromError(err)
	}
	defer rows.Close()

	idx := 0
	for rows.Next() {
		entry, scanErr := scanGunnyLeaderboardRow(rows, params.Offset+idx+1)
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

// QueryMyGunnyLeaderboardEntry fetches the viewer's own Gunny leaderboard entry and exact rank.
func QueryMyGunnyLeaderboardEntry(
	ctx context.Context,
	q base.DBTX,
	rawParams GunnyLeaderboardQuery,
	playerType string,
	playerID uuid.UUID,
) (*GunnyLeaderboardEntry, *apperr.AppError) {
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
		`SELECT player_type, player_id, display_name, username, avatar_url, avatar_seed,
		        elo_rating, games_played, wins, boss_clears,
		        total_damage, pit_kos, best_hit, best_score, last_played_at
		 FROM minigame_gunny_leaderboard
		 WHERE player_type = $1 AND player_id = $2`,
		playerType, playerID,
	)
	entry, err := scanGunnyLeaderboardRow(row, 1)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.FromError(err)
	}
	if entry.GamesPlayed <= 0 {
		return nil, nil
	}

	whereClause, _ := gunnyLeaderboardWhereAndOrder(params)
	var rankCond string
	var args []any
	switch params.Sort {
	case "wins":
		rankCond = "(wins > $1 OR (wins = $1 AND elo_rating > $2) OR (wins = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.Wins, entry.EloRating, playerID}
	case "boss_clears":
		rankCond = "(boss_clears > $1 OR (boss_clears = $1 AND elo_rating > $2) OR (boss_clears = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.BossClears, entry.EloRating, playerID}
	case "pit_kos":
		rankCond = "(pit_kos > $1 OR (pit_kos = $1 AND elo_rating > $2) OR (pit_kos = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.PitKOs, entry.EloRating, playerID}
	case "best_score":
		rankCond = "(best_score > $1 OR (best_score = $1 AND elo_rating > $2) OR (best_score = $1 AND elo_rating = $2 AND player_id < $3))"
		args = []any{entry.BestScore, entry.EloRating, playerID}
	default:
		rankCond = "(elo_rating > $1 OR (elo_rating = $1 AND best_score > $2) OR (elo_rating = $1 AND best_score = $2 AND player_id < $3))"
		args = []any{entry.EloRating, entry.BestScore, playerID}
	}

	var rank int
	rankSQL := fmt.Sprintf("SELECT 1 + COUNT(*) FROM minigame_gunny_leaderboard WHERE %s AND %s", whereClause, rankCond)
	if rErr := q.QueryRow(ctx, rankSQL, args...).Scan(&rank); rErr == nil {
		entry.Rank = rank
	}
	return &entry, nil
}

// QueryGunnyMatchHistory returns recent finished Gunny matches for playerType + playerID.
func QueryGunnyMatchHistory(
	ctx context.Context,
	q base.DBTX,
	playerType string,
	playerID uuid.UUID,
	limit, offset int,
) ([]GunnyMatchHistoryItem, *apperr.AppError) {
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	out := []GunnyMatchHistoryItem{}
	if q == nil || playerID == uuid.Nil || (playerType != "user" && playerType != "guest") {
		return out, nil
	}

	rows, err := q.Query(
		ctx,
		`SELECT m.id, m.room_code, m.mode, m.map_id, m.boss_id, m.bot_difficulty,
		        m.winner_name, m.winner_player_type, m.total_turns, m.duration_seconds,
		        mp.team, mp.weapon_id, mp.avatar_id, mp.placement,
		        mp.damage_dealt, mp.kills, mp.pit_kos, mp.boss_killed,
		        mp.score, mp.elo_delta, m.finished_at
		 FROM minigame_gunny_match_players mp
		 JOIN minigame_gunny_matches m ON m.id = mp.match_id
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
			item       GunnyMatchHistoryItem
			matchID    uuid.UUID
			bossID     string
			botDiff    string
			finishedAt time.Time
		)
		if err := rows.Scan(
			&matchID, &item.RoomCode, &item.Mode, &item.MapID, &bossID, &botDiff,
			&item.WinnerName, &item.WinnerPlayerType, &item.TotalTurns, &item.DurationSeconds,
			&item.Team, &item.WeaponID, &item.AvatarID, &item.Placement,
			&item.DamageDealt, &item.Kills, &item.PitKOs, &item.BossKilled,
			&item.Score, &item.EloDelta, &finishedAt,
		); err != nil {
			return out, apperr.FromError(err)
		}
		item.ID = matchID.String()
		item.MatchID = matchID.String()
		item.Won = item.Placement == 1
		if bossID != "" {
			b := bossID
			item.BossID = &b
		}
		if botDiff != "" {
			bd := botDiff
			item.BotDifficulty = &bd
		}
		item.FinishedAt = base.FormatJSISO(finishedAt.UTC())
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return out, apperr.FromError(err)
	}
	return out, nil
}
