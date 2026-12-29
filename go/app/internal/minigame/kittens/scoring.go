package kittens

import (
	"math"
	"sort"
)

// BotELOAnchor returns the fixed ELO anchor for AI difficulty per KITTENS_MASTER_SPEC.md.
func BotELOAnchor(diff AIDifficulty) int {
	switch diff {
	case AIEasy:
		return 1000
	case AIHard:
		return 1450
	default:
		return 1200
	}
}

// ModeELOMultiplier returns the ELO scaling multiplier for each Exploding Kittens mode.
func ModeELOMultiplier(mode Mode) float64 {
	switch mode {
	case ModeImploding:
		return 1.1
	case ModeChaos:
		return 1.2
	default:
		return 1.0
	}
}

// PlayerKFactor returns the dynamic K-factor based on matches played and current ELO.
func PlayerKFactor(matchesPlayed, elo int) float64 {
	if matchesPlayed < 30 {
		return 40.0
	}
	if elo < 2100 {
		return 24.0
	}
	return 16.0
}

// ComputeFinalStandings ranks all seated players (Rank 1 = Last Survivor, eliminated players
// ranked reverse-chronologically) and computes Pairwise Multiplayer ELO deltas.
func ComputeFinalStandings(g *GameState) []Standing {
	n := len(g.Players)
	if n == 0 {
		return nil
	}

	type ranked struct {
		idx        int
		isWinner   bool
		survived   bool
		elimOrder  int
		defuses    int
		nopes      int
		seat       int
	}

	items := make([]ranked, n)
	for i := range g.Players {
		p := &g.Players[i]
		items[i] = ranked{
			idx:       i,
			isWinner:  p.ID == g.WinnerID,
			survived:  p.Alive && !p.Eliminated,
			elimOrder: p.EliminatedOrder,
			defuses:   p.DefusesUsed,
			nopes:     p.NopesPlayed,
			seat:      p.SeatIndex,
		}
	}

	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.isWinner != b.isWinner {
			return a.isWinner
		}
		if a.survived != b.survived {
			return a.survived
		}
		// Higher elimination order means survived longer -> better rank!
		if a.elimOrder != b.elimOrder {
			return a.elimOrder > b.elimOrder
		}
		if a.defuses != b.defuses {
			return a.defuses > b.defuses
		}
		if a.nopes != b.nopes {
			return a.nopes > b.nopes
		}
		return a.seat < b.seat
	})

	standings := make([]Standing, n)
	for rankPos, item := range items {
		p := &g.Players[item.idx]
		eloBefore := p.InitialELO
		if p.IsAI {
			eloBefore = BotELOAnchor(p.AIDifficulty)
		} else if eloBefore <= 0 {
			eloBefore = DefaultInitialELO
		}
		standings[rankPos] = Standing{
			SeatIndex:    p.SeatIndex,
			PlayerID:     p.ID,
			PlayerType:   p.PlayerType,
			DisplayName:  p.DisplayName,
			Username:     p.Username,
			AvatarURL:    p.AvatarURL,
			AvatarSeed:   p.AvatarSeed,
			AvatarID:     p.AvatarID,
			IsAI:         p.IsAI,
			AIDifficulty: p.AIDifficulty,
			Rank:         rankPos + 1,
			FinalRank:    rankPos + 1,
			Survived:     p.Alive && !p.Eliminated,
			Eliminated:   p.Eliminated,
			EliminatedBy: p.EliminatedBy,
			DefusesUsed:  p.DefusesUsed,
			NopesPlayed:  p.NopesPlayed,
			CombosPlayed: p.CombosPlayed,
			CardsDrawn:   p.CardsDrawn,
			EloBefore:    eloBefore,
			EloAfter:     eloBefore,
			EloDelta:     0,
		}
	}

	if n < 2 {
		return standings
	}

	modeMult := ModeELOMultiplier(g.Mode)
	denom := float64(n - 1)

	for i := range standings {
		if standings[i].IsAI {
			continue
		}
		p := &g.Players[items[i].idx]
		k := PlayerKFactor(p.MatchesPlayed, standings[i].EloBefore)
		sumDiff := 0.0
		for j := range standings {
			if i == j {
				continue
			}
			expected := 1.0 / (1.0 + math.Pow(10.0, float64(standings[j].EloBefore-standings[i].EloBefore)/400.0))
			actual := 0.5
			if standings[i].FinalRank < standings[j].FinalRank {
				actual = 1.0
			} else if standings[i].FinalRank > standings[j].FinalRank {
				actual = 0.0
			}
			sumDiff += actual - expected
		}
		delta := int(math.Round((k * modeMult / denom) * sumDiff))
		after := standings[i].EloBefore + delta
		if after < MinELO {
			after = MinELO
			delta = after - standings[i].EloBefore
		}
		standings[i].EloDelta = delta
		standings[i].EloAfter = after
	}

	return standings
}
