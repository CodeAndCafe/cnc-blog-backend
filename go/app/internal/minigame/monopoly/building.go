package monopoly

import (
	"fmt"
	"sort"
)

// HasMonopoly reports whether playerID owns every tile in color group (street groups only).
func (g *GameState) HasMonopoly(playerID string, group ColorGroup) bool {
	if group == ColorNone || group == ColorRailroad || group == ColorUtility {
		return false
	}
	tiles := GetColorGroupTiles(group)
	if len(tiles) == 0 {
		return false
	}
	for _, tid := range tiles {
		prop := g.Properties[tid]
		if prop == nil || prop.OwnerID != playerID {
			return false
		}
	}
	return true
}

// AnyGroupMortgaged reports whether any tile in group is currently mortgaged.
func (g *GameState) AnyGroupMortgaged(group ColorGroup) bool {
	for _, tid := range GetColorGroupTiles(group) {
		if prop := g.Properties[tid]; prop != nil && prop.Mortgaged {
			return true
		}
	}
	return false
}

// AnyGroupHasBuildings reports whether any tile in group currently has houses or a hotel.
func (g *GameState) AnyGroupHasBuildings(group ColorGroup) bool {
	if group == ColorNone || group == ColorRailroad || group == ColorUtility {
		return false
	}
	for _, tid := range GetColorGroupTiles(group) {
		if prop := g.Properties[tid]; prop != nil && prop.Houses > 0 {
			return true
		}
	}
	return false
}

// CountOwnedInGroup counts how many tiles in group are owned by playerID (including mortgaged tiles).
func (g *GameState) CountOwnedInGroup(playerID string, group ColorGroup) int {
	count := 0
	for _, tid := range GetColorGroupTiles(group) {
		if prop := g.Properties[tid]; prop != nil && prop.OwnerID == playerID {
			count++
		}
	}
	return count
}

// CountPlayerMonopolies returns the number of complete street color groups owned by playerID.
func (g *GameState) CountPlayerMonopolies(playerID string) int {
	count := 0
	for _, grp := range StreetColorGroups {
		if g.HasMonopoly(playerID, grp) {
			count++
		}
	}
	return count
}

// CountPlayerProperties returns the total number of properties (streets, RRs, utilities) owned by playerID.
func (g *GameState) CountPlayerProperties(playerID string) int {
	count := 0
	for _, prop := range g.Properties {
		if prop.OwnerID == playerID {
			count++
		}
	}
	return count
}

// CountPlayerBuildings returns total houses (1..4 per tile) and hotels (tiles with Houses==5) owned by playerID.
func (g *GameState) CountPlayerBuildings(playerID string) (houses int, hotels int) {
	for _, prop := range g.Properties {
		if prop.OwnerID != playerID {
			continue
		}
		if prop.Houses == 5 {
			hotels++
		} else if prop.Houses > 0 {
			houses += prop.Houses
		}
	}
	return houses, hotels
}

// CalcPlayerNetWorth returns authoritative player Net Worth in K:
// cash + unmortgaged tile list price + mortgaged tile mortgage value + building purchase value.
// Bankrupt players always have 0 Net Worth.
func (g *GameState) CalcPlayerNetWorth(playerID string) int {
	p, _ := g.findPlayer(playerID)
	if p == nil || p.Bankrupt {
		return 0
	}
	total := p.Cash
	for tid, prop := range g.Properties {
		if prop.OwnerID != playerID {
			continue
		}
		tile := VietnamBoard[tid]
		if prop.Mortgaged {
			total += tile.MortgageValue
		} else {
			total += tile.Price
		}
		if prop.Houses > 0 {
			total += prop.Houses * tile.HouseCost
		}
	}
	return total
}

// MaxLiquidatableCash returns the maximum cash playerID can raise by selling all buildings (50% refund)
// and mortgaging all unmortgaged properties (50% list price), plus current cash.
func (g *GameState) MaxLiquidatableCash(playerID string) int {
	p, _ := g.findPlayer(playerID)
	if p == nil || p.Bankrupt {
		return 0
	}
	total := p.Cash
	for tid, prop := range g.Properties {
		if prop.OwnerID != playerID {
			continue
		}
		tile := VietnamBoard[tid]
		if prop.Houses > 0 {
			total += prop.Houses * (tile.HouseCost / 2)
		}
		if !prop.Mortgaged {
			total += tile.MortgageValue
		}
	}
	return total
}

// UnmortgageCost returns 110% of the tile's mortgage value (55% of list price).
func UnmortgageCost(tile BoardTileSpec) int {
	return tile.MortgageValue + tile.MortgageValue/10
}

// MortgageTransferFee returns the 10% interest fee due immediately upon receiving a mortgaged property.
func MortgageTransferFee(tile BoardTileSpec) int {
	return tile.MortgageValue / 10
}

func (g *GameState) canManageAssets(playerID string) error {
	if g.Phase == PhaseGameOver {
		return ErrGameAlreadyOver
	}
	p, _ := g.findPlayer(playerID)
	if p == nil || p.Bankrupt {
		return ErrNotYourTurn
	}
	switch g.Phase {
	case PhasePreRoll, PhasePostRoll, PhaseBuyOrAuction:
		if g.currentPlayer().ID != playerID {
			return ErrNotYourTurn
		}
		return nil
	case PhaseDebtResolution:
		if g.PendingDebt == nil || g.PendingDebt.DebtorID != playerID {
			return ErrNotYourTurn
		}
		return nil
	case PhaseMortgageTransfer:
		if len(g.PendingMortgageTransfers) == 0 || g.PendingMortgageTransfers[0].OwnerID != playerID {
			return ErrNotYourTurn
		}
		return nil
	default:
		return ErrInvalidPhase
	}
}

// CanBuildOnTile validates all official Monopoly building rules for playerID on tileID.
func (g *GameState) CanBuildOnTile(playerID string, tileID int) error {
	if g.Phase != PhasePreRoll && g.Phase != PhasePostRoll && g.Phase != PhaseBuyOrAuction {
		return ErrInvalidPhase
	}
	if g.currentPlayer().ID != playerID {
		return ErrNotYourTurn
	}
	p, _ := g.findPlayer(playerID)
	if p == nil || p.Bankrupt {
		return ErrNotYourTurn
	}
	tile, ok := GetTile(tileID)
	if !ok || tile.Type != TileTypeProperty {
		return ErrInvalidTile
	}
	prop := g.Properties[tileID]
	if prop == nil || prop.OwnerID != playerID {
		return ErrNotPropertyOwner
	}
	if !g.HasMonopoly(playerID, tile.Group) {
		return ErrMonopolyRequired
	}
	if g.AnyGroupMortgaged(tile.Group) {
		return ErrGroupMortgaged
	}
	if prop.Houses >= 5 {
		return ErrMaxDevelopment
	}
	// Even building: target tile must be at the minimum development level in its color group.
	minLevel := 5
	for _, siblingID := range GetColorGroupTiles(tile.Group) {
		if sp := g.Properties[siblingID]; sp != nil && sp.Houses < minLevel {
			minLevel = sp.Houses
		}
	}
	if prop.Houses > minLevel {
		return ErrUnevenBuilding
	}
	if p.Cash < tile.HouseCost {
		return ErrInsufficientFunds
	}
	// Strict Bank supply (32 Houses / 12 Hotels). No skipping intermediate houses to hotel.
	if prop.Houses < 4 {
		if g.BankHouses < 1 {
			return ErrBankSupplyExhausted
		}
	} else {
		if g.BankHotels < 1 {
			return ErrBankSupplyExhausted
		}
	}
	return nil
}

// BuildHouse constructs 1 house (or upgrades 4 houses to 1 hotel) on tileID.
func (g *GameState) BuildHouse(playerID string, tileID int) (*GameEvent, error) {
	if err := g.CanBuildOnTile(playerID, tileID); err != nil {
		return nil, err
	}
	p, _ := g.findPlayer(playerID)
	tile := VietnamBoard[tileID]
	prop := g.Properties[tileID]

	p.Cash -= tile.HouseCost
	var msg string
	if prop.Houses < 4 {
		g.BankHouses--
		prop.Houses++
		msg = fmt.Sprintf("%s xây nhà thứ %d tại %s (-%dK)", p.DisplayName, prop.Houses, tile.Name, tile.HouseCost)
	} else {
		g.BankHotels--
		g.BankHouses += 4
		prop.Houses = 5
		msg = fmt.Sprintf("%s xây Khách sạn tại %s (-%dK)", p.DisplayName, tile.Name, tile.HouseCost)
	}
	tid := tileID
	ev := g.appendEvent(GameEvent{
		Type:    "build_house",
		ActorID: p.ID,
		TileID:  &tid,
		Amount:  tile.HouseCost,
		Message: msg,
	})
	return ev, nil
}

// CanSellOnTile validates whether playerID may sell a building on tileID.
func (g *GameState) CanSellOnTile(playerID string, tileID int) error {
	if err := g.canManageAssets(playerID); err != nil {
		return err
	}
	tile, ok := GetTile(tileID)
	if !ok || tile.Type != TileTypeProperty {
		return ErrInvalidTile
	}
	prop := g.Properties[tileID]
	if prop == nil || prop.OwnerID != playerID {
		return ErrNotPropertyOwner
	}
	if prop.Houses <= 0 {
		return ErrNoBuildings
	}
	// Even selling: tile must be at the maximum development level in its color group.
	maxLevel := 0
	for _, siblingID := range GetColorGroupTiles(tile.Group) {
		if sp := g.Properties[siblingID]; sp != nil && sp.Houses > maxLevel {
			maxLevel = sp.Houses
		}
	}
	if prop.Houses < maxLevel {
		return ErrUnevenBuilding
	}
	return nil
}

// SellHouse sells 1 house (50% refund) or downgrades a hotel.
// Under housing shortage (BankHouses < 4 when selling a hotel), liquidates hotel(s)
// and houses evenly across the color group down to the highest supply-supported even level.
func (g *GameState) SellHouse(playerID string, tileID int) (*GameEvent, error) {
	if err := g.CanSellOnTile(playerID, tileID); err != nil {
		return nil, err
	}
	p, _ := g.findPlayer(playerID)
	tile := VietnamBoard[tileID]
	prop := g.Properties[tileID]
	refundUnit := tile.HouseCost / 2
	tid := tileID

	// Case 1: Normal house sale (1..4 -> 0..3).
	if prop.Houses < 5 {
		prop.Houses--
		g.BankHouses++
		p.Cash += refundUnit
		return g.appendEvent(GameEvent{
			Type:    "sell_house",
			ActorID: p.ID,
			TileID:  &tid,
			Amount:  refundUnit,
			Message: fmt.Sprintf("%s bán 1 nhà tại %s (+%dK)", p.DisplayName, tile.Name, refundUnit),
		}), nil
	}

	// Case 2: Hotel downgrade with sufficient Bank houses (>= 4).
	if g.BankHouses >= 4 {
		prop.Houses = 4
		g.BankHotels++
		g.BankHouses -= 4
		p.Cash += refundUnit
		return g.appendEvent(GameEvent{
			Type:    "sell_house",
			ActorID: p.ID,
			TileID:  &tid,
			Amount:  refundUnit,
			Message: fmt.Sprintf("%s hạ cấp Khách sạn tại %s về 4 nhà (+%dK)", p.DisplayName, tile.Name, refundUnit),
		}), nil
	}

	// Case 3: Hotel downgrade under strict housing shortage (BankHouses < 4).
	// All hotels in this color group must be converted because max - min <= 1 prevents keeping
	// any sibling at 5 while target drops below 4. Distribute available houses evenly.
	groupTiles := GetColorGroupTiles(tile.Group)
	k := len(groupTiles)
	hotelsReturned := 0
	curGroupHouses := 0
	levelsBefore := 0
	for _, gid := range groupTiles {
		gp := g.Properties[gid]
		levelsBefore += gp.Houses
		if gp.Houses == 5 {
			hotelsReturned++
		} else {
			curGroupHouses += gp.Houses
		}
	}

	availHouses := g.BankHouses + curGroupHouses
	maxTotal := 4 * k
	totalTarget := availHouses
	if totalTarget > maxTotal {
		totalTarget = maxTotal
	}
	baseLevel := totalTarget / k
	rem := totalTarget % k

	// Assign baseLevel+1 to siblings first (non-target tiles) so target drops cleanly.
	ordered := make([]int, 0, k)
	for _, gid := range groupTiles {
		if gid != tileID {
			ordered = append(ordered, gid)
		}
	}
	ordered = append(ordered, tileID)

	for i, gid := range ordered {
		lvl := baseLevel
		if i < rem {
			lvl++
		}
		g.Properties[gid].Houses = lvl
	}

	g.BankHotels += hotelsReturned
	g.BankHouses = availHouses - totalTarget
	levelsSold := levelsBefore - totalTarget
	totalRefund := levelsSold * refundUnit
	p.Cash += totalRefund

	return g.appendEvent(GameEvent{
		Type:    "sell_house_shortage",
		ActorID: p.ID,
		TileID:  &tid,
		Amount:  totalRefund,
		Message: fmt.Sprintf("%s thanh lý Khách sạn do thiếu nhà Ngân hàng tại nhóm %s (+%dK)", p.DisplayName, tile.Name, totalRefund),
	}), nil
}

// MortgageProperty mortgages an unmortgaged property for 50% list price.
// Forbidden if any tile in its street color group has buildings.
func (g *GameState) MortgageProperty(playerID string, tileID int) (*GameEvent, error) {
	if err := g.canManageAssets(playerID); err != nil {
		return nil, err
	}
	tile, ok := GetTile(tileID)
	if !ok || !IsPurchasableTile(tileID) {
		return nil, ErrInvalidTile
	}
	prop := g.Properties[tileID]
	if prop == nil || prop.OwnerID != playerID {
		return nil, ErrNotPropertyOwner
	}
	if prop.Mortgaged {
		return nil, ErrAlreadyMortgaged
	}
	if tile.Type == TileTypeProperty && g.AnyGroupHasBuildings(tile.Group) {
		return nil, ErrGroupHasBuildings
	}

	p, _ := g.findPlayer(playerID)
	prop.Mortgaged = true
	p.Cash += tile.MortgageValue
	tid := tileID
	return g.appendEvent(GameEvent{
		Type:    "mortgage",
		ActorID: p.ID,
		TileID:  &tid,
		Amount:  tile.MortgageValue,
		Message: fmt.Sprintf("%s cầm cố %s nhận %dK", p.DisplayName, tile.Name, tile.MortgageValue),
	}), nil
}

// UnmortgageProperty pays 110% of mortgage principal (55% list price) to unmortgage tileID.
func (g *GameState) UnmortgageProperty(playerID string, tileID int) (*GameEvent, error) {
	if g.Phase != PhasePreRoll && g.Phase != PhasePostRoll && g.Phase != PhaseBuyOrAuction {
		return nil, ErrInvalidPhase
	}
	if g.currentPlayer().ID != playerID {
		return nil, ErrNotYourTurn
	}
	tile, ok := GetTile(tileID)
	if !ok || !IsPurchasableTile(tileID) {
		return nil, ErrInvalidTile
	}
	prop := g.Properties[tileID]
	if prop == nil || prop.OwnerID != playerID {
		return nil, ErrNotPropertyOwner
	}
	if !prop.Mortgaged {
		return nil, ErrNotMortgaged
	}
	cost := UnmortgageCost(tile)
	p, _ := g.findPlayer(playerID)
	if p.Cash < cost {
		return nil, ErrInsufficientFunds
	}
	p.Cash -= cost
	prop.Mortgaged = false
	tid := tileID
	return g.appendEvent(GameEvent{
		Type:    "unmortgage",
		ActorID: p.ID,
		TileID:  &tid,
		Amount:  cost,
		Message: fmt.Sprintf("%s chuộc lại %s (-%dK)", p.DisplayName, tile.Name, cost),
	}), nil
}

// ResolveMortgageTransfer resolves the head PendingMortgageTransfer item:
// choice = "keep_mortgaged" (pay 10% transfer interest) or "unmortgage_now" (pay 110% to clear mortgage).
func (g *GameState) ResolveMortgageTransfer(playerID, choice string) (*GameEvent, error) {
	if g.Phase != PhaseMortgageTransfer || len(g.PendingMortgageTransfers) == 0 {
		return nil, ErrInvalidPhase
	}
	item := g.PendingMortgageTransfers[0]
	if item.OwnerID != playerID {
		return nil, ErrNotYourTurn
	}
	p, _ := g.findPlayer(playerID)
	if p == nil || p.Bankrupt {
		return nil, ErrNotYourTurn
	}
	tile := VietnamBoard[item.TileID]
	prop := g.Properties[item.TileID]
	tid := item.TileID

	switch choice {
	case "unmortgage_now":
		if p.Cash < item.UnmortgageCost {
			return nil, ErrInsufficientFunds
		}
		p.Cash -= item.UnmortgageCost
		if prop != nil {
			prop.Mortgaged = false
		}
		g.PendingMortgageTransfers = g.PendingMortgageTransfers[1:]
		ev := g.appendEvent(GameEvent{
			Type:    "mortgage_transfer_unmortgaged",
			ActorID: p.ID,
			TileID:  &tid,
			Amount:  item.UnmortgageCost,
			Message: fmt.Sprintf("%s chuộc ngay %s khi nhận chuyển nhượng (-%dK)", p.DisplayName, tile.Name, item.UnmortgageCost),
		})
		g.resumeAfterSubPhase()
		return ev, nil

	case "keep_mortgaged":
		if p.Cash < item.TransferFee {
			// Enter debt_resolution for the mandatory 10% fee so player must liquidate or cascade-bankrupt.
			g.PendingMortgageTransfers = g.PendingMortgageTransfers[1:]
			g.enqueueDebt(PendingDebt{
				DebtorID:            p.ID,
				CreditorID:          "",
				Amount:              item.TransferFee,
				Reason:              fmt.Sprintf("Phí chuyển nhượng cầm cố 10%% (%s)", tile.Name),
				MortgageTransferIdx: true,
				NextPhase:           g.ResumePhase,
			})
			ev := g.appendEvent(GameEvent{
				Type:    "mortgage_transfer_debt",
				ActorID: p.ID,
				TileID:  &tid,
				Amount:  item.TransferFee,
				Message: fmt.Sprintf("%s thiếu tiền đóng phí chuyển nhượng 10%% (%dK) cho %s, cần thanh lý tài sản", p.DisplayName, item.TransferFee, tile.Name),
			})
			g.resumeAfterSubPhase()
			return ev, nil
		}
		p.Cash -= item.TransferFee
		g.PendingMortgageTransfers = g.PendingMortgageTransfers[1:]
		ev := g.appendEvent(GameEvent{
			Type:    "mortgage_transfer_kept",
			ActorID: p.ID,
			TileID:  &tid,
			Amount:  item.TransferFee,
			Message: fmt.Sprintf("%s đóng phí chuyển nhượng 10%% (-%dK) và giữ cầm cố %s", p.DisplayName, item.TransferFee, tile.Name),
		})
		g.resumeAfterSubPhase()
		return ev, nil

	default:
		return nil, ErrInvalidAction
	}
}

// ownedTileIDsSorted returns all tile IDs owned by playerID in ascending order.
func (g *GameState) ownedTileIDsSorted(playerID string) []int {
	ids := make([]int, 0, 8)
	for tid, prop := range g.Properties {
		if prop.OwnerID == playerID {
			ids = append(ids, tid)
		}
	}
	sort.Ints(ids)
	return ids
}
