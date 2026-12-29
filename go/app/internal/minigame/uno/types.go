// Package uno implements the pure, deterministic server-authoritative game engine
// for UNO Studio-HD supporting Classic (108 cards), Party House Rules (108 cards,
// 7 configurable toggles), and No Mercy Chaos (168 cards with Mercy Elimination).
package uno

import "errors"

// Mode identifies the UNO game ruleset preset.
type Mode string

const (
	ModeClassic Mode = "classic"
	ModeParty   Mode = "party"
	ModeNoMercy Mode = "no_mercy"
)

// Color identifies the card suit or active table color.
type Color string

const (
	ColorRed    Color = "R"
	ColorYellow Color = "Y"
	ColorGreen  Color = "G"
	ColorBlue   Color = "B"
	ColorWild   Color = "W"
)

// PlayableColors lists the 4 active table colors in deterministic order.
var PlayableColors = []Color{ColorRed, ColorYellow, ColorGreen, ColorBlue}

// CardCode identifies the card rank or action symbol.
type CardCode string

const (
	Code0            CardCode = "0"
	Code1            CardCode = "1"
	Code2            CardCode = "2"
	Code3            CardCode = "3"
	Code4            CardCode = "4"
	Code5            CardCode = "5"
	Code6            CardCode = "6"
	Code7            CardCode = "7"
	Code8            CardCode = "8"
	Code9            CardCode = "9"
	CodeSkip         CardCode = "SKIP"
	CodeRev          CardCode = "REV"
	CodeD2           CardCode = "D2"
	CodeSkipEveryone CardCode = "SKIPEVERYONE"
	CodeDiscardAll   CardCode = "DISCARDALL"
	CodeWild         CardCode = "WILD"
	CodeWD4          CardCode = "WD4"
	CodeWRD4         CardCode = "WRD4"
	CodeWD6          CardCode = "WD6"
	CodeWD10         CardCode = "WD10"
)

// Phase represents the current state-machine phase of a UNO match.
type Phase string

const (
	PhaseWaitingTurn           Phase = "waiting_turn"
	PhaseAwaitingColor         Phase = "awaiting_color"
	PhaseAwaitingDrawnDecision Phase = "awaiting_drawn_decision"
	PhaseAwaitingChallenge     Phase = "awaiting_challenge"
	PhaseAwaitingSwapTarget    Phase = "awaiting_swap_target"
	PhaseRoundOver             Phase = "round_over"
	PhaseMatchOver             Phase = "match_over"
)

// ActionType enumerates all client and AI actions accepted by ApplyAction.
type ActionType string

const (
	ActionPlayCard         ActionType = "play_card"
	ActionSelectColor      ActionType = "select_color"
	ActionDrawCard         ActionType = "draw_card"
	ActionPlayDrawnCard    ActionType = "play_drawn_card"
	ActionKeepAndPass      ActionType = "keep_and_pass"
	ActionChallengeWild4   ActionType = "challenge_wild4"
	ActionAcceptDraw4      ActionType = "accept_draw4"
	ActionSelectSwapTarget ActionType = "select_swap_target"
	ActionJumpIn           ActionType = "jump_in"
	ActionCallUno          ActionType = "call_uno"
	ActionCatchUno         ActionType = "catch_uno"
	ActionNextRound        ActionType = "next_round"
	ActionSendEmote        ActionType = "send_emote"
)

// PlayerType distinguishes registered users, signed guests, and AI bots.
type PlayerType string

const (
	PlayerTypeUser  PlayerType = "user"
	PlayerTypeGuest PlayerType = "guest"
	PlayerTypeBot   PlayerType = "bot"
)

// AIDifficulty tunes AI tactical decision quality and ELO anchor.
type AIDifficulty string

const (
	AIEasy   AIDifficulty = "easy"
	AIMedium AIDifficulty = "medium"
	AIHard   AIDifficulty = "hard"
)

// AvatarID identifies one of the 6 Studio-HD chibi avatars.
type AvatarID string

const (
	AvatarFox   AvatarID = "fox"
	AvatarShiba AvatarID = "shiba"
	AvatarOni   AvatarID = "oni"
	AvatarPanda AvatarID = "panda"
	AvatarCat   AvatarID = "cat"
	AvatarOwl   AvatarID = "owl"
)

// OrderedAvatarIDs lists all valid avatar slugs in display order.
var OrderedAvatarIDs = []AvatarID{
	AvatarFox, AvatarShiba, AvatarOni, AvatarPanda, AvatarCat, AvatarOwl,
}

// TableTheme identifies the Studio-HD table felt backdrop.
type TableTheme string

const (
	ThemeEmerald  TableTheme = "emerald"
	ThemeArcade   TableTheme = "arcade"
	ThemeObsidian TableTheme = "obsidian"
	ThemeRoyal    TableTheme = "royal"
)

// EmoteID identifies a lightweight cosmetic table reaction.
type EmoteID string

const (
	EmoteNice  EmoteID = "nice"
	EmoteGG    EmoteID = "gg"
	EmoteSweat EmoteID = "sweat"
	EmoteBoom  EmoteID = "boom"
	EmoteUno   EmoteID = "uno"
	EmoteLaugh EmoteID = "laugh"
)

const (
	MinPlayers         = 2
	MaxPlayers         = 4
	InitialHandSize    = 7
	DefaultMercyLimit  = 25
	LastStandingBonus  = 250
	UnoCatchGraceMs    = 1200
	DefaultInitialELO  = 1200
	MinELO             = 100
	MaxActionLogLength = 60
)

// Sentinel errors mapped by HTTP handlers to status codes.
var (
	ErrNotYourTurn         = errors.New("không phải lượt của bạn")
	ErrInvalidPhase        = errors.New("hành động không hợp lệ trong giai đoạn hiện tại")
	ErrGameAlreadyOver     = errors.New("trận đấu đã kết thúc")
	ErrInvalidAction       = errors.New("hành động không hợp lệ")
	ErrCardNotPlayable     = errors.New("lá bài này không thể đánh lúc này")
	ErrCardNotInHand       = errors.New("không tìm thấy lá bài trong tay")
	ErrInvalidColor        = errors.New("màu chọn không hợp lệ")
	ErrInvalidTarget       = errors.New("mục tiêu không hợp lệ")
	ErrStaleDiscardVersion = errors.New("phiên bản bàn bài đã thay đổi, không thể nhảy cóc")
	ErrUnoGracePeriod      = errors.New("đang trong thời gian ân hạn UNO, chưa thể bắt lỗi")
	ErrUnoNotVulnerable    = errors.New("người chơi này không ở trạng thái quên hô UNO")
)

// RulesConfig matches UnoRulesConfig in UNO_MASTER_SPEC.md 1:1.
type RulesConfig struct {
	Mode              Mode `json:"mode"`
	StackDraw2        bool `json:"stackDraw2"`
	StackDraw4        bool `json:"stackDraw4"`
	CrossTierStacking bool `json:"crossTierStacking"`
	SevenZeroSwap     bool `json:"sevenZeroSwap"`
	JumpIn            bool `json:"jumpIn"`
	DrawUntilPlayable bool `json:"drawUntilPlayable"`
	Wild4Challenge    bool `json:"wild4Challenge"`
	ForcePlay         bool `json:"forcePlay"`
	MercyLimit        int  `json:"mercyLimit"`
	TargetScore       int  `json:"targetScore"`
	TurnTimeoutSec    int  `json:"turnTimeoutSec"`
}

// Card represents a single UNO card with deterministic ID, suit, code, penalty, and score value.
type Card struct {
	ID          string   `json:"id"`
	Color       Color    `json:"color"`
	Code        CardCode `json:"code"`
	DrawPenalty int      `json:"drawPenalty"`
	Points      int      `json:"points"`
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

// NewGameConfig configures a fresh UNO match.
type NewGameConfig struct {
	MatchID    string
	RoomCode   string
	Rules      RulesConfig
	TableTheme TableTheme
	Seed       int64
	Players    []PlayerConfig
	NowMs      func() int64
}

// PlayerState holds full server-authoritative state for one seated player.
type PlayerState struct {
	ID             string
	SeatIndex      int
	PlayerType     PlayerType
	DisplayName    string
	Username       string
	AvatarURL      string
	AvatarSeed     string
	AvatarID       AvatarID
	IsAI           bool
	AIDifficulty   AIDifficulty
	Hand           []Card
	Score          int
	RoundPoints    int
	BestRoundScore int
	Eliminated     bool
	UnoPreArmed    bool
	UnoCalled      bool
	UnoVulnerable  bool
	UnoExposedAtMs int64
	CardsPlayed    int
	UnoCallsCount  int
	UnoCatches     int
	MercyElimCount int
	MercyKOsCaused int
	InitialELO     int
	MatchesPlayed  int
}

// PendingWildContext preserves played Wild metadata while waiting for select_color.
type PendingWildContext struct {
	ActorID               string
	Card                  Card
	PendingDrawBeforePlay int
	HadMatchingColor      bool
	MatchingColorCard     *Card
	ActiveColorBeforePlay Color
}

// PendingWild4Challenge stores server-authoritative Wild+4 bluff verification state.
// HadMatchingColor and MatchingColorCard are strictly server-private until resolved!
type PendingWild4Challenge struct {
	OffenderID            string
	ChallengerID          string
	HadMatchingColor      bool
	MatchingColorCard     *Card
	ActiveColorBeforePlay Color
	ChosenColor           Color
	CardID                string
}

// ChallengeResult records the public resolution of a Wild+4 bluff challenge for UI proof animations.
type ChallengeResult struct {
	Seq                int64  `json:"seq"`
	OffenderID         string `json:"offenderId"`
	ChallengerID       string `json:"challengerId"`
	Guilty             bool   `json:"guilty"`
	RevealedColorMatch *Card  `json:"revealedColorMatch,omitempty"`
	PriorActiveColor   Color  `json:"priorActiveColor,omitempty"`
	PenaltyCards       int    `json:"penaltyCards"`
	PenaltyTargetID    string `json:"penaltyTargetId"`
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

// CalloutEvent captures the latest kinetic table banner and SFX cue.
type CalloutEvent struct {
	Seq     int64  `json:"seq"`
	Kind    string `json:"kind"`
	Label   string `json:"label"`
	Color   Color  `json:"color,omitempty"`
	ActorID string `json:"actorId,omitempty"`
}

// ActionLogEntry records one public game event for the table feed.
type ActionLogEntry struct {
	Seq       int64  `json:"seq"`
	Round     int    `json:"round"`
	Turn      int    `json:"turn"`
	ActorID   string `json:"actorId,omitempty"`
	ActorName string `json:"actorName,omitempty"`
	Kind      string `json:"kind"`
	Card      *Card  `json:"card,omitempty"`
	Color     Color  `json:"color,omitempty"`
	Count     int    `json:"count,omitempty"`
	TargetID  string `json:"targetId,omitempty"`
	Text      string `json:"text"`
}

// Standing represents one player's final match placement, stats, and ELO change.
type Standing struct {
	SeatIndex       int          `json:"seatIndex"`
	PlayerID        string       `json:"playerId"`
	PlayerType      PlayerType   `json:"playerType"`
	DisplayName     string       `json:"displayName"`
	Username        string       `json:"username,omitempty"`
	AvatarURL       string       `json:"avatarUrl,omitempty"`
	AvatarSeed      string       `json:"avatarSeed,omitempty"`
	AvatarID        AvatarID     `json:"avatarId"`
	IsAI            bool         `json:"isAi"`
	AIDifficulty    AIDifficulty `json:"aiDifficulty,omitempty"`
	Rank            int          `json:"rank"`
	FinalRank       int          `json:"finalRank"`
	Score           int          `json:"score"`
	FinalScore      int          `json:"finalScore"`
	RoundScore      int          `json:"roundScore"`
	BestRoundScore  int          `json:"bestRoundScore"`
	CardsRemaining  int          `json:"cardsRemaining"`
	CardsPlayed     int          `json:"cardsPlayed"`
	UnoCalls        int          `json:"unoCalls"`
	UnoCatches      int          `json:"unoCatches"`
	Eliminated      bool         `json:"eliminated"`
	MercyEliminated bool         `json:"mercyEliminated"`
	MercyKOs        int          `json:"mercyKos"`
	EloBefore       int          `json:"eloBefore"`
	EloAfter        int          `json:"eloAfter"`
	EloDelta        int          `json:"eloDelta"`
}

// ActionPayload carries one player or AI action into GameState.ApplyAction.
type ActionPayload struct {
	Action                 ActionType `json:"action"`
	CardID                 string     `json:"cardId,omitempty"`
	ChosenColor            Color      `json:"chosenColor,omitempty"`
	SwapTargetID           string     `json:"swapTargetId,omitempty"`
	TargetPlayerID         string     `json:"targetPlayerId,omitempty"`
	ExpectedDiscardVersion int64      `json:"expectedDiscardVersion,omitempty"`
	EmoteID                EmoteID    `json:"emoteId,omitempty"`
}

// RNG is a deterministic SplitMix64/Xorshift64* PRNG for reproducible tests and shuffles.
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

// GameState is the complete server-authoritative UNO match state.
// Never serialize GameState directly to HTTP/SSE; always call ProjectForViewer(viewerActorID).
type GameState struct {
	MatchID                string
	RoomCode               string
	Rules                  RulesConfig
	TableTheme             TableTheme
	Phase                  Phase
	RoundNumber            int
	TurnNumber             int
	Direction              int // 1 = clockwise, -1 = counter-clockwise
	CurrentPlayerIndex     int
	ActiveColor            Color
	Players                []PlayerState
	DrawPile               []Card
	DiscardPile            []Card
	DiscardVersion         int64
	PendingDrawCount       int
	StackMinPenalty        int
	DrawnCardID            string
	OpeningWildPending     bool
	PendingWild            *PendingWildContext
	PendingChallenge       *PendingWild4Challenge
	LastChallengeResult    *ChallengeResult
	LastMercyAttackerID    string
	ConsecutiveNoPlayTurns int
	RoundWinnerID          string
	RoundEndReason         string
	MatchWinnerID          string
	FinalStandings         []Standing
	ActionLog              []ActionLogEntry
	LastEmote              *EmoteEvent
	LastCallout            *CalloutEvent
	EventSeq               int64
	EmoteSeq               int64
	CalloutSeq             int64
	RNG                    *RNG
	NowMsFn                func() int64
}
