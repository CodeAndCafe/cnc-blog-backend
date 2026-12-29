// Package monopoly implements the server-authoritative Vietnamese Monopoly
// ("Ai La Ty Phu?" / Co Ty Phu Viet Nam 40 o) game engine with all 15 official rules,
// edge cases, strategic AI bots, and authoritative scoring.
package monopoly

import (
	"errors"
	"math/rand/v2"
)

// Currency and board constants (integer K currency: 1 classic Monopoly unit = 10K).
const (
	BoardSize       = 40
	StartingCashK   = 15000
	GoSalaryK       = 2000
	DoubleGoSalaryK = 4000
	JailBailK       = 500
	JailTileIndex   = 10
	GoToJailTile    = 30
	FreeParkingTile = 20
	MaxBankHouses   = 32
	MaxBankHotels   = 12
	MinAuctionBidK  = 10
	AuctionStepK    = 10
	MaxEventLogLen  = 120
	MinPlayers      = 2
	MaxPlayers      = 4
)

// TileType classifies each of the 40 board squares.
type TileType string

const (
	TileTypeGo             TileType = "go"
	TileTypeProperty       TileType = "property"
	TileTypeRailroad       TileType = "railroad"
	TileTypeUtility        TileType = "utility"
	TileTypeTax            TileType = "tax"
	TileTypeChance         TileType = "chance"
	TileTypeCommunityChest TileType = "community_chest"
	TileTypeJail           TileType = "jail"
	TileTypeFreeParking    TileType = "free_parking"
	TileTypeGoToJail       TileType = "go_to_jail"
)

// ColorGroup identifies the 8 street color sets (plus railroad/utility groupings).
type ColorGroup string

const (
	ColorNone      ColorGroup = ""
	ColorBrown     ColorGroup = "brown"
	ColorLightBlue ColorGroup = "light_blue"
	ColorPink      ColorGroup = "pink"
	ColorOrange    ColorGroup = "orange"
	ColorRed       ColorGroup = "red"
	ColorYellow    ColorGroup = "yellow"
	ColorGreen     ColorGroup = "green"
	ColorDarkBlue  ColorGroup = "dark_blue"
	ColorRailroad  ColorGroup = "railroad"
	ColorUtility   ColorGroup = "utility"
)

// CardDeckType identifies the Chance (Co Hoi) or Community Chest (Khi Van) deck.
type CardDeckType string

const (
	DeckChance         CardDeckType = "chance"
	DeckCommunityChest CardDeckType = "community_chest"
)

// CardSentiment classifies the emotional/gameplay impact of a drawn Chance or Community Chest card.
type CardSentiment string

const (
	SentimentPositive CardSentiment = "positive"
	SentimentNegative CardSentiment = "negative"
	SentimentNeutral  CardSentiment = "neutral"
)

// TokenID identifies the 6 Vietnamese collectible game tokens.
type TokenID string

const (
	TokenNonLa  TokenID = "nonla"
	TokenXichLo TokenID = "xichlo"
	TokenDragon TokenID = "dragon"
	TokenCoffee TokenID = "coffee"
	TokenLotus  TokenID = "lotus"
	TokenVespa  TokenID = "vespa"
)

// PlayerType distinguishes registered users, signed guests, and AI bots.
type PlayerType string

const (
	PlayerTypeUser  PlayerType = "user"
	PlayerTypeGuest PlayerType = "guest"
	PlayerTypeBot   PlayerType = "bot"
)

// BotDifficulty controls AI decision aggressiveness and strategy.
type BotDifficulty string

const (
	BotEasy   BotDifficulty = "easy"
	BotMedium BotDifficulty = "medium"
	BotHard   BotDifficulty = "hard"
)

// GameMode distinguishes solo vs bot and online multiplayer matches.
type GameMode string

const (
	ModeSoloAI GameMode = "solo_ai"
	ModeOnline GameMode = "online"
)

// RuleMode distinguishes strict official rules from custom house rules.
type RuleMode string

const (
	RuleOfficial RuleMode = "official"
	RuleHouse    RuleMode = "house"
)

// GamePhase models the deterministic state machine phase of a match.
type GamePhase string

const (
	PhasePreRoll          GamePhase = "pre_roll"
	PhaseBuyOrAuction     GamePhase = "buy_or_auction"
	PhaseAuction          GamePhase = "auction"
	PhaseCardReveal       GamePhase = "card_reveal"
	PhaseUtilityCardRoll  GamePhase = "utility_card_roll"
	PhaseJailEntryGOOJF   GamePhase = "jail_entry_confirm"
	PhaseTaxChoice        GamePhase = "tax_choice"
	PhaseMortgageTransfer GamePhase = "mortgage_transfer"
	PhaseDebtResolution   GamePhase = "debt_resolution"
	PhasePostRoll         GamePhase = "post_roll"
	PhaseGameOver         GamePhase = "game_over"
)

// ActionType enumerates all client/bot commands accepted by ApplyAction.
type ActionType string

const (
	ActionRollDice                ActionType = "roll_dice"
	ActionRollUtilityDice         ActionType = "roll_utility_dice"
	ActionAcknowledgeCard         ActionType = "acknowledge_card"
	ActionConfirmJailUseGOOJF     ActionType = "confirm_jail_use_goojf"
	ActionConfirmJailEnter        ActionType = "confirm_jail_enter"
	ActionChooseIncomeTax         ActionType = "choose_income_tax"
	ActionBuyProperty             ActionType = "buy_property"
	ActionDeclineProperty         ActionType = "decline_property"
	ActionAuctionBid              ActionType = "auction_bid"
	ActionAuctionPass             ActionType = "auction_pass"
	ActionPayBail                 ActionType = "pay_bail"
	ActionUseGOOJF                ActionType = "use_goojf"
	ActionBuildHouse              ActionType = "build_house"
	ActionSellHouse               ActionType = "sell_house"
	ActionMortgage                ActionType = "mortgage"
	ActionUnmortgage              ActionType = "unmortgage"
	ActionResolveMortgageTransfer ActionType = "resolve_mortgage_transfer"
	ActionProposeTrade            ActionType = "propose_trade"
	ActionAcceptTrade             ActionType = "accept_trade"
	ActionRejectTrade             ActionType = "reject_trade"
	ActionCancelTrade             ActionType = "cancel_trade"
	ActionPayDebt                 ActionType = "pay_debt"
	ActionDeclareBankruptcy       ActionType = "declare_bankruptcy"
	ActionEndTurn                 ActionType = "end_turn"
)

// Sentinel errors returned by the engine for clean HTTP 400/403/409 mapping.
var (
	ErrNotYourTurn             = errors.New("chưa đến lượt của bạn")
	ErrInvalidPhase            = errors.New("hành động không hợp lệ ở giai đoạn hiện tại")
	ErrInvalidAction           = errors.New("hành động không được hỗ trợ")
	ErrInsufficientFunds       = errors.New("không đủ tiền mặt để thực hiện giao dịch")
	ErrInvalidTile             = errors.New("ô bàn cờ không hợp lệ")
	ErrNotPropertyOwner        = errors.New("bạn không sở hữu bất động sản này")
	ErrMonopolyRequired        = errors.New("cần sở hữu trọn bộ cùng màu mới được xây nhà")
	ErrGroupMortgaged          = errors.New("không thể xây nhà khi có ô trong nhóm màu đang cầm cố")
	ErrUnevenBuilding          = errors.New("phải xây và bán nhà đồng đều giữa các ô trong cùng nhóm màu")
	ErrBankSupplyExhausted     = errors.New("ngân hàng đã hết nhà hoặc khách sạn")
	ErrMaxDevelopment          = errors.New("ô này đã đạt mức phát triển tối đa (khách sạn)")
	ErrNoBuildings             = errors.New("ô này không có nhà hoặc khách sạn để bán")
	ErrGroupHasBuildings       = errors.New("phải bán hết nhà trong nhóm màu trước khi cầm cố hoặc trao đổi")
	ErrAlreadyMortgaged        = errors.New("bất động sản này đã được cầm cố")
	ErrNotMortgaged            = errors.New("bất động sản này không ở trạng thái cầm cố")
	ErrNotInJail               = errors.New("người chơi không ở trong tù")
	ErrNoGOOJFCard             = errors.New("bạn không có thẻ Ra Tù Miễn Phí")
	ErrInvalidBid              = errors.New("giá đấu không hợp lệ")
	ErrInvalidTrade            = errors.New("đề nghị trao đổi không hợp lệ")
	ErrCannotVoluntarilyBankrupt = errors.New("không thể tuyên bố phá sản khi tài sản thanh lý vẫn đủ trả nợ")
	ErrGameAlreadyOver         = errors.New("ván đấu đã kết thúc")
)

// BoardTileSpec defines static metadata for one tile on the 40-tile Vietnam board.
type BoardTileSpec struct {
	ID            int        `json:"id"`
	Name          string     `json:"name"`
	Type          TileType   `json:"type"`
	Group         ColorGroup `json:"group,omitempty"`
	Price         int        `json:"price,omitempty"`
	HouseCost     int        `json:"houseCost,omitempty"`
	MortgageValue int        `json:"mortgageValue,omitempty"`
	Rents         [6]int     `json:"rents,omitempty"` // [base, 1H, 2H, 3H, 4H, Hotel]
	TaxAmount     int        `json:"taxAmount,omitempty"`
	Region        string     `json:"region,omitempty"` // north | central | south
}

// CardEffectKind categorizes the rule executed when a Chance or Community Chest card is drawn.
type CardEffectKind string

const (
	CardEffectAdvanceToTile     CardEffectKind = "advance_to_tile"
	CardEffectAdvanceNearestRR  CardEffectKind = "advance_nearest_rr"
	CardEffectAdvanceNearestUtl CardEffectKind = "advance_nearest_utility"
	CardEffectGoBackSpaces      CardEffectKind = "go_back_spaces"
	CardEffectGoToJail          CardEffectKind = "go_to_jail"
	CardEffectCollectBank       CardEffectKind = "collect_bank"
	CardEffectPayBank           CardEffectKind = "pay_bank"
	CardEffectCollectEachPlayer CardEffectKind = "collect_each_player"
	CardEffectPayEachPlayer     CardEffectKind = "pay_each_player"
	CardEffectRepairs           CardEffectKind = "repairs"
	CardEffectGOOJF             CardEffectKind = "goojf"
)

// MonopolyCardSpec defines one card from the 16 Chance or 16 Community Chest decks.
type MonopolyCardSpec struct {
	ID          string         `json:"id"`
	Deck        CardDeckType   `json:"deck"`
	Title       string         `json:"title"`
	Description string         `json:"description"`
	Effect      CardEffectKind `json:"effect"`
	Sentiment   CardSentiment  `json:"sentiment"`
	Amount      int            `json:"amount,omitempty"`
	TargetTile  int            `json:"targetTile,omitempty"`
	PerHouse    int            `json:"perHouse,omitempty"`
	PerHotel    int            `json:"perHotel,omitempty"`
}

// PendingCardState holds a drawn Chance or Community Chest card awaiting client reveal acknowledgement.
type PendingCardState struct {
	Card      MonopolyCardSpec `json:"card"`
	PlayerID  string           `json:"playerId"`
	TileIndex int              `json:"tileIndex"`
	DiceSum   int              `json:"diceSum"`
	Sentiment CardSentiment    `json:"sentiment"`
}

// PendingJailEntryState pauses jail entry when a player holds one or more GOOJF cards
// so they can explicitly choose to use a card or keep it and enter Jail.
type PendingJailEntryState struct {
	PlayerID   string `json:"playerId"`
	Source     string `json:"source"` // "go_to_jail_tile" | "card" | "three_doubles"
	ReasonVi   string `json:"reasonVi"`
	CardID     string `json:"cardId,omitempty"`
	GoojfCount int    `json:"goojfCount"`
}

// PendingTaxChoiceState holds the classic Vietnamese Income Tax choice at tile 4 (2,000K vs 10% net worth).
type PendingTaxChoiceState struct {
	PlayerID      string `json:"playerId"`
	TileIndex     int    `json:"tileIndex"`
	FixedAmount   int    `json:"fixedAmount"`
	PercentAmount int    `json:"percentAmount"`
}

// TokenSpec describes one collectible Vietnamese token.
type TokenSpec struct {
	ID          TokenID `json:"id"`
	NameVi      string  `json:"nameVi"`
	NameEn      string  `json:"nameEn"`
	AccentColor string  `json:"accentColor"`
	ImagePath   string  `json:"imagePath"`
}

// GameRulesConfig configures optional lobby house rules (all default OFF = Official mode).
type GameRulesConfig struct {
	FreeParkingPot       bool `json:"freeParkingPot"`
	DoubleGoSalary       bool `json:"doubleGoSalary"`
	TurnLimit            int  `json:"turnLimit"` // 0 (unlimited), 35, 60, or 100
	IncomeTaxChoice      bool `json:"incomeTaxChoice"`
	NoRentInJail         bool `json:"noRentInJail"`
	SkipAuctionOnDecline bool `json:"skipAuctionOnDecline"`
	VietnamQuickWin      bool `json:"vietnamQuickWin"`
}

// RuleMode computes "official" when all house rules are off, else "house".
func (r GameRulesConfig) RuleMode() RuleMode {
	if !r.FreeParkingPot &&
		!r.DoubleGoSalary &&
		r.TurnLimit == 0 &&
		!r.IncomeTaxChoice &&
		!r.NoRentInJail &&
		!r.SkipAuctionOnDecline &&
		!r.VietnamQuickWin {
		return RuleOfficial
	}
	return RuleHouse
}

// Normalize clamps turnLimit to valid presets (0, 35, 60, 100).
func (r GameRulesConfig) Normalize() GameRulesConfig {
	switch r.TurnLimit {
	case 0, 35, 60, 100:
	default:
		if r.TurnLimit <= 0 {
			r.TurnLimit = 0
		} else if r.TurnLimit <= 35 {
			r.TurnLimit = 35
		} else if r.TurnLimit <= 60 {
			r.TurnLimit = 60
		} else {
			r.TurnLimit = 100
		}
	}
	return r
}

// GOOJFCard preserves the exact card ID and origin deck so it returns cleanly on use.
type GOOJFCard struct {
	CardID string       `json:"cardId"`
	Deck   CardDeckType `json:"deck"`
}

// PlayerConfig is the input descriptor when initializing a match.
type PlayerConfig struct {
	ID            string        `json:"id"`
	PlayerType    PlayerType    `json:"playerType"`
	DisplayName   string        `json:"displayName"`
	Username      string        `json:"username,omitempty"`
	AvatarURL     string        `json:"avatarUrl,omitempty"`
	AvatarSeed    string        `json:"avatarSeed,omitempty"`
	TokenID       TokenID       `json:"tokenId"`
	BotDifficulty BotDifficulty `json:"botDifficulty,omitempty"`
	CurrentELO    int           `json:"currentElo,omitempty"`
}

// PlayerState holds the mutable state of one participant in a match.
type PlayerState struct {
	ID                    string        `json:"id"`
	SeatIndex             int           `json:"seatIndex"`
	PlayerType            PlayerType    `json:"playerType"`
	DisplayName           string        `json:"displayName"`
	Username              string        `json:"username,omitempty"`
	AvatarURL             string        `json:"avatarUrl,omitempty"`
	AvatarSeed            string        `json:"avatarSeed,omitempty"`
	TokenID               TokenID       `json:"tokenId"`
	BotDifficulty         BotDifficulty `json:"botDifficulty,omitempty"`
	Cash                  int           `json:"cash"`
	Position              int           `json:"position"`
	InJail                bool          `json:"inJail"`
	JailTurns             int           `json:"jailTurns"`
	GOOJFCards            []GOOJFCard   `json:"goojfCards"`
	Bankrupt              bool          `json:"bankrupt"`
	EliminationOrder      int           `json:"eliminationOrder,omitempty"`
	BankruptciesInflicted int           `json:"bankruptciesInflicted"`
	CurrentELO            int           `json:"currentElo,omitempty"`
	LastTradeAttemptTurn  int           `json:"-"`
	BuildActionsThisTurn  int           `json:"-"`
}

// PropertyState tracks ownership, mortgage status, and development level (0..4 houses, 5=hotel).
type PropertyState struct {
	TileID    int    `json:"tileId"`
	OwnerID   string `json:"ownerId,omitempty"`
	Houses    int    `json:"houses"` // 0..4 houses, 5 = hotel
	Mortgaged bool   `json:"mortgaged"`
}

// AuctionState tracks an active Mandatory Auction or Bank Bankruptcy sequential auction.
type AuctionState struct {
	TileID                int       `json:"tileId"`
	Reason                string    `json:"reason"` // "declined_purchase" | "bank_bankruptcy"
	HighestBid            int       `json:"highestBid"`
	HighestBidderID       string    `json:"highestBidderId,omitempty"`
	MinNextBid            int       `json:"minNextBid"`
	EligiblePlayerIDs     []string  `json:"eligiblePlayerIds"`
	PassedPlayerIDs       []string  `json:"passedPlayerIds"`
	CurrentBidderID       string    `json:"currentBidderId"`
	QueueTileIDs          []int     `json:"queueTileIds,omitempty"`
	NextPhaseAfterAuction GamePhase `json:"nextPhaseAfterAuction"`
}

// TradeOffer represents an atomic player-to-player trade proposal.
type TradeOffer struct {
	ID             string `json:"id"`
	FromPlayerID   string `json:"fromPlayerId"`
	ToPlayerID     string `json:"toPlayerId"`
	OfferCash      int    `json:"offerCash"`
	RequestCash    int    `json:"requestCash"`
	OfferTileIDs   []int  `json:"offerTileIds"`
	RequestTileIDs []int  `json:"requestTileIds"`
	OfferGOOJF     int    `json:"offerGoojf"`
	RequestGOOJF   int    `json:"requestGoojf"`
	Status         string `json:"status"` // "pending"
}

// CreditorObligation represents one recipient in a multi-creditor debt (e.g. CH15 Chairman).
type CreditorObligation struct {
	PlayerID string `json:"playerId"`
	Amount   int    `json:"amount"`
}

// PendingDebt represents a locked financial obligation the debtor must pay or go bankrupt on.
type PendingDebt struct {
	DebtorID            string               `json:"debtorId"`
	CreditorID          string               `json:"creditorId"` // "" = Bank, "multi" = Creditors slice, else playerID
	Creditors           []CreditorObligation `json:"creditors,omitempty"`
	Amount              int                  `json:"amount"`
	Reason              string               `json:"reason"`
	ToFreeParkingPot    bool                 `json:"toFreeParkingPot,omitempty"`
	FromJailThirdFail   bool                 `json:"fromJailThirdFail,omitempty"`
	PendingJailMoveDice [2]int               `json:"pendingJailMoveDice,omitempty"`
	MortgageTransferIdx bool                 `json:"mortgageTransferFee,omitempty"`
	NextPhase           GamePhase            `json:"nextPhase"`
}

// PendingMortgageTransfer tracks an immediate 10% interest or 110% unmortgage choice on a transferred mortgaged tile.
type PendingMortgageTransfer struct {
	OwnerID        string `json:"ownerId"`
	TileID         int    `json:"tileId"`
	MortgageValue  int    `json:"mortgageValue"`
	TransferFee    int    `json:"transferFee"`    // 10% of MortgageValue
	UnmortgageCost int    `json:"unmortgageCost"` // 110% of MortgageValue
	Source         string `json:"source"`         // "trade" | "bankruptcy"
}

// RollOffRound records one round of the initial turn-order dice roll-off (including tie re-rolls).
type RollOffRound struct {
	Round    int              `json:"round"`
	Rolls    map[string][2]int `json:"rolls"`
	TiedIDs  []string         `json:"tiedIds,omitempty"`
	WinnerID string           `json:"winnerId,omitempty"`
}

// GameEvent is a structured audit/feed log entry displayed in the UI.
type GameEvent struct {
	Seq       int64         `json:"seq"`
	Type      string        `json:"type"`
	ActorID   string        `json:"actorId,omitempty"`
	Message   string        `json:"message"`
	TileID    *int          `json:"tileId,omitempty"`
	Amount    int           `json:"amount,omitempty"`
	Dice      []int         `json:"dice,omitempty"`
	CardID    string        `json:"cardId,omitempty"`
	CardDeck  string        `json:"cardDeck,omitempty"`
	CardTitle string        `json:"cardTitle,omitempty"`
	Sentiment CardSentiment `json:"sentiment,omitempty"`
}

// PlayerStanding is the authoritative end-of-match summary used for leaderboard persistence.
type PlayerStanding struct {
	PlayerID              string     `json:"playerId"`
	PlayerType            PlayerType `json:"playerType"`
	DisplayName           string     `json:"displayName"`
	Username              string     `json:"username,omitempty"`
	AvatarURL             string     `json:"avatarUrl,omitempty"`
	AvatarSeed            string     `json:"avatarSeed,omitempty"`
	TokenID               TokenID    `json:"tokenId"`
	Placement             int        `json:"placement"`
	NetWorth              int        `json:"netWorth"`
	FinalCash             int        `json:"finalCash"`
	PropertiesOwned       int        `json:"propertiesOwned"`
	MonopoliesCount       int        `json:"monopoliesCount"`
	HousesOwned           int        `json:"housesOwned"`
	HotelsOwned           int        `json:"hotelsOwned"`
	BankruptciesInflicted int        `json:"bankruptciesInflicted"`
	Bankrupt              bool       `json:"bankrupt"`
	Score                 int        `json:"score"`
	EloDelta              int        `json:"eloDelta"`
	NewElo                int        `json:"newElo"`
}

// ActionPayload is the unified client/bot command payload accepted by ApplyAction.
type ActionPayload struct {
	Type           ActionType `json:"type"`
	TileID         *int       `json:"tileId,omitempty"`
	Amount         int        `json:"amount,omitempty"`
	Choice         string     `json:"choice,omitempty"`    // "keep_mortgaged" | "unmortgage_now"
	TaxChoice      string     `json:"taxChoice,omitempty"` // "fixed" | "percent"
	ToPlayerID     string     `json:"toPlayerId,omitempty"`
	OfferCash      int        `json:"offerCash,omitempty"`
	RequestCash    int        `json:"requestCash,omitempty"`
	OfferTileIDs   []int      `json:"offerTileIds,omitempty"`
	RequestTileIDs []int      `json:"requestTileIds,omitempty"`
	OfferGOOJF     int        `json:"offerGoojf,omitempty"`
	RequestGOOJF   int        `json:"requestGoojf,omitempty"`
}

// DiceRoller injects deterministic dice in unit tests (nil uses math/rand/v2).
type DiceRoller func() (int, int)

// GameState is the complete server-authoritative Vietnamese Monopoly match state.
type GameState struct {
	ID                         string                    `json:"id"`
	Mode                       GameMode                  `json:"mode"`
	Rules                      GameRulesConfig           `json:"rules"`
	RuleMode                   RuleMode                  `json:"ruleMode"`
	BotDifficulty              BotDifficulty             `json:"botDifficulty"`
	Phase                      GamePhase                 `json:"phase"`
	ResumePhase                GamePhase                 `json:"-"`
	AdvanceTurnAfterResolution bool                      `json:"-"`
	TurnNumber                 int                       `json:"turnNumber"`
	CurrentPlayerIdx           int                       `json:"currentPlayerIdx"`
	ConsecutiveDoubles         int                       `json:"consecutiveDoubles"`
	HasExtraRoll               bool                      `json:"hasExtraRoll"`
	LastDice                   [2]int                    `json:"lastDice"`
	LastUtilityDice            [2]int                    `json:"lastUtilityDice,omitempty"`
	LastCard                   *MonopolyCardSpec         `json:"lastCard,omitempty"`
	LastCardPlayerID           string                    `json:"-"`
	LastCardTileIndex          *int                      `json:"-"`
	PendingCard                *PendingCardState         `json:"pendingCard,omitempty"`
	PendingJailEntry           *PendingJailEntryState    `json:"pendingJailEntry,omitempty"`
	PendingTaxChoice           *PendingTaxChoiceState    `json:"pendingTaxChoice,omitempty"`
	PendingBuyTileID           *int                      `json:"pendingBuyTileId,omitempty"`
	PendingUtilityTileID       *int                      `json:"pendingUtilityTileId,omitempty"`
	BankHouses                 int                       `json:"bankHouses"`
	BankHotels                 int                       `json:"bankHotels"`
	FreeParkingPot             int                       `json:"freeParkingPot"`
	Players                    []PlayerState             `json:"players"`
	Properties                 map[int]*PropertyState    `json:"properties"`
	ChanceDeck                 []string                  `json:"-"`
	CommunityDeck              []string                  `json:"-"`
	Auction                    *AuctionState             `json:"auction,omitempty"`
	PendingTrade               *TradeOffer               `json:"pendingTrade,omitempty"`
	PendingDebt                *PendingDebt              `json:"pendingDebt,omitempty"`
	DebtQueue                  []PendingDebt             `json:"-"`
	PendingMortgageTransfers   []PendingMortgageTransfer `json:"pendingMortgageTransfers,omitempty"`
	RollOffHistory             []RollOffRound            `json:"rollOffHistory,omitempty"`
	Events                     []GameEvent               `json:"events"`
	EventSeq                   int64                     `json:"eventSeq"`
	WinnerID                   string                    `json:"winnerId,omitempty"`
	EndReason                  string                    `json:"endReason,omitempty"`
	FinalStandings             []PlayerStanding          `json:"finalStandings,omitempty"`
	EliminationCounter         int                       `json:"-"`

	rng        *rand.Rand
	diceRoller DiceRoller
}
