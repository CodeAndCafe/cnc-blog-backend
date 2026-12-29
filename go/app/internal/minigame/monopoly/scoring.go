package monopoly

import (
	"math"
	"sort"
	"strings"
)

const (
	DefaultInitialELO = 1200
	MinELO            = 100
)

func defaultELOForPlayer(pt PlayerType, diff BotDifficulty) int {
	if pt != PlayerTypeBot {
		return DefaultInitialELO
	}
	switch diff {
	case BotEasy:
		return 1000
	case BotHard:
		return 1450
	default:
		return 1200
	}
}

func modeScoreMultiplier(g *GameState) float64 {
	humanCount := 0
	for i := range g.Players {
		if g.Players[i].PlayerType != PlayerTypeBot {
			humanCount++
		}
	}
	if g.Mode == ModeOnline && humanCount >= 2 {
		return 1.25
	}
	switch g.BotDifficulty {
	case BotHard:
		return 1.15
	case BotEasy:
		return 0.85
	default:
		return 1.00
	}
}

func ruleScoreMultiplier(ruleMode RuleMode) float64 {
	if ruleMode == RuleOfficial {
		return 1.00
	}
	return 0.80
}

// ComputeFinalStandings ranks all players authoritatively and computes
// Score and pairwise multi-player ELO deltas.
func ComputeFinalStandings(g *GameState) []PlayerStanding {
	n := len(g.Players)
	if n == 0 {
		return nil
	}
	type rankedRow struct {
		p        *PlayerState
		netWorth int
		props    int
		monos    int
		houses   int
		hotels   int
	}
	rows := make([]rankedRow, n)
	for i := range g.Players {
		p := &g.Players[i]
		houses, hotels := g.CountPlayerBuildings(p.ID)
		rows[i] = rankedRow{
			p:        p,
			netWorth: g.CalcPlayerNetWorth(p.ID),
			props:    g.CountPlayerProperties(p.ID),
			monos:    g.CountPlayerMonopolies(p.ID),
			houses:   houses,
			hotels:   hotels,
		}
	}

	// Ranking:
	// 0. If Vietnam Quick Win triggered, the quick-win player ranks #1 unconditionally.
	// 1. Non-bankrupt ahead of bankrupt.
	// 2. Among non-bankrupt: higher NetWorth, then Cash, then Properties, then SeatIndex.
	// 3. Among bankrupt: later EliminationOrder ranks higher (survived longer).
	forcedQuickWinner := ""
	if g.WinnerID != "" && strings.HasPrefix(g.EndReason, "vietnam_quick_win") {
		forcedQuickWinner = g.WinnerID
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if forcedQuickWinner != "" {
			if a.p.ID == forcedQuickWinner && b.p.ID != forcedQuickWinner {
				return true
			}
			if b.p.ID == forcedQuickWinner && a.p.ID != forcedQuickWinner {
				return false
			}
		}
		if a.p.Bankrupt != b.p.Bankrupt {
			return !a.p.Bankrupt
		}
		if !a.p.Bankrupt {
			if a.netWorth != b.netWorth {
				return a.netWorth > b.netWorth
			}
			if a.p.Cash != b.p.Cash {
				return a.p.Cash > b.p.Cash
			}
			if a.props != b.props {
				return a.props > b.props
			}
			return a.p.SeatIndex < b.p.SeatIndex
		}
		if a.p.EliminationOrder != b.p.EliminationOrder {
			return a.p.EliminationOrder > b.p.EliminationOrder
		}
		return a.p.SeatIndex < b.p.SeatIndex
	})

	modeMult := modeScoreMultiplier(g)
	ruleMult := ruleScoreMultiplier(g.RuleMode)

	standings := make([]PlayerStanding, n)
	for idx, r := range rows {
		placement := idx + 1
		winBonus := 0
		if placement == 1 {
			winBonus = 10000
		} else if placement == 2 && n >= 3 {
			winBonus = 3000
		} else if placement == 3 && n >= 4 {
			winBonus = 1000
		}
		elimBonus := r.p.BankruptciesInflicted * 2500
		turnEffBonus := 0
		if placement == 1 && g.TurnNumber < 120 {
			turnEffBonus = (120 - g.TurnNumber) * 50
		}
		craftBonus := r.monos*1500 + r.hotels*500 + r.houses*150

		baseScore := r.netWorth + winBonus + elimBonus + turnEffBonus + craftBonus
		if baseScore < 0 {
			baseScore = 0
		}
		finalScore := int(math.Round(float64(baseScore) * modeMult * ruleMult))

		eloBefore := r.p.CurrentELO
		if eloBefore <= 0 {
			eloBefore = defaultELOForPlayer(r.p.PlayerType, r.p.BotDifficulty)
		}

		standings[idx] = PlayerStanding{
			PlayerID:              r.p.ID,
			PlayerType:            r.p.PlayerType,
			DisplayName:           r.p.DisplayName,
			Username:              r.p.Username,
			AvatarURL:             r.p.AvatarURL,
			AvatarSeed:            r.p.AvatarSeed,
			TokenID:               r.p.TokenID,
			Placement:             placement,
			NetWorth:              r.netWorth,
			FinalCash:             r.p.Cash,
			PropertiesOwned:       r.props,
			MonopoliesCount:       r.monos,
			HousesOwned:           r.houses,
			HotelsOwned:           r.hotels,
			BankruptciesInflicted: r.p.BankruptciesInflicted,
			Bankrupt:              r.p.Bankrupt,
			Score:                 finalScore,
			NewElo:                eloBefore,
		}
	}

	// Pairwise multi-player ELO delta calculation.
	kFactor := 32.0
	if g.RuleMode != RuleOfficial {
		kFactor *= 0.75
	}
	humanCount := 0
	for _, s := range standings {
		if s.PlayerType != PlayerTypeBot {
			humanCount++
		}
	}
	if g.Mode == ModeSoloAI || humanCount < 2 {
		kFactor *= 0.80
	}

	opponents := float64(n - 1)
	if opponents > 0 {
		baseElos := make([]int, n)
		for i := range standings {
			baseElos[i] = standings[i].NewElo
		}
		for i := range standings {
			if standings[i].PlayerType == PlayerTypeBot {
				standings[i].EloDelta = 0
				continue
			}
			var deltaSum float64
			for j := range standings {
				if i == j {
					continue
				}
				expected := 1.0 / (1.0 + math.Pow(10.0, float64(baseElos[j]-baseElos[i])/400.0))
				actual := 0.0
				if standings[i].Placement < standings[j].Placement {
					actual = 1.0
				} else if standings[i].Placement == standings[j].Placement {
					actual = 0.5
				}
				deltaSum += actual - expected
			}
			delta := int(math.Round(kFactor * deltaSum / opponents))
			if standings[i].Placement == 1 && delta <= 0 {
				delta = 1
			}
			newElo := baseElos[i] + delta
			if newElo < MinELO {
				delta = MinELO - baseElos[i]
				newElo = MinELO
			}
			standings[i].EloDelta = delta
			standings[i].NewElo = newElo
		}
	}
	return standings
}
