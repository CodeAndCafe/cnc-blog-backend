package gunny

import (
	"math"
	"sort"
)

const (
	DefaultInitialELO = 1200
	MinELO            = 100
)

func defaultELOForGunnyPlayer(pt PlayerType, diff BotDifficulty) int {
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

func gunnyModeScoreMultiplier(g *GameState) float64 {
	switch g.Mode {
	case ModeOnlinePvP:
		return 1.25
	case ModeBossRaid:
		switch g.BossID {
		case BossMathias:
			return 1.35
		case BossGuluKing:
			return 1.20
		default:
			return 1.10
		}
	default:
		switch g.BotDifficulty {
		case BotHard:
			return 1.15
		case BotEasy:
			return 0.85
		default:
			return 1.0
		}
	}
}

// ComputeFinalStandings ranks all human/bot player actors and computes Score and ELO deltas.
func ComputeFinalStandings(g *GameState) []PlayerStanding {
	players := make([]*ActorState, 0, len(g.Actors))
	for i := range g.Actors {
		if g.Actors[i].Kind == ActorKindPlayer {
			players = append(players, &g.Actors[i])
		}
	}
	if len(players) == 0 {
		return nil
	}

	sort.SliceStable(players, func(i, j int) bool {
		a, b := players[i], players[j]
		aWon := a.Team == g.WinnerTeam
		bWon := b.Team == g.WinnerTeam
		if aWon != bWon {
			return aWon
		}
		if a.Alive != b.Alive {
			return a.Alive
		}
		if a.DamageDealt != b.DamageDealt {
			return a.DamageDealt > b.DamageDealt
		}
		if a.Kills != b.Kills {
			return a.Kills > b.Kills
		}
		if a.PitKOs != b.PitKOs {
			return a.PitKOs > b.PitKOs
		}
		return a.SeatIndex < b.SeatIndex
	})

	modeMult := gunnyModeScoreMultiplier(g)
	standings := make([]PlayerStanding, len(players))

	for idx, p := range players {
		won := p.Team == g.WinnerTeam
		placement := idx + 1
		if won {
			// Winning teammates share placement 1 for win tracking, ordered by MVP score.
			placement = 1
		}

		winBonus := 0
		if won {
			if g.Mode == ModeBossRaid {
				winBonus = 4500
			} else {
				winBonus = 3000
			}
		}
		bossBonus := 0
		if g.Mode == ModeBossRaid && won {
			p.BossKilled = true
			switch g.BossID {
			case BossMathias:
				bossBonus = 2600
			case BossGuluKing:
				bossBonus = 1800
			default:
				bossBonus = 1200
			}
		}

		baseScore := winBonus + bossBonus + p.DamageDealt + p.Kills*1200 + p.PitKOs*1800 + p.BestHit*2
		if baseScore < 0 {
			baseScore = 0
		}
		finalScore := int(math.Round(float64(baseScore) * modeMult))

		eloBefore := p.CurrentELO
		if eloBefore <= 0 {
			eloBefore = defaultELOForGunnyPlayer(p.PlayerType, p.BotDifficulty)
		}

		standings[idx] = PlayerStanding{
			PlayerID:    p.ID,
			PlayerType:  p.PlayerType,
			DisplayName: p.DisplayName,
			Username:    p.Username,
			AvatarURL:   p.AvatarURL,
			AvatarSeed:  p.AvatarSeed,
			Team:        p.Team,
			WeaponID:    p.WeaponID,
			AvatarID:    p.AvatarID,
			IsBot:       p.IsBot,
			Placement:   placement,
			DamageDealt: p.DamageDealt,
			Kills:       p.Kills,
			PitKOs:      p.PitKOs,
			BestHit:     p.BestHit,
			BossKilled:  p.BossKilled,
			Score:       finalScore,
			NewELO:      eloBefore,
		}
	}

	// Compute ELO deltas: Boss Raid uses tier-based clear/wipe deltas; PvP uses pairwise ELO.
	if g.Mode == ModeBossRaid {
		clearDelta := 16
		switch g.BossID {
		case BossGuluKing:
			clearDelta = 22
		case BossMathias:
			clearDelta = 28
		}
		for i := range standings {
			if standings[i].IsBot {
				continue
			}
			delta := -8
			if standings[i].Team == g.WinnerTeam {
				delta = clearDelta
			}
			newElo := standings[i].NewELO + delta
			if newElo < MinELO {
				delta = MinELO - standings[i].NewELO
				newElo = MinELO
			}
			standings[i].EloDelta = delta
			standings[i].NewELO = newElo
		}
		return standings
	}

	// PvP ELO: compare each human against opposing team's average ELO.
	kFactor := 24.0
	if g.Mode == ModeOnlinePvP {
		kFactor = 32.0
	}
	teamAvg := map[int]float64{}
	teamCnt := map[int]int{}
	for _, s := range standings {
		teamAvg[s.Team] += float64(s.NewELO)
		teamCnt[s.Team]++
	}
	for t, c := range teamCnt {
		if c > 0 {
			teamAvg[t] /= float64(c)
		}
	}

	for i := range standings {
		if standings[i].IsBot {
			continue
		}
		oppTeam := 2
		if standings[i].Team == 2 {
			oppTeam = 1
		}
		oppElo := teamAvg[oppTeam]
		if oppElo <= 0 {
			oppElo = DefaultInitialELO
		}
		expected := 1.0 / (1.0 + math.Pow(10.0, (oppElo-float64(standings[i].NewELO))/400.0))
		actual := 0.0
		if standings[i].Team == g.WinnerTeam {
			actual = 1.0
		} else if g.WinnerTeam == 0 {
			actual = 0.5
		}
		delta := int(math.Round(kFactor * (actual - expected)))
		if actual == 1.0 && delta <= 0 {
			delta = 1
		}
		newElo := standings[i].NewELO + delta
		if newElo < MinELO {
			delta = MinELO - standings[i].NewELO
			newElo = MinELO
		}
		standings[i].EloDelta = delta
		standings[i].NewELO = newElo
	}

	return standings
}
