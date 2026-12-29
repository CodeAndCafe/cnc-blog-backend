package db

// MinigameGunnySchemaSQL creates the PostgreSQL tables and covering indexes for
// Gunny II: Huyen Thoai Ga idempotently with RFC 9562 UUID v7 defaults.
const MinigameGunnySchemaSQL = `
CREATE TABLE IF NOT EXISTS minigame_gunny_matches (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    room_code TEXT NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('solo_pvp', 'online_pvp', 'boss_raid')),
    map_id TEXT NOT NULL,
    boss_id TEXT NOT NULL DEFAULT '',
    bot_difficulty TEXT NOT NULL DEFAULT 'medium',
    winner_player_type TEXT NOT NULL DEFAULT '',
    winner_player_id UUID NULL,
    winner_name TEXT NOT NULL DEFAULT '',
    total_turns INT NOT NULL DEFAULT 0,
    duration_seconds INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_minigame_gunny_matches_finished
    ON minigame_gunny_matches (finished_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS minigame_gunny_match_players (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    match_id UUID NOT NULL REFERENCES minigame_gunny_matches(id) ON DELETE CASCADE,
    player_type TEXT NOT NULL CHECK (player_type IN ('user', 'guest', 'bot')),
    player_id UUID NULL,
    display_name TEXT NOT NULL,
    team INT NOT NULL DEFAULT 1,
    weapon_id TEXT NOT NULL DEFAULT 'luudan',
    avatar_id TEXT NOT NULL DEFAULT 'knight',
    placement INT NOT NULL,
    damage_dealt INT NOT NULL DEFAULT 0,
    kills INT NOT NULL DEFAULT 0,
    pit_kos INT NOT NULL DEFAULT 0,
    boss_killed BOOLEAN NOT NULL DEFAULT FALSE,
    score INT NOT NULL DEFAULT 0,
    elo_delta INT NOT NULL DEFAULT 0,
    is_bot BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_minigame_gunny_match_players_match
    ON minigame_gunny_match_players (match_id, placement ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_gunny_match_players_player
    ON minigame_gunny_match_players (player_type, player_id, created_at DESC)
    WHERE player_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS minigame_gunny_leaderboard (
    player_type TEXT NOT NULL CHECK (player_type IN ('user', 'guest')),
    player_id UUID NOT NULL,
    display_name TEXT NOT NULL,
    username TEXT NOT NULL DEFAULT '',
    avatar_url TEXT NOT NULL DEFAULT '',
    avatar_seed TEXT NOT NULL DEFAULT '',
    elo_rating INT NOT NULL DEFAULT 1200,
    games_played INT NOT NULL DEFAULT 0,
    wins INT NOT NULL DEFAULT 0,
    boss_clears INT NOT NULL DEFAULT 0,
    total_damage BIGINT NOT NULL DEFAULT 0,
    pit_kos INT NOT NULL DEFAULT 0,
    best_hit INT NOT NULL DEFAULT 0,
    best_score INT NOT NULL DEFAULT 0,
    last_played_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (player_type, player_id)
);

CREATE INDEX IF NOT EXISTS idx_minigame_gunny_lb_elo
    ON minigame_gunny_leaderboard (elo_rating DESC, best_score DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_gunny_lb_wins
    ON minigame_gunny_leaderboard (wins DESC, elo_rating DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_gunny_lb_boss_clears
    ON minigame_gunny_leaderboard (boss_clears DESC, elo_rating DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_gunny_lb_pit_kos
    ON minigame_gunny_leaderboard (pit_kos DESC, elo_rating DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_gunny_lb_type_elo
    ON minigame_gunny_leaderboard (player_type, elo_rating DESC, best_score DESC, player_id ASC);

ALTER TABLE minigame_gunny_matches ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE minigame_gunny_match_players ALTER COLUMN id SET DEFAULT cnc_uuidv7();
`
