package db

// MinigameKittensSchemaSQL creates the PostgreSQL tables and covering indexes for
// Exploding Kittens Studio-HD idempotently with RFC 9562 UUID v7 defaults.
const MinigameKittensSchemaSQL = `
CREATE TABLE IF NOT EXISTS minigame_kittens_matches (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    room_code TEXT NOT NULL,
    mode TEXT NOT NULL CHECK (mode IN ('classic', 'imploding', 'chaos')),
    status TEXT NOT NULL DEFAULT 'finished' CHECK (status IN ('finished', 'aborted')),
    turns_played INT NOT NULL DEFAULT 0,
    nopes_played INT NOT NULL DEFAULT 0,
    defuses_used INT NOT NULL DEFAULT 0,
    winner_player_type TEXT NOT NULL DEFAULT '',
    winner_player_id UUID NULL,
    winner_name TEXT NOT NULL DEFAULT '',
    duration_sec INT NOT NULL DEFAULT 0,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    finished_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_minigame_kittens_matches_finished
    ON minigame_kittens_matches (finished_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS minigame_kittens_match_players (
    id UUID PRIMARY KEY DEFAULT cnc_uuidv7(),
    match_id UUID NOT NULL REFERENCES minigame_kittens_matches(id) ON DELETE CASCADE,
    seat_index INT NOT NULL DEFAULT 0,
    player_type TEXT NOT NULL CHECK (player_type IN ('user', 'guest', 'bot')),
    player_id UUID NULL,
    display_name TEXT NOT NULL,
    avatar_id TEXT NOT NULL DEFAULT 'bomber',
    is_ai BOOLEAN NOT NULL DEFAULT FALSE,
    ai_difficulty TEXT NOT NULL DEFAULT '',
    final_rank INT NOT NULL,
    survived BOOLEAN NOT NULL DEFAULT FALSE,
    defuses_used INT NOT NULL DEFAULT 0,
    nopes_played INT NOT NULL DEFAULT 0,
    combos_played INT NOT NULL DEFAULT 0,
    cards_drawn INT NOT NULL DEFAULT 0,
    eliminated_by TEXT NOT NULL DEFAULT '',
    elo_before INT NOT NULL DEFAULT 1200,
    elo_after INT NOT NULL DEFAULT 1200,
    elo_delta INT NOT NULL DEFAULT 0,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_minigame_kittens_match_players_match
    ON minigame_kittens_match_players (match_id, final_rank ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_kittens_match_players_player
    ON minigame_kittens_match_players (player_type, player_id, created_at DESC)
    WHERE player_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS minigame_kittens_leaderboard (
    player_type TEXT NOT NULL CHECK (player_type IN ('user', 'guest')),
    player_id UUID NOT NULL,
    display_name TEXT NOT NULL,
    username TEXT NOT NULL DEFAULT '',
    avatar_seed TEXT NOT NULL DEFAULT '',
    avatar_url TEXT NOT NULL DEFAULT '',
    elo_rating INT NOT NULL DEFAULT 1200,
    peak_elo INT NOT NULL DEFAULT 1200,
    matches_played INT NOT NULL DEFAULT 0,
    wins INT NOT NULL DEFAULT 0,
    losses INT NOT NULL DEFAULT 0,
    classic_wins INT NOT NULL DEFAULT 0,
    imploding_wins INT NOT NULL DEFAULT 0,
    chaos_wins INT NOT NULL DEFAULT 0,
    defuses_used INT NOT NULL DEFAULT 0,
    nopes_played INT NOT NULL DEFAULT 0,
    combos_played INT NOT NULL DEFAULT 0,
    current_streak INT NOT NULL DEFAULT 0,
    best_streak INT NOT NULL DEFAULT 0,
    last_played_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (player_type, player_id)
);

CREATE INDEX IF NOT EXISTS idx_minigame_kittens_lb_elo
    ON minigame_kittens_leaderboard (elo_rating DESC, wins DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_kittens_lb_wins
    ON minigame_kittens_leaderboard (wins DESC, elo_rating DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_kittens_lb_chaos_wins
    ON minigame_kittens_leaderboard (chaos_wins DESC, elo_rating DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_kittens_lb_defuses_used
    ON minigame_kittens_leaderboard (defuses_used DESC, elo_rating DESC, player_id ASC);

CREATE INDEX IF NOT EXISTS idx_minigame_kittens_lb_type_elo
    ON minigame_kittens_leaderboard (player_type, elo_rating DESC, wins DESC, player_id ASC);

ALTER TABLE minigame_kittens_matches ALTER COLUMN id SET DEFAULT cnc_uuidv7();
ALTER TABLE minigame_kittens_match_players ALTER COLUMN id SET DEFAULT cnc_uuidv7();
`
