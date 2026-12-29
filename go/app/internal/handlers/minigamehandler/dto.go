package minigamehandler

import (
	"fmt"
	"strings"
	"time"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/minigame/monopoly"
)

// RoomPlayerSummaryDTO matches web/mobile RoomPlayerSummary wire contracts.
type RoomPlayerSummaryDTO struct {
	ID            string                 `json:"id"`
	PlayerType    monopoly.PlayerType    `json:"playerType"`
	PlayerID      *string                `json:"playerId"`
	DisplayName   string                 `json:"displayName"`
	Username      *string                `json:"username"`
	AvatarURL     *string                `json:"avatarUrl"`
	AvatarSeed    *string                `json:"avatarSeed"`
	TokenID       monopoly.TokenID       `json:"tokenId"`
	BotDifficulty monopoly.BotDifficulty `json:"botDifficulty,omitempty"`
	IsHost        bool                   `json:"isHost"`
	Ready         bool                   `json:"ready"`
	Connected     bool                   `json:"connected"`
}

// PlayerStateDTO matches web/mobile PlayerState wire contracts.
type PlayerStateDTO struct {
	ID                    string                 `json:"id"`
	PlayerType            monopoly.PlayerType    `json:"playerType"`
	PlayerID              *string                `json:"playerId"`
	DisplayName           string                 `json:"displayName"`
	Username              *string                `json:"username"`
	AvatarURL             *string                `json:"avatarUrl"`
	AvatarSeed            *string                `json:"avatarSeed"`
	TokenID               monopoly.TokenID       `json:"tokenId"`
	BotDifficulty         monopoly.BotDifficulty `json:"botDifficulty,omitempty"`
	SeatIndex             int                    `json:"seatIndex"`
	Position              int                    `json:"position"`
	Cash                  int                    `json:"cash"`
	InJail                bool                   `json:"inJail"`
	JailTurns             int                    `json:"jailTurns"`
	GOOJFCards            []string               `json:"goojfCards"`
	DoublesCount          int                    `json:"doublesCount"`
	Bankrupt              bool                   `json:"bankrupt"`
	BankruptOrder         *int                   `json:"bankruptOrder"`
	BankruptciesInflicted int                    `json:"bankruptciesInflicted"`
	Connected             bool                   `json:"connected"`
	Ready                 bool                   `json:"ready"`
}

// PropertyStateDTO matches web/mobile PropertyState (houses: 0..4, hotel: bool).
type PropertyStateDTO struct {
	TileIndex int     `json:"tileIndex"`
	OwnerID   *string `json:"ownerId"`
	Houses    int     `json:"houses"`
	Hotel     bool    `json:"hotel"`
	Mortgaged bool    `json:"mortgaged"`
}

// AuctionStateDTO matches web/mobile AuctionState.
type AuctionStateDTO struct {
	ID                        string   `json:"id"`
	TileIndex                 int      `json:"tileIndex"`
	Reason                    string   `json:"reason"`
	QueueRemainingTileIndices []int    `json:"queueRemainingTileIndices"`
	CurrentBid                int      `json:"currentBid"`
	MinNextBid                int      `json:"minNextBid"`
	HighestBidderID           *string  `json:"highestBidderId"`
	ActiveBidderIDs           []string `json:"activeBidderIds"`
	PassedPlayerIDs           []string `json:"passedPlayerIds"`
	CurrentBidderID           *string  `json:"currentBidderId"`
	StartedAt                 string   `json:"startedAt"`
}

// TradeOfferDTO matches web/mobile TradeOffer.
type TradeOfferDTO struct {
	ID           string `json:"id"`
	FromPlayerID string `json:"fromPlayerId"`
	ToPlayerID   string `json:"toPlayerId"`
	OfferCash    int    `json:"offerCash"`
	RequestCash  int    `json:"requestCash"`
	OfferTiles   []int  `json:"offerTiles"`
	RequestTiles []int  `json:"requestTiles"`
	OfferGOOJF   int    `json:"offerGoojf"`
	RequestGOOJF int    `json:"requestGoojf"`
	Status       string `json:"status"`
	CreatedAt    string `json:"createdAt"`
}

// PendingDebtDTO matches web/mobile PendingDebt.
type PendingDebtDTO struct {
	ID                string                        `json:"id"`
	DebtorID          string                        `json:"debtorId"`
	CreditorID        *string                       `json:"creditorId"`
	CreditorSplit     []monopoly.CreditorObligation `json:"creditorSplit,omitempty"`
	Amount            int                           `json:"amount"`
	Reason            string                        `json:"reason"`
	GoesToFreeParking bool                          `json:"goesToFreeParking"`
	CardLocked        bool                          `json:"cardLocked"`
	ResumePhase       string                        `json:"resumePhase"`
	PendingJailRoll   []int                         `json:"pendingJailRoll,omitempty"`
}

// PendingMortgageTransferDTO matches web/mobile PendingMortgageTransfer.
type PendingMortgageTransferDTO struct {
	ID                 string `json:"id"`
	PlayerID           string `json:"playerId"`
	TileIndex          int    `json:"tileIndex"`
	MortgagePrincipal  int    `json:"mortgagePrincipal"`
	TransferFee10      int    `json:"transferFee10"`
	UnmortgageTotal110 int    `json:"unmortgageTotal110"`
	Source             string `json:"source"`
}

// DrawnCardDisplayDTO matches web/mobile DrawnCardDisplay.
type DrawnCardDisplayDTO struct {
	Card      monopoly.MonopolyCardSpec `json:"card"`
	PlayerID  string                    `json:"playerId"`
	TileIndex *int                      `json:"tileIndex,omitempty"`
	DiceSum   int                       `json:"diceSum,omitempty"`
	Sentiment monopoly.CardSentiment    `json:"sentiment"`
}

// GameEventDTO matches web/mobile GameEvent.
type GameEventDTO struct {
	Seq       int64                  `json:"seq"`
	Type      string                 `json:"type"`
	ActorID   *string                `json:"actorId"`
	TileIndex *int                   `json:"tileIndex,omitempty"`
	Amount    *int                   `json:"amount,omitempty"`
	Dice      []int                  `json:"dice,omitempty"`
	CardID    string                 `json:"cardId,omitempty"`
	Sentiment monopoly.CardSentiment `json:"sentiment,omitempty"`
	MessageVi string                 `json:"messageVi"`
	MessageEn string                 `json:"messageEn"`
	Timestamp string                 `json:"timestamp"`
}

// FinalStandingDTO matches web/mobile FinalStanding.
type FinalStandingDTO struct {
	PlayerID              string              `json:"playerId"`
	PlayerType            monopoly.PlayerType `json:"playerType"`
	DisplayName           string              `json:"displayName"`
	TokenID               monopoly.TokenID    `json:"tokenId"`
	Placement             int                 `json:"placement"`
	NetWorth              int                 `json:"netWorth"`
	FinalCash             int                 `json:"finalCash"`
	PropertiesOwned       int                 `json:"propertiesOwned"`
	MonopoliesCount       int                 `json:"monopoliesCount"`
	BankruptciesInflicted int                 `json:"bankruptciesInflicted"`
	Score                 int                 `json:"score"`
	EloDelta              int                 `json:"eloDelta"`
}

// MonopolyGameStateDTO matches web/mobile MonopolyGameState wire schema 100%.
type MonopolyGameStateDTO struct {
	GameID                   string                       `json:"gameId"`
	RoomCode                 string                       `json:"roomCode"`
	Mode                     string                       `json:"mode"`
	RuleMode                 monopoly.RuleMode            `json:"ruleMode"`
	Rules                    monopoly.GameRulesConfig     `json:"rules"`
	BotDifficulty            monopoly.BotDifficulty       `json:"botDifficulty"`
	Phase                    string                       `json:"phase"`
	TurnNumber               int                          `json:"turnNumber"`
	RoundNumber              int                          `json:"roundNumber"`
	CurrentPlayerIndex       int                          `json:"currentPlayerIndex"`
	Players                  []PlayerStateDTO             `json:"players"`
	Properties               map[int]PropertyStateDTO     `json:"properties"`
	BankHousesRemaining      int                          `json:"bankHousesRemaining"`
	BankHotelsRemaining      int                          `json:"bankHotelsRemaining"`
	FreeParkingPot           int                          `json:"freeParkingPot"`
	LastDice                 []int                        `json:"lastDice"`
	LastDiceWasDoubles       bool                         `json:"lastDiceWasDoubles"`
	CanRollAgain             bool                         `json:"canRollAgain"`
	HasRolledThisTurn        bool                         `json:"hasRolledThisTurn"`
	PendingBuyTileIndex      *int                         `json:"pendingBuyTileIndex"`
	ActiveAuction            *AuctionStateDTO             `json:"activeAuction"`
	ActiveTrade              *TradeOfferDTO               `json:"activeTrade"`
	PendingDebt              *PendingDebtDTO              `json:"pendingDebt"`
	PendingMortgageTransfers []PendingMortgageTransferDTO    `json:"pendingMortgageTransfers"`
	LastDrawnCard            *DrawnCardDisplayDTO            `json:"lastDrawnCard"`
	PendingJailEntry         *monopoly.PendingJailEntryState `json:"pendingJailEntry"`
	PendingTaxChoice         *monopoly.PendingTaxChoiceState `json:"pendingTaxChoice"`
	PendingUtilityRoll       bool                            `json:"pendingUtilityRoll"`
	Events                   []GameEventDTO                  `json:"events"`
	NextEventSeq             int64                        `json:"nextEventSeq"`
	WinnerID                 *string                      `json:"winnerId"`
	Standings                []FinalStandingDTO           `json:"standings"`
	RollOffHistory           []monopoly.RollOffRound      `json:"rollOffHistory,omitempty"`
	StartedAt                string                       `json:"startedAt"`
	FinishedAt               *string                      `json:"finishedAt"`
	Version                  int64                        `json:"version"`
}

// RoomSnapshotDTO matches web/mobile RoomSnapshot wire schema 100%.
type RoomSnapshotDTO struct {
	ID            string                   `json:"id"`
	Code          string                   `json:"code"`
	Name          string                   `json:"name"`
	HostPlayerID  string                   `json:"hostPlayerId"`
	Status        string                   `json:"status"` // "waiting" | "playing" | "finished"
	Mode          string                   `json:"mode"`   // "solo_ai" | "online_pvp" | "online_mixed"
	RuleMode      monopoly.RuleMode        `json:"ruleMode"`
	Rules         monopoly.GameRulesConfig `json:"rules"`
	MaxPlayers    int                      `json:"maxPlayers"`
	IsPrivate     bool                     `json:"isPrivate"`
	BotDifficulty monopoly.BotDifficulty   `json:"botDifficulty"`
	Players       []RoomPlayerSummaryDTO   `json:"players"`
	GameState     *MonopolyGameStateDTO    `json:"gameState"`
	Version       int64                    `json:"version"`
	CreatedAt     string                   `json:"createdAt"`
	UpdatedAt     string                   `json:"updatedAt"`
}

func optStringPtr(s string) *string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func mapWireEventType(raw string) string {
	switch raw {
	case "go_salary":
		return "passed_go"
	case "rent_charged", "utility_card_rent":
		return "rent_paid"
	case "no_rent_owner_in_jail":
		return "rent_waived"
	case "tax_due":
		return "tax_paid"
	case "free_parking_pot":
		return "free_parking_won"
	case "build_house":
		return "house_built"
	case "sell_house", "sell_house_shortage":
		return "house_sold"
	case "mortgage":
		return "property_mortgaged"
	case "unmortgage":
		return "property_unmortgaged"
	case "mortgage_transfer_kept", "mortgage_transfer_unmortgaged":
		return "mortgage_transfer_resolved"
	case "mortgage_transfer_debt", "jail_forced_bail_debt":
		return "debt_created"
	case "auction_no_bids":
		return "auction_unsold"
	case "jail_bail_paid", "jail_goojf_used", "jail_doubles_escape", "jail_forced_bail":
		return "left_jail"
	case "bankruptcy", "bankruptcy_bank", "bankruptcy_multi_creditor":
		return "player_bankrupt"
	default:
		return raw
	}
}

func mapWirePhase(g *monopoly.GameState) string {
	if g.Phase == monopoly.PhaseGameOver {
		return "game_over"
	}
	if g.PendingTrade != nil && (g.Phase == monopoly.PhasePreRoll ||
		g.Phase == monopoly.PhaseBuyOrAuction ||
		g.Phase == monopoly.PhasePostRoll ||
		g.Phase == monopoly.PhaseDebtResolution) {
		return "trade_pending"
	}
	switch g.Phase {
	case monopoly.PhasePreRoll:
		if len(g.Players) > 0 && g.CurrentPlayerIdx >= 0 && g.CurrentPlayerIdx < len(g.Players) && g.Players[g.CurrentPlayerIdx].InJail {
			return "jail_decision"
		}
		return "pre_roll"
	case monopoly.PhaseBuyOrAuction:
		return "buy_decision"
	case monopoly.PhaseAuction:
		return "auction"
	case monopoly.PhaseCardReveal:
		return "card_reveal"
	case monopoly.PhaseUtilityCardRoll:
		return "utility_card_roll"
	case monopoly.PhaseJailEntryGOOJF:
		return "jail_entry_confirm"
	case monopoly.PhaseTaxChoice:
		return "tax_choice"
	case monopoly.PhaseDebtResolution:
		return "debt_resolution"
	case monopoly.PhaseMortgageTransfer:
		return "mortgage_transfer"
	case monopoly.PhasePostRoll:
		return "turn_end"
	default:
		return string(g.Phase)
	}
}

func buildGameStateDTO(room *monopolyRoom, g *monopoly.GameState) *MonopolyGameStateDTO {
	if g == nil {
		return nil
	}
	nowISO := formatTimeISO(room.UpdatedAt)

	players := make([]PlayerStateDTO, len(g.Players))
	for i, p := range g.Players {
		goojf := make([]string, len(p.GOOJFCards))
		for j, c := range p.GOOJFCards {
			goojf[j] = string(c.Deck)
		}
		var bOrder *int
		if p.EliminationOrder > 0 {
			v := p.EliminationOrder
			bOrder = &v
		}
		var pidPtr *string
		if p.PlayerType != monopoly.PlayerTypeBot && p.ID != "" {
			cp := p.ID
			pidPtr = &cp
		}
		doublesCnt := 0
		if i == g.CurrentPlayerIdx {
			doublesCnt = g.ConsecutiveDoubles
		}
		players[i] = PlayerStateDTO{
			ID:                    p.ID,
			PlayerType:            p.PlayerType,
			PlayerID:              pidPtr,
			DisplayName:           p.DisplayName,
			Username:              optStringPtr(p.Username),
			AvatarURL:             optStringPtr(p.AvatarURL),
			AvatarSeed:            optStringPtr(p.AvatarSeed),
			TokenID:               p.TokenID,
			BotDifficulty:         p.BotDifficulty,
			SeatIndex:             p.SeatIndex,
			Position:              p.Position,
			Cash:                  p.Cash,
			InJail:                p.InJail,
			JailTurns:             p.JailTurns,
			GOOJFCards:            goojf,
			DoublesCount:          doublesCnt,
			Bankrupt:              p.Bankrupt,
			BankruptOrder:         bOrder,
			BankruptciesInflicted: p.BankruptciesInflicted,
			Connected:             true,
			Ready:                 true,
		}
	}

	props := make(map[int]PropertyStateDTO, len(g.Properties))
	for tid, prop := range g.Properties {
		hotel := prop.Houses >= 5
		houses := prop.Houses
		if hotel {
			houses = 0
		}
		props[tid] = PropertyStateDTO{
			TileIndex: tid,
			OwnerID:   optStringPtr(prop.OwnerID),
			Houses:    houses,
			Hotel:     hotel,
			Mortgaged: prop.Mortgaged,
		}
	}

	var lastDice []int
	lastDoubles := false
	if g.LastDice[0] > 0 && g.LastDice[1] > 0 {
		lastDice = []int{g.LastDice[0], g.LastDice[1]}
		lastDoubles = g.LastDice[0] == g.LastDice[1]
	}

	var activeAuction *AuctionStateDTO
	if g.Auction != nil {
		a := g.Auction
		passedSet := make(map[string]bool, len(a.PassedPlayerIDs))
		for _, pid := range a.PassedPlayerIDs {
			passedSet[pid] = true
		}
		activeIDs := make([]string, 0, len(a.EligiblePlayerIDs))
		for _, pid := range a.EligiblePlayerIDs {
			if !passedSet[pid] {
				activeIDs = append(activeIDs, pid)
			}
		}
		queueRest := a.QueueTileIDs
		if queueRest == nil {
			queueRest = []int{}
		}
		activeAuction = &AuctionStateDTO{
			ID:                        fmt.Sprintf("auc_%d_%d", a.TileID, g.EventSeq),
			TileIndex:                 a.TileID,
			Reason:                    a.Reason,
			QueueRemainingTileIndices: queueRest,
			CurrentBid:                a.HighestBid,
			MinNextBid:                a.MinNextBid,
			HighestBidderID:           optStringPtr(a.HighestBidderID),
			ActiveBidderIDs:           activeIDs,
			PassedPlayerIDs:           a.PassedPlayerIDs,
			CurrentBidderID:           optStringPtr(a.CurrentBidderID),
			StartedAt:                 nowISO,
		}
	}

	var activeTrade *TradeOfferDTO
	if g.PendingTrade != nil {
		t := g.PendingTrade
		offerTiles := t.OfferTileIDs
		if offerTiles == nil {
			offerTiles = []int{}
		}
		reqTiles := t.RequestTileIDs
		if reqTiles == nil {
			reqTiles = []int{}
		}
		activeTrade = &TradeOfferDTO{
			ID:           t.ID,
			FromPlayerID: t.FromPlayerID,
			ToPlayerID:   t.ToPlayerID,
			OfferCash:    t.OfferCash,
			RequestCash:  t.RequestCash,
			OfferTiles:   offerTiles,
			RequestTiles: reqTiles,
			OfferGOOJF:   t.OfferGOOJF,
			RequestGOOJF: t.RequestGOOJF,
			Status:       t.Status,
			CreatedAt:    nowISO,
		}
	}

	var pendingDebt *PendingDebtDTO
	if g.PendingDebt != nil {
		d := g.PendingDebt
		var credPtr *string
		if d.CreditorID != "" && d.CreditorID != "multi" {
			cp := d.CreditorID
			credPtr = &cp
		}
		var jailRoll []int
		if d.FromJailThirdFail {
			jailRoll = []int{d.PendingJailMoveDice[0], d.PendingJailMoveDice[1]}
		}
		pendingDebt = &PendingDebtDTO{
			ID:                fmt.Sprintf("debt_%s_%d", d.DebtorID, d.Amount),
			DebtorID:          d.DebtorID,
			CreditorID:        credPtr,
			CreditorSplit:     d.Creditors,
			Amount:            d.Amount,
			Reason:            d.Reason,
			GoesToFreeParking: d.ToFreeParkingPot,
			CardLocked:        strings.Contains(d.Reason, "nhà") || strings.Contains(d.Reason, "sửa"),
			ResumePhase:       "turn_end",
			PendingJailRoll:   jailRoll,
		}
	}

	transfers := make([]PendingMortgageTransferDTO, len(g.PendingMortgageTransfers))
	for i, mt := range g.PendingMortgageTransfers {
		transfers[i] = PendingMortgageTransferDTO{
			ID:                 fmt.Sprintf("mt_%d_%d", mt.TileID, i),
			PlayerID:           mt.OwnerID,
			TileIndex:          mt.TileID,
			MortgagePrincipal:  mt.MortgageValue,
			TransferFee10:      mt.TransferFee,
			UnmortgageTotal110: mt.UnmortgageCost,
			Source:             mt.Source,
		}
	}

	var drawnCard *DrawnCardDisplayDTO
	if g.PendingCard != nil {
		ti := g.PendingCard.TileIndex
		sent := g.PendingCard.Sentiment
		if sent == "" {
			sent = monopoly.SentimentNeutral
		}
		cardCopy := g.PendingCard.Card
		if cardCopy.Sentiment == "" {
			cardCopy.Sentiment = sent
		}
		drawnCard = &DrawnCardDisplayDTO{
			Card:      cardCopy,
			PlayerID:  g.PendingCard.PlayerID,
			TileIndex: &ti,
			DiceSum:   g.PendingCard.DiceSum,
			Sentiment: sent,
		}
	} else if g.LastCard != nil {
		actorID := g.LastCardPlayerID
		if actorID == "" && len(g.Players) > 0 && g.CurrentPlayerIdx >= 0 && g.CurrentPlayerIdx < len(g.Players) {
			actorID = g.Players[g.CurrentPlayerIdx].ID
		}
		var tileIdxPtr *int
		if g.LastCardTileIndex != nil {
			ti := *g.LastCardTileIndex
			tileIdxPtr = &ti
		}
		sent := g.LastCard.Sentiment
		if sent == "" {
			sent = monopoly.SentimentNeutral
		}
		cardCopy := *g.LastCard
		if cardCopy.Sentiment == "" {
			cardCopy.Sentiment = sent
		}
		drawnCard = &DrawnCardDisplayDTO{
			Card:      cardCopy,
			PlayerID:  actorID,
			TileIndex: tileIdxPtr,
			Sentiment: sent,
		}
	}

	var pendingJailEntry *monopoly.PendingJailEntryState
	if g.PendingJailEntry != nil {
		cp := *g.PendingJailEntry
		pendingJailEntry = &cp
	}
	var pendingTaxChoice *monopoly.PendingTaxChoiceState
	if g.PendingTaxChoice != nil {
		cp := *g.PendingTaxChoice
		pendingTaxChoice = &cp
	}

	events := make([]GameEventDTO, len(g.Events))
	for i, ev := range g.Events {
		var amtPtr *int
		if ev.Amount != 0 {
			a := ev.Amount
			amtPtr = &a
		}
		events[i] = GameEventDTO{
			Seq:       ev.Seq,
			Type:      mapWireEventType(ev.Type),
			ActorID:   optStringPtr(ev.ActorID),
			TileIndex: ev.TileID,
			Amount:    amtPtr,
			Dice:      ev.Dice,
			CardID:    ev.CardID,
			Sentiment: ev.Sentiment,
			MessageVi: ev.Message,
			MessageEn: ev.Message,
			Timestamp: nowISO,
		}
	}

	standings := make([]FinalStandingDTO, len(g.FinalStandings))
	for i, s := range g.FinalStandings {
		standings[i] = FinalStandingDTO{
			PlayerID:              s.PlayerID,
			PlayerType:            s.PlayerType,
			DisplayName:           s.DisplayName,
			TokenID:               s.TokenID,
			Placement:             s.Placement,
			NetWorth:              s.NetWorth,
			FinalCash:             s.FinalCash,
			PropertiesOwned:       s.PropertiesOwned,
			MonopoliesCount:       s.MonopoliesCount,
			BankruptciesInflicted: s.BankruptciesInflicted,
			Score:                 s.Score,
			EloDelta:              s.EloDelta,
		}
	}

	roundNum := 1
	if len(g.Players) > 0 {
		roundNum = ((g.TurnNumber - 1) / len(g.Players)) + 1
	}
	var finishedAt *string
	if room.FinishedAt != nil {
		s := formatTimeISO(*room.FinishedAt)
		finishedAt = &s
	}

	wirePhase := mapWirePhase(g)
	return &MonopolyGameStateDTO{
		GameID:                   g.ID,
		RoomCode:                 room.Code,
		Mode:                     room.WireMode,
		RuleMode:                 g.RuleMode,
		Rules:                    g.Rules,
		BotDifficulty:            g.BotDifficulty,
		Phase:                    wirePhase,
		TurnNumber:               g.TurnNumber,
		RoundNumber:              roundNum,
		CurrentPlayerIndex:       g.CurrentPlayerIdx,
		Players:                  players,
		Properties:               props,
		BankHousesRemaining:      g.BankHouses,
		BankHotelsRemaining:      g.BankHotels,
		FreeParkingPot:           g.FreeParkingPot,
		LastDice:                 lastDice,
		LastDiceWasDoubles:       lastDoubles,
		CanRollAgain:             g.HasExtraRoll,
		HasRolledThisTurn:        wirePhase == "turn_end" || wirePhase == "buy_decision" || wirePhase == "card_reveal" || wirePhase == "utility_card_roll" || wirePhase == "jail_entry_confirm" || wirePhase == "tax_choice",
		PendingBuyTileIndex:      g.PendingBuyTileID,
		ActiveAuction:            activeAuction,
		ActiveTrade:              activeTrade,
		PendingDebt:              pendingDebt,
		PendingMortgageTransfers: transfers,
		LastDrawnCard:            drawnCard,
		PendingJailEntry:         pendingJailEntry,
		PendingTaxChoice:         pendingTaxChoice,
		PendingUtilityRoll:       g.Phase == monopoly.PhaseUtilityCardRoll,
		Events:                   events,
		NextEventSeq:             g.EventSeq + 1,
		WinnerID:                 optStringPtr(g.WinnerID),
		Standings:                standings,
		RollOffHistory:           g.RollOffHistory,
		StartedAt:                formatTimeISO(room.StartedAt),
		FinishedAt:               finishedAt,
		Version:                  room.Version,
	}
}

// wireActionRequest accepts both Go-native and frontend/mobile action field aliases.
type wireActionRequest struct {
	Type           string `json:"type"`
	TileID         *int   `json:"tileId,omitempty"`
	TileIndex      *int   `json:"tileIndex,omitempty"`
	Amount         int    `json:"amount,omitempty"`
	Choice         string `json:"choice,omitempty"`
	TaxChoice      string `json:"taxChoice,omitempty"`
	ToPlayerID     string `json:"toPlayerId,omitempty"`
	OfferCash      int    `json:"offerCash,omitempty"`
	RequestCash    int    `json:"requestCash,omitempty"`
	OfferTileIDs   []int  `json:"offerTileIds,omitempty"`
	OfferTiles     []int  `json:"offerTiles,omitempty"`
	RequestTileIDs []int  `json:"requestTileIds,omitempty"`
	RequestTiles   []int  `json:"requestTiles,omitempty"`
	OfferGOOJF     int    `json:"offerGoojf,omitempty"`
	RequestGOOJF   int    `json:"requestGoojf,omitempty"`
}

func (w wireActionRequest) toEngineAction(g *monopoly.GameState) (monopoly.ActionPayload, bool) {
	tilePtr := w.TileID
	if tilePtr == nil {
		tilePtr = w.TileIndex
	}
	offerTiles := w.OfferTileIDs
	if len(offerTiles) == 0 && len(w.OfferTiles) > 0 {
		offerTiles = w.OfferTiles
	}
	reqTiles := w.RequestTileIDs
	if len(reqTiles) == 0 && len(w.RequestTiles) > 0 {
		reqTiles = w.RequestTiles
	}

	rawType := strings.ToLower(strings.TrimSpace(w.Type))
	var actType monopoly.ActionType
	switch rawType {
	case "roll_dice", "roll_jail_doubles":
		actType = monopoly.ActionRollDice
	case "roll_utility_dice":
		actType = monopoly.ActionRollUtilityDice
	case "acknowledge_card":
		if g != nil && g.Phase == monopoly.PhaseUtilityCardRoll {
			actType = monopoly.ActionRollUtilityDice
		} else {
			actType = monopoly.ActionAcknowledgeCard
		}
	case "confirm_jail_use_goojf":
		actType = monopoly.ActionConfirmJailUseGOOJF
	case "confirm_jail_enter", "decline_jail_goojf":
		actType = monopoly.ActionConfirmJailEnter
	case "choose_income_tax":
		actType = monopoly.ActionChooseIncomeTax
	case "pay_bail", "pay_jail_bail":
		actType = monopoly.ActionPayBail
	case "use_goojf", "use_jail_card":
		if g != nil && g.Phase == monopoly.PhaseJailEntryGOOJF {
			actType = monopoly.ActionConfirmJailUseGOOJF
		} else {
			actType = monopoly.ActionUseGOOJF
		}
	case "buy_property":
		actType = monopoly.ActionBuyProperty
	case "decline_property":
		actType = monopoly.ActionDeclineProperty
	case "auction_bid":
		actType = monopoly.ActionAuctionBid
	case "auction_pass":
		actType = monopoly.ActionAuctionPass
	case "build_house":
		actType = monopoly.ActionBuildHouse
	case "sell_house":
		actType = monopoly.ActionSellHouse
	case "mortgage", "mortgage_property":
		actType = monopoly.ActionMortgage
	case "unmortgage", "unmortgage_property":
		actType = monopoly.ActionUnmortgage
	case "resolve_mortgage_transfer":
		actType = monopoly.ActionResolveMortgageTransfer
	case "propose_trade":
		actType = monopoly.ActionProposeTrade
	case "accept_trade":
		actType = monopoly.ActionAcceptTrade
	case "reject_trade":
		actType = monopoly.ActionRejectTrade
	case "cancel_trade":
		actType = monopoly.ActionCancelTrade
	case "pay_debt":
		actType = monopoly.ActionPayDebt
	case "declare_bankruptcy":
		actType = monopoly.ActionDeclareBankruptcy
	case "end_turn":
		actType = monopoly.ActionEndTurn
	default:
		actType = monopoly.ActionType(rawType)
	}

	taxChoice := strings.TrimSpace(w.TaxChoice)
	if taxChoice == "" && actType == monopoly.ActionChooseIncomeTax {
		taxChoice = strings.TrimSpace(w.Choice)
	}

	return monopoly.ActionPayload{
		Type:           actType,
		TileID:         tilePtr,
		Amount:         w.Amount,
		Choice:         strings.TrimSpace(w.Choice),
		TaxChoice:      taxChoice,
		ToPlayerID:     strings.TrimSpace(w.ToPlayerID),
		OfferCash:      w.OfferCash,
		RequestCash:    w.RequestCash,
		OfferTileIDs:   offerTiles,
		RequestTileIDs: reqTiles,
		OfferGOOJF:     w.OfferGOOJF,
		RequestGOOJF:   w.RequestGOOJF,
	}, false
}

func formatDurationSecs(start, end time.Time) int {
	if end.Before(start) {
		return 0
	}
	return int(end.Sub(start).Seconds())
}
