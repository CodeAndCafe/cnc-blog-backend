package db

// MinigameSchemaSQL creates the PostgreSQL tables and covering indexes for the
// Mini Game platform ("Ai La Ty Phu?" / Vietnamese Monopoly) idempotently with
// RFC 9562 UUID v7 defaults.
const MinigameSchemaSQL = `
CREATE TABLE IF NOT EXISTS minigame_guest_profiles (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    display_name TEXT NOT NULL,
    avatar_seed TEXT NOT NULL,
    claimed_by_user_id UUID NULL REFERENCES users(id) ON DELETE SET NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_minigame_guest_profiles_claimed
    ON minigame_guest_profiles (claimed_by_user_id)
    WHERE claimed_by_user_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS minigame_monopoly_matches (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    room_code TEXT NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('solo_ai', 'online', 'online_pvp', 'online_mixed')),
    rule_mode TEXT NOT NULL CHECK (rule_mode IN ('official', 'house')),
    bot_difficulty TEXT NOT NULL DEFAULT 'medium',
    rules_json JSONB NOT NULL DEFAULT '{}'::jsonb,
    winner_player_type TEXT NOT NULL DEFAULT '',
    winner_player_id UUID NULL,
    winner_name TEXT NOT NULL DEFAULT '',
    total_turns INT NOT NULL DEFAULT 0,
    duration_seconds INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_minigame_monopoly_matches_finished
    ON minigame_monopoly_matches (finished_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS minigame_monopoly_match_players (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    match_id UUID NOT NULL REFERENCES minigame_monopoly_matches(id) ON DELETE CASCADE,
    player_type TEXT NOT NULL CHECK (player_type IN ('user', 'guest', 'bot')),
    player_id UUID NULL,
    display_name TEXT NOT NULL,
    token_id TEXT NOT NULL DEFAULT 'nonla',
    placement INT NOT NULL,
    net_worth INT NOT NULL DEFAULT 0,
    final_cash INT NOT NULL DEFAULT 0,
    properties_owned INT NOT NULL DEFAULT 0,
    monopolies_count INT NOT NULL DEFAULT 0,
    bankruptcies_inflicted INT NOT NULL DEFAULT 0,
    score INT NOT NULL DEFAULT 0,
    elo_delta INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_minigame_monopoly_match_players_match
    ON minigame_monopoly_match_players (match_id, placement ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_monopoly_match_players_player
    ON minigame_monopoly_match_players (player_type, player_id, created_at DESC)
    WHERE player_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS minigame_monopoly_leaderboard (
    player_type TEXT NOT NULL CHECK (player_type IN ('user', 'guest')),
    player_id UUID NOT NULL,
    display_name TEXT NOT NULL,
    username TEXT NOT NULL DEFAULT '',
    avatar_url TEXT NOT NULL DEFAULT '',
    avatar_seed TEXT NOT NULL DEFAULT '',
    elo INT NOT NULL DEFAULT 1200,
    best_score INT NOT NULL DEFAULT 0,
    total_score BIGINT NOT NULL DEFAULT 0,
    games_played INT NOT NULL DEFAULT 0,
    official_games_played INT NOT NULL DEFAULT 0,
    wins INT NOT NULL DEFAULT 0,
    peak_net_worth INT NOT NULL DEFAULT 0,
    bankruptcies_inflicted INT NOT NULL DEFAULT 0,
    best_turn_win INT NULL,
    last_played_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (player_type, player_id)
);

CREATE INDEX IF NOT EXISTS idx_minigame_lb_elo
    ON minigame_monopoly_leaderboard (elo DESC, best_score DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_lb_best_score
    ON minigame_monopoly_leaderboard (best_score DESC, elo DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_lb_wins
    ON minigame_monopoly_leaderboard (wins DESC, elo DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_lb_peak_net_worth
    ON minigame_monopoly_leaderboard (peak_net_worth DESC, elo DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_lb_type_elo
    ON minigame_monopoly_leaderboard (player_type, elo DESC, best_score DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_lb_type_best_score
    ON minigame_monopoly_leaderboard (player_type, best_score DESC, elo DESC, player_id ASC);

ALTER TABLE minigame_guest_profiles ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE minigame_monopoly_matches ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE minigame_monopoly_match_players ALTER COLUMN id SET DEFAULT cnc_uuidv7();
`
