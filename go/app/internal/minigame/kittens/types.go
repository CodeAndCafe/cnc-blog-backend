// Package kittens implements the pure, deterministic server-authoritative game engine
// for Exploding Kittens Studio-HD (Meo No Dai Chien HD) supporting Classic, Imploding,
// and Streaking & Chaos Pro modes for 2 to 5 players.
package kittens

import "errors"

// Mode identifies the Exploding Kittens deck and ruleset preset.
type Mode string

const (
	ModeClassic   Mode = "classic"
	ModeImploding Mode = "imploding"
	ModeChaos     Mode = "chaos"
)

// CardCode identifies every distinct card type across Classic, Imploding, and Chaos decks.
type CardCode string

const (
	CodeExplodingKitten CardCode = "exploding_kitten"
	CodeImplodingKitten CardCode = "imploding_kitten"
	CodeDefuse          CardCode = "defuse"
	CodeNope            CardCode = "nope"
	CodeAttack          CardCode = "attack"
	CodeTargetedAttack  CardCode = "targeted_attack"
	CodeSkip            CardCode = "skip"
	CodeSuperSkip       CardCode = "super_skip"
	CodeReverse         CardCode = "reverse"
	CodeFavor           CardCode = "favor"
	CodeShuffle         CardCode = "shuffle"
	CodeSeeFuture       CardCode = "see_future"
	CodeAlterFuture     CardCode = "alter_future"
	CodeDrawBottom      CardCode = "draw_bottom"
	CodeSwapTopBottom   CardCode = "swap_top_bottom"
	CodeBury            CardCode = "bury"
	CodeCatomicBomb     CardCode = "catomic_bomb"
	CodeCurseCatButt    CardCode = "curse_cat_butt"
	CodeStreakingKitten CardCode = "streaking_kitten"
	CodeFeralCat        CardCode = "feral_cat"
	CodeTacocat         CardCode = "tacocat"
	CodeCatermelon      CardCode = "catermelon"
	CodeHairyPotato     CardCode = "hairy_potato"
	CodeBeardCat        CardCode = "beard_cat"
	CodeRainbowRalph    CardCode = "rainbow_ralph"
	CodeBlind           CardCode = "blind"
)

// CardCategory groups cards by functional role.
type CardCategory string

const (
	CategoryHazard    CardCategory = "hazard"
	CategoryDefense   CardCategory = "defense"
	CategoryInterrupt CardCategory = "interrupt"
	CategoryAction    CardCategory = "action"
	CategoryPassive   CardCategory = "passive"
	CategoryCat       CardCategory = "cat"
	CategoryBlind     CardCategory = "blind"
)

// Phase represents the current state-machine phase of an Exploding Kittens match.
type Phase string

const (
	PhaseWaitingTurn            Phase = "waiting_turn"
	PhaseNopeWindow             Phase = "nope_window"
	PhaseAwaitingFavorGive      Phase = "awaiting_favor_give"
	PhaseAwaitingDefusePlace    Phase = "awaiting_defuse_place"
	PhaseAwaitingImplodingPlace Phase = "awaiting_imploding_place"
	PhaseAwaitingAlterFuture    Phase = "awaiting_alter_future"
	PhaseAwaitingBuryPlace      Phase = "awaiting_bury_place"
	PhaseMatchOver              Phase = "match_over"
)

// ActionType enumerates all client and AI actions accepted by ApplyAction.
type ActionType string

const (
	ActionPlayCard          ActionType = "play_card"
	ActionPlayCombo         ActionType = "play_combo"
	ActionPlayNope          ActionType = "play_nope"
	ActionPassNope          ActionType = "pass_nope"
	ActionResolveNope       ActionType = "resolve_nope"
	ActionDrawCard          ActionType = "draw_card"
	ActionGiveFavorCard     ActionType = "give_favor_card"
	ActionPlaceBomb         ActionType = "place_bomb"
	ActionPlaceImploding    ActionType = "place_imploding"
	ActionCommitAlterFuture ActionType = "commit_alter_future"
	ActionPlaceBury         ActionType = "place_bury"
	ActionDismissPeek       ActionType = "dismiss_peek"
	ActionSendEmote         ActionType = "send_emote"
)

// ComboKind identifies the three official Exploding Kittens special combos.
type ComboKind string

const (
	ComboPair   ComboKind = "pair"
	ComboTriple ComboKind = "triple"
	ComboFive   ComboKind = "five"
)

// PlayerType distinguishes registered users, signed guests, and AI bots.
type PlayerType string

const (
	PlayerTypeUser  PlayerType = "user"
	PlayerTypeGuest PlayerType = "guest"
	PlayerTypeBot   PlayerType = "bot"
)

// AIDifficulty tunes bot tactical quality and ELO anchor.
type AIDifficulty string

const (
	AIEasy   AIDifficulty = "easy"
	AIMedium AIDifficulty = "medium"
	AIHard   AIDifficulty = "hard"
)

// AvatarID identifies one of the 6 Studio-HD chibi cat avatars.
type AvatarID string

const (
	AvatarBomber  AvatarID = "bomber"
	AvatarDefuser AvatarID = "defuser"
	AvatarNinja   AvatarID = "ninja"
	AvatarWizard  AvatarID = "wizard"
	AvatarTaco    AvatarID = "taco"
	AvatarKing    AvatarID = "king"
)

// OrderedAvatarIDs lists all valid cat avatar slugs in display order.
var OrderedAvatarIDs = []AvatarID{
	AvatarBomber, AvatarDefuser, AvatarNinja, AvatarWizard, AvatarTaco, AvatarKing,
}

// TableTheme identifies the Studio-HD felt backdrop.
type TableTheme string

const (
	ThemeCatCafe    TableTheme = "cat_cafe"
	ThemeNeonLab    TableTheme = "neon_lab"
	ThemeBombBunker TableTheme = "bomb_bunker"
)

// EmoteID identifies a lightweight cosmetic table reaction.
type EmoteID string

const (
	EmoteSweat EmoteID = "sweat"
	EmoteBoom  EmoteID = "boom"
	EmoteNope  EmoteID = "nope"
	EmoteEvil  EmoteID = "evil"
	EmoteCat   EmoteID = "cat"
	EmoteGG    EmoteID = "gg"
)

const (
	MinPlayers          = 2
	MaxPlayers          = 5
	InitialSafeDeal     = 7
	DefaultNopeWindowMs = 4000
	DefaultTurnTimeout  = 20
	DefaultInitialELO   = 1200
	MinELO              = 100
	MaxActionLogLength  = 60
)

// Sentinel errors mapped by HTTP handlers to status codes.
var (
	ErrNotYourTurn      = errors.New("không phải lượt của bạn")
	ErrInvalidPhase     = errors.New("hành động không hợp lệ trong giai đoạn hiện tại")
	ErrGameAlreadyOver  = errors.New("trận đấu đã kết thúc")
	ErrInvalidAction    = errors.New("hành động không hợp lệ")
	ErrCardNotPlayable  = errors.New("lá bài này không thể đánh trực tiếp lúc này")
	ErrCardNotInHand    = errors.New("không tìm thấy lá bài trong tay")
	ErrInvalidTarget    = errors.New("mục tiêu không hợp lệ")
	ErrInvalidCombo     = errors.New("tổ hợp bài không hợp lệ")
	ErrInvalidIndex     = errors.New("vị trí chèn bài không hợp lệ")
	ErrInvalidOrder     = errors.New("thứ tự sắp xếp lại chồng bài không hợp lệ")
	ErrCannotNope       = errors.New("bạn không thể đánh lá Không Đâu (NOPE) lúc này")
	ErrNopeWindowActive = errors.New("cửa sổ phản đòn NOPE vẫn đang mở")
	ErrPlayerEliminated = errors.New("người chơi đã bị nổ và rời khỏi bàn")
)

// Card represents one unique card instance in an Exploding Kittens match.
type Card struct {
	ID       string       `json:"id"`
	Code     CardCode     `json:"code"`
	Category CardCategory `json:"category"`
	FaceUp   bool         `json:"faceUp,omitempty"`
}

// PlayerConfig supplies initial seat metadata when creating a match.
type PlayerConfig struct {
	ID            string
	PlayerType    PlayerType
	DisplayName   string
	Username      string
	AvatarURL     string
	AvatarSeed    string
	AvatarID      AvatarID
	IsAI          bool
	AIDifficulty  AIDifficulty
	CurrentELO    int
	MatchesPlayed int
}

// NewGameConfig configures a fresh Exploding Kittens match.
type NewGameConfig struct {
	MatchID        string
	RoomCode       string
	Mode           Mode
	TableTheme     TableTheme
	TurnTimeoutSec int
	NopeWindowMs   int
	Seed           int64
	Players        []PlayerConfig
	NowMs          func() int64
}

// PlayerState holds full server-authoritative state for one seated player.
type PlayerState struct {
	ID              string
	SeatIndex       int
	PlayerType      PlayerType
	DisplayName     string
	Username        string
	AvatarURL       string
	AvatarSeed      string
	AvatarID        AvatarID
	IsAI            bool
	AIDifficulty    AIDifficulty
	Hand            []Card
	Alive           bool
	Eliminated      bool
	EliminatedOrder int
	EliminatedBy    string
	IsBlind         bool
	DefusesUsed     int
	NopesPlayed     int
	CombosPlayed    int
	CardsDrawn      int
	InitialELO      int
	MatchesPlayed   int
}

// NopeStep records one Nope/Yup slap in the active stack.
type NopeStep struct {
	ActorID   string `json:"actorId"`
	ActorName string `json:"actorName"`
	CardID    string `json:"cardId"`
	IsYup     bool   `json:"isYup"`
}

// PendingAction holds the currently suspended Nopeable action or combo on the stack.
type PendingAction struct {
	Kind           string     `json:"kind"` // "card" | "combo_pair" | "combo_triple" | "combo_five"
	ActorID        string     `json:"actorId"`
	LastActorID    string     `json:"lastActorId"`
	CardCode       CardCode   `json:"cardCode,omitempty"`
	CardIDs        []string   `json:"cardIds,omitempty"`
	ComboKind      ComboKind  `json:"comboKind,omitempty"`
	TargetPlayerID string     `json:"targetPlayerId,omitempty"`
	RequestedCode  CardCode   `json:"requestedCode,omitempty"`
	DiscardCardID  string     `json:"discardCardId,omitempty"`
	NopeCount      int        `json:"nopeCount"`
	NopeChain      []NopeStep `json:"nopeChain"`
	PassedActorIDs []string   `json:"passedActorIds"`
	DeadlineMs     int64      `json:"deadlineMs"`
}

// PendingFavorContext stores active Favor request metadata.
type PendingFavorContext struct {
	RequesterID string `json:"requesterId"`
	TargetID    string `json:"targetId"`
}

// EmoteEvent captures the latest cosmetic table emote without altering turn state.
type EmoteEvent struct {
	Seq         int64   `json:"seq"`
	ActorID     string  `json:"actorId"`
	PlayerID    string  `json:"playerId"`
	DisplayName string  `json:"displayName"`
	EmoteID     EmoteID `json:"emoteId"`
	SentAtMs    int64   `json:"sentAtMs"`
	TimestampMs int64   `json:"timestampMs"`
}

// CalloutEvent captures the latest dramatic UI banner and SFX cue.
type CalloutEvent struct {
	Seq     int64  `json:"seq"`
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Accent  string `json:"accent,omitempty"`
	ActorID string `json:"actorId,omitempty"`
}

// ActionLogEntry records one public game event for the table feed.
type ActionLogEntry struct {
	Seq       int64    `json:"seq"`
	Turn      int      `json:"turn"`
	ActorID   string   `json:"actorId,omitempty"`
	ActorName string   `json:"actorName,omitempty"`
	Kind      string   `json:"kind"`
	CardCode  CardCode `json:"cardCode,omitempty"`
	TargetID  string   `json:"targetId,omitempty"`
	Text      string   `json:"text"`
}

// Standing represents one player's final match placement, stats, and ELO change.
type Standing struct {
	SeatIndex    int          `json:"seatIndex"`
	PlayerID     string       `json:"playerId"`
	PlayerType   PlayerType   `json:"playerType"`
	DisplayName  string       `json:"displayName"`
	Username     string       `json:"username,omitempty"`
	AvatarURL    string       `json:"avatarUrl,omitempty"`
	AvatarSeed   string       `json:"avatarSeed,omitempty"`
	AvatarID     AvatarID     `json:"avatarId"`
	IsAI         bool         `json:"isAi"`
	AIDifficulty AIDifficulty `json:"aiDifficulty,omitempty"`
	Rank         int          `json:"rank"`
	FinalRank    int          `json:"finalRank"`
	Survived     bool         `json:"survived"`
	Eliminated   bool         `json:"eliminated"`
	EliminatedBy string       `json:"eliminatedBy,omitempty"`
	DefusesUsed  int          `json:"defusesUsed"`
	NopesPlayed  int          `json:"nopesPlayed"`
	CombosPlayed int          `json:"combosPlayed"`
	CardsDrawn   int          `json:"cardsDrawn"`
	EloBefore    int          `json:"eloBefore"`
	EloAfter     int          `json:"eloAfter"`
	EloDelta     int          `json:"eloDelta"`
}

// ActionPayload carries one player or AI action into GameState.ApplyAction.
type ActionPayload struct {
	Action         ActionType `json:"action"`
	CardID         string     `json:"cardId,omitempty"`
	CardIDs        []string   `json:"cardIds,omitempty"`
	ComboKind      ComboKind  `json:"comboKind,omitempty"`
	TargetPlayerID string     `json:"targetPlayerId,omitempty"`
	RequestedCode  CardCode   `json:"requestedCode,omitempty"`
	DiscardCardID  string     `json:"discardCardId,omitempty"`
	InsertIndex    *int       `json:"insertIndex,omitempty"`
	OrderedCardIDs []string   `json:"orderedCardIds,omitempty"`
	EmoteID        EmoteID    `json:"emoteId,omitempty"`
}

// RNG is a deterministic SplitMix64 PRNG for reproducible tests and shuffles.
type RNG struct {
	State uint64
}

// NewRNG creates a deterministic non-zero PRNG from seed.
func NewRNG(seed int64) *RNG {
	s := uint64(seed)
	if s == 0 {
		s = 0x9e3779b97f4a7c15
	}
	return &RNG{State: s}
}

// NextUint64 advances state and returns a pseudo-random uint64.
func (r *RNG) NextUint64() uint64 {
	r.State += 0x9e3779b97f4a7c15
	z := r.State
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// Intn returns a uniform pseudo-random int in [0, n).
func (r *RNG) Intn(n int) int {
	if n <= 1 {
		return 0
	}
	return int(r.NextUint64() % uint64(n))
}

// Float64 returns a pseudo-random float64 in [0, 1).
func (r *RNG) Float64() float64 {
	return float64(r.NextUint64()>>11) / float64(uint64(1)<<53)
}

// GameState is the complete server-authoritative Exploding Kittens match state.
// Never serialize GameState directly to HTTP/SSE; always call ProjectForViewer(viewerActorID).
type GameState struct {
	MatchID             string
	RoomCode            string
	Mode                Mode
	TableTheme          TableTheme
	TurnTimeoutSec      int
	NopeWindowMs        int
	TotalDeckSize       int
	Phase               Phase
	TurnNumber          int
	Direction           int // 1 = clockwise, -1 = counter-clockwise
	CurrentPlayerIndex  int
	TurnsRemaining      int
	UnderAttack         bool
	Players             []PlayerState
	DrawPile            []Card
	DiscardPile         []Card
	PendingAction       *PendingAction
	PendingFavor        *PendingFavorContext
	PendingBombCard     *Card
	PendingBombActorID  string
	PendingBombEndsTurn bool
	PendingBuryCard     *Card
	PeekOwnerID         string
	PrivatePeekCards    []Card
	aiKnownOwnerID      string
	aiKnownTopHazard    bool
	EliminationCount    int
	NopesPlayed         int
	DefusesUsed         int
	WinnerID            string
	FinalStandings      []Standing
	ActionLog           []ActionLogEntry
	LastEmote           *EmoteEvent
	LastCallout         *CalloutEvent
	EventSeq            int64
	EmoteSeq            int64
	CalloutSeq          int64
	RNG                 *RNG
	NowMsFn             func() int64
}
