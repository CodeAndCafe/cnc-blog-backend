package gunny

import "math"

// BallisticSolveParams configures the exact discrete inverse ballistic solver.
type BallisticSolveParams struct {
	Shooter          *ActorState
	TargetX          float64
	TargetY          float64
	MinAngle         int
	MaxAngle         int
	MapID            MapID
	Wind             float64
	WindCompensation float64
	Ball             BallPhysicsParams
	Terrain          *TerrainMask
	Actors           []ActorState
	CrystalWalls     []CrystalWall
	PreferHighArc    bool
	IgnoreEntities   bool
}

// BallisticSolution holds the solved aim angle, power, facing, and accuracy error.
type BallisticSolution struct {
	Angle           int
	Power           int
	Facing          int
	ErrorPx         float64
	ClearedObstacle bool
}

// SolveBallisticShot sweeps candidate angles (including cliff-clearing high arcs) and refines
// power against our exact 25 Hz Euler simulator and live destructible TerrainMask.
func SolveBallisticShot(p BallisticSolveParams) BallisticSolution {
	facing := 1
	if p.TargetX < float64(p.Shooter.X) {
		facing = -1
	}
	startX := float64(p.Shooter.X + facing*18)
	startY := float64(p.Shooter.Y - 24)
	if p.Shooter.Kind == ActorKindBoss {
		startX = float64(p.Shooter.X + facing*36)
		startY = float64(p.Shooter.Y - p.Shooter.HitboxH/2)
	}
	windComp := p.WindCompensation
	if windComp == 0 {
		windComp = 1.0
	}
	effWind := p.Wind * windComp

	minA := maxInt(10, p.MinAngle)
	maxA := minInt(80, p.MaxAngle)
	if maxA < minA {
		maxA = minA
	}

	candidates := make([]int, 0, 8)
	if p.PreferHighArc {
		for a := maxA; a >= minA; a -= 7 {
			candidates = append(candidates, a)
		}
	} else {
		for _, a := range []int{45, 55, 35, 65, 28, 70, 20} {
			if a >= minA && a <= maxA {
				candidates = append(candidates, a)
			}
		}
		if len(candidates) == 0 {
			candidates = append(candidates, (minA+maxA)/2)
		}
	}

	best := BallisticSolution{
		Angle:   candidates[0],
		Power:   55,
		Facing:  facing,
		ErrorPx: 99999,
	}

	for _, angle := range candidates {
		localBestP := 50
		localBestErr := 99999.0

		// Coarse sweep 14..98 step 7
		for pwr := 14; pwr <= 98; pwr += 7 {
			sim := SimulateProjectile(ProjectileSimInput{
				StartX:         startX,
				StartY:         startY,
				AngleDeg:       float64(angle),
				Facing:         facing,
				Power:          float64(pwr),
				MapID:          p.MapID,
				Wind:           effWind,
				Ball:           p.Ball,
				ShooterID:      p.Shooter.ID,
				ShooterTeam:    p.Shooter.Team,
				IgnoreEntities: p.IgnoreEntities,
				Terrain:        p.Terrain,
				Actors:         p.Actors,
				CrystalWalls:   p.CrystalWalls,
			})
			errPx := math.Hypot(sim.ImpactX-p.TargetX, sim.ImpactY-p.TargetY)
			if errPx < localBestErr {
				localBestErr = errPx
				localBestP = pwr
			}
		}

		// Fine refinement +-7 step 1
		lo := maxInt(8, localBestP-7)
		hi := minInt(100, localBestP+7)
		for pwr := lo; pwr <= hi; pwr++ {
			sim := SimulateProjectile(ProjectileSimInput{
				StartX:         startX,
				StartY:         startY,
				AngleDeg:       float64(angle),
				Facing:         facing,
				Power:          float64(pwr),
				MapID:          p.MapID,
				Wind:           effWind,
				Ball:           p.Ball,
				ShooterID:      p.Shooter.ID,
				ShooterTeam:    p.Shooter.Team,
				IgnoreEntities: p.IgnoreEntities,
				Terrain:        p.Terrain,
				Actors:         p.Actors,
				CrystalWalls:   p.CrystalWalls,
			})
			errPx := math.Hypot(sim.ImpactX-p.TargetX, sim.ImpactY-p.TargetY)
			if errPx < localBestErr {
				localBestErr = errPx
				localBestP = pwr
			}
		}

		if localBestErr < best.ErrorPx {
			best = BallisticSolution{
				Angle:           angle,
				Power:           localBestP,
				Facing:          facing,
				ErrorPx:         localBestErr,
				ClearedObstacle: localBestErr < 55,
			}
			if localBestErr < 14 {
				break
			}
		}
	}

	return best
}

// DecideAndExecuteBotTurn runs Easy / Medium / Hard tactical AI for a bot player actor.
func DecideAndExecuteBotTurn(g *GameState, actorIdx int) error {
	bot := &g.Actors[actorIdx]
	diff := bot.BotDifficulty
	if diff == "" {
		diff = g.BotDifficulty
	}
	if diff == "" {
		diff = BotMedium
	}

	// 1. Choose optimal living enemy target.
	targetIdx := pickBotTarget(g, bot, diff)
	if targetIdx < 0 {
		return g.ApplyAction(bot.ID, ActionPayload{Type: ActionSkip})
	}
	target := &g.Actors[targetIdx]

	// 2. Hard Bot pit-escape via Paper Airplane Fly if trapped in a deep crater!
	if diff == BotHard && bot.Status.SealedTurns == 0 && bot.FlyCooldown == 0 {
		_, _, canL, _ := g.Terrain.FindNextWalkPoint(bot.X, bot.Y, -1)
		_, _, canR, _ := g.Terrain.FindNextWalkPoint(bot.X, bot.Y, 1)
		if !canL && !canR {
			if err := g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemFly}); err == nil {
				escapeDir := 1
				if bot.X > WorldWidth/2 {
					escapeDir = -1
				}
				bot.Facing = escapeDir
				return g.ApplyAction(bot.ID, ActionPayload{
					Type:            ActionFire,
					Angle:           62,
					Power:           38,
					TurnSecondsUsed: 3,
				})
			}
		}
	}

	// 3. Heal when low HP (Medium & Hard).
	if (diff == BotMedium || diff == BotHard) && bot.Status.SealedTurns == 0 &&
		bot.HP < int(float64(bot.MaxHP)*0.45) && bot.ItemCharges[ItemHeal] > 0 && bot.Energy >= 85 {
		_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemHeal})
	}

	// 4. Determine target aim coordinates (aim at Mathias weak-point if charging!).
	targetBox := GetActorHitbox(target)
	tx := targetBox.CenterX
	ty := targetBox.CenterY
	if wp := GetMathiasWeakPointRect(target); wp != nil && diff != BotEasy {
		tx = float64(wp.X) + float64(wp.Width)*0.5
		ty = float64(wp.Y) + float64(wp.Height)*0.5
	}

	// 5. Evaluate bury opportunity on thin bridges (Hard Bot).
	floorDepth := g.Terrain.MeasureTerrainDepth(target.X, target.Y)
	wantBury := diff == BotHard && target.Kind == ActorKindPlayer && floorDepth > 0 && floorDepth <= 92 && target.Status.NoHoleTurns == 0

	// 6. Pick tactical items & POW before solving final shot.
	if bot.Status.SealedTurns == 0 {
		if bot.Dander >= MaxDander && diff != BotEasy {
			_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionTogglePow})
		} else if wantBury && bot.Energy >= 110 {
			_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemTriple})
			if bot.Energy >= 110 {
				_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemAddTwo})
			} else if bot.Energy >= 65 {
				_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemAddOne})
			}
		} else if diff == BotHard {
			if bot.Energy >= 110 {
				_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemAddTwo})
			}
			if bot.Energy >= 85 {
				_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemDmg50})
			} else if bot.Energy >= 75 && bot.ItemCharges[ItemPierce] > 0 {
				_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemPierce})
			}
		} else if diff == BotMedium {
			if bot.Energy >= 65 && g.RNG.Intn(100) < 65 {
				_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemAddOne})
			}
			if bot.Energy >= 70 && g.RNG.Intn(100) < 55 {
				_ = g.ApplyAction(bot.ID, ActionPayload{Type: ActionUseItem, ItemID: ItemDmg30})
			}
		}
	}

	// 7. Solve exact ballistic trajectory with difficulty-tuned wind compensation & aim scatter.
	w := GetWeapon(bot.WeaponID)
	windComp := 0.85
	powerJitter := 2
	angleJitter := 1
	preferHigh := false
	switch diff {
	case BotEasy:
		windComp = 0.45
		powerJitter = 6
		angleJitter = 3
	case BotHard:
		windComp = 1.0
		powerJitter = 1
		angleJitter = 0
		if len(g.CrystalWalls) > 0 {
			preferHigh = true
		}
	default:
		if len(g.CrystalWalls) > 0 {
			preferHigh = true
		}
	}
	// Stealth forces extra uncertainty even for Hard bots.
	if target.Status.StealthTurns > 0 {
		powerJitter += 5
		angleJitter += 2
	}

	sol := SolveBallisticShot(BallisticSolveParams{
		Shooter:          bot,
		TargetX:          tx,
		TargetY:          ty,
		MinAngle:         w.MinAngle,
		MaxAngle:         w.MaxAngle,
		MapID:            g.MapID,
		Wind:             float64(g.WindTenths) / 10.0,
		WindCompensation: windComp,
		Ball: BallPhysicsParams{
			Weight: w.Weight,
			Wind:   w.WindFactor,
			Drag:   w.DragFactor,
			Mass:   w.Mass,
		},
		Terrain:       g.Terrain,
		Actors:        g.Actors,
		CrystalWalls:  g.CrystalWalls,
		PreferHighArc: preferHigh,
	})

	// Retry with high-angle lob if low arc hit an obstacle (Medium & Hard).
	if !sol.ClearedObstacle && !preferHigh && diff != BotEasy {
		highSol := SolveBallisticShot(BallisticSolveParams{
			Shooter:          bot,
			TargetX:          tx,
			TargetY:          ty,
			MinAngle:         w.MinAngle,
			MaxAngle:         w.MaxAngle,
			MapID:            g.MapID,
			Wind:             float64(g.WindTenths) / 10.0,
			WindCompensation: windComp,
			Ball: BallPhysicsParams{
				Weight: w.Weight,
				Wind:   w.WindFactor,
				Drag:   w.DragFactor,
				Mass:   w.Mass,
			},
			Terrain:       g.Terrain,
			Actors:        g.Actors,
			CrystalWalls:  g.CrystalWalls,
			PreferHighArc: true,
		})
		if highSol.ErrorPx < sol.ErrorPx {
			sol = highSol
		}
	}

	ang := sol.Angle
	if angleJitter > 0 {
		ang += g.RNG.Intn(angleJitter*2+1) - angleJitter
	}
	ang = clampInt(ang, w.MinAngle, w.MaxAngle)

	pwr := sol.Power
	if powerJitter > 0 {
		pwr += g.RNG.Intn(powerJitter*2+1) - powerJitter
	}
	pwr = clampInt(pwr, 10, 100)

	bot.Facing = sol.Facing
	return g.ApplyAction(bot.ID, ActionPayload{
		Type:            ActionFire,
		Angle:           ang,
		Power:           pwr,
		TurnSecondsUsed: 3 + g.RNG.Intn(4),
	})
}

func pickBotTarget(g *GameState, bot *ActorState, diff BotDifficulty) int {
	bestIdx := -1
	bestScore := -1e9
	for i := range g.Actors {
		a := &g.Actors[i]
		if !a.Alive || a.Team == bot.Team {
			continue
		}
		score := 1000.0 - math.Hypot(float64(a.X-bot.X), float64(a.Y-bot.Y))*0.3
		if a.Status.StealthTurns > 0 {
			score -= 600.0
		}
		if a.BossID == BossMathias && a.BossRageState == "charging" {
			score += 2000.0
		}
		if diff != BotEasy && a.HP > 0 && float64(a.HP)/float64(maxInt(1, a.MaxHP)) <= 0.25 {
			score += 500.0 // Low-HP finisher priority (MonstrousHumanoid)
		}
		if a.Kind == ActorKindBoss {
			score += 200.0
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	return bestIdx
}
