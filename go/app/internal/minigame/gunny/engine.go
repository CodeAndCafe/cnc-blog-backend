package gunny

import (
	"fmt"
	"math"
)

// NewGame initializes a complete deterministic Gunny II match from cfg.
func NewGame(cfg NewGameConfig) (*GameState, error) {
	if len(cfg.Players) == 0 {
		return nil, fmt.Errorf("%w: cần ít nhất 1 người chơi", ErrInvalidConfig)
	}
	mode := cfg.Mode
	if mode != ModeSoloPvP && mode != ModeOnlinePvP && mode != ModeBossRaid {
		mode = ModeSoloPvP
	}

	bossID := cfg.BossID
	mapID := cfg.MapID
	if mode == ModeBossRaid {
		if !IsValidBossID(bossID) {
			bossID = BossAntQueen
		}
		if !IsValidMapID(mapID) {
			mapID = GetBossSpec(bossID).MapID
		}
	} else {
		bossID = ""
		if !IsValidMapID(mapID) {
			mapID = MapBridge
		}
	}

	diff := cfg.BotDifficulty
	if diff != BotEasy && diff != BotMedium && diff != BotHard {
		diff = BotMedium
	}

	seed := cfg.Seed
	if seed == 0 {
		seed = 20261230
	}
	rng := NewDeterministicRNG(seed)
	terrain := GenerateMapTerrain(mapID)
	ms := GetMapSpec(mapID)

	g := &GameState{
		ID:            cfg.GameID,
		RoomCode:      cfg.RoomCode,
		Mode:          mode,
		MapID:         mapID,
		BossID:        bossID,
		BotDifficulty: diff,
		TerrainSeed:   seed,
		Phase:         PhasePlaying,
		TurnNumber:    0,
		TurnMods:      DefaultTurnModifiers(),
		Actors:        make([]ActorState, 0, len(cfg.Players)+2),
		Craters:       []CraterRecord{},
		CrystalWalls:  []CrystalWall{},
		Events:        make([]GameEvent, 0, 16),
		Terrain:       terrain,
		RNG:           rng,
	}

	// Place human and bot player actors on team spawns.
	t1Idx := 0
	t2Idx := 0
	for seat, pc := range cfg.Players {
		team := pc.Team
		if mode == ModeBossRaid {
			team = 1
		} else if team != 1 && team != 2 {
			if seat%2 == 0 {
				team = 1
			} else {
				team = 2
			}
		}

		var spawnX, spawnHintY, facing int
		if team == 1 {
			spawnX = ms.Team1SpawnsX[t1Idx%len(ms.Team1SpawnsX)]
			spawnHintY = ms.Team1SpawnsY[t1Idx%len(ms.Team1SpawnsY)]
			if t1Idx >= len(ms.Team1SpawnsX) {
				spawnX += (t1Idx - len(ms.Team1SpawnsX) + 1) * 44
			}
			facing = 1
			t1Idx++
		} else {
			spawnX = ms.Team2SpawnsX[t2Idx%len(ms.Team2SpawnsX)]
			spawnHintY = ms.Team2SpawnsY[t2Idx%len(ms.Team2SpawnsY)]
			if t2Idx >= len(ms.Team2SpawnsX) {
				spawnX -= (t2Idx - len(ms.Team2SpawnsX) + 1) * 44
			}
			facing = -1
			t2Idx++
		}

		spawnY, ok := terrain.FindSurfaceNear(spawnX, spawnHintY)
		if !ok {
			spawnY = 500
		}

		wID := pc.WeaponID
		if !IsValidWeaponID(wID) {
			wID = WeaponLuudan
		}
		aID := pc.AvatarID
		if !IsValidAvatarID(aID) {
			aID = AvatarKnight
		}
		w := GetWeapon(wID)

		atk := BaseAtkStat + w.BonusAttack
		def := BaseDefStat + w.BonusDefence
		agi := BaseAgiStat + w.BonusAgility
		luk := BaseLukStat + w.BonusLucky
		baseDelay := CalcBaseDelay(agi, atk)
		maxEnergy := CalcMaxEnergy(agi, false)
		initAngle := clampInt(45, w.MinAngle, w.MaxAngle)

		pType := pc.PlayerType
		if pType == "" {
			if pc.IsBot {
				pType = PlayerTypeBot
			} else {
				pType = PlayerTypeGuest
			}
		}
		bDiff := pc.BotDifficulty
		if pc.IsBot && bDiff == "" {
			bDiff = diff
		}

		g.Actors = append(g.Actors, ActorState{
			ID:            pc.ID,
			Kind:          ActorKindPlayer,
			PlayerType:    pType,
			DisplayName:   pc.DisplayName,
			Username:      pc.Username,
			AvatarURL:     pc.AvatarURL,
			AvatarSeed:    pc.AvatarSeed,
			Team:          team,
			SeatIndex:     seat,
			IsBot:         pc.IsBot || pType == PlayerTypeBot,
			BotDifficulty: bDiff,
			WeaponID:      wID,
			AvatarID:      aID,
			X:             spawnX,
			Y:             spawnY,
			Facing:        facing,
			Angle:         initAngle,
			HP:            DefaultBaseHP,
			MaxHP:         DefaultBaseHP,
			Alive:         true,
			Grade:         DefaultBaseGrade,
			Attack:        atk,
			Defence:       def,
			Agility:       agi,
			Lucky:         luk,
			BaseDamage:    w.BaseDamage,
			BaseGuard:     BaseGuardStat,
			Delay:         baseDelay + seat*15,
			Energy:        maxEnergy,
			MaxEnergy:     maxEnergy,
			Dander:        0,
			ItemCharges:   InitialItemCharges(),
			CurrentELO:    pc.CurrentELO,
			HitboxHalfW:   18,
			HitboxH:       38,
		})
	}

	if mode == ModeBossRaid {
		boss := SpawnBossActor(g, bossID, len(g.Actors))
		g.Actors = append(g.Actors, boss)
	} else {
		// Validate both teams have at least 1 actor in PvP.
		hasT1, hasT2 := false, false
		for i := range g.Actors {
			if g.Actors[i].Team == 1 {
				hasT1 = true
			} else if g.Actors[i].Team == 2 {
				hasT2 = true
			}
		}
		if !hasT1 || !hasT2 {
			return nil, fmt.Errorf("%w: cần ít nhất 1 xạ thủ mỗi phe", ErrInvalidConfig)
		}
	}

	// Initialize wind random walk within arena bounds.
	span := ms.WindMaxTenths - ms.WindMinTenths + 1
	g.WindTenths = ms.WindMinTenths/2 + rng.Intn(maxInt(1, span/2))
	g.NextWindTenths = ms.WindMinTenths + rng.Intn(maxInt(1, span))

	g.pushEvent("system", "",
		fmt.Sprintf("Trận chiến Gunny II bắt đầu tại %s!", ms.NameVi),
		fmt.Sprintf("Gunny II battle started at %s!", ms.NameEn))

	g.advanceTurn()
	return g, nil
}

func (g *GameState) pushEvent(kind, actorID, msgVi, msgEn string) {
	g.EventSeq++
	g.Events = append(g.Events, GameEvent{
		Seq:       g.EventSeq,
		Type:      kind,
		ActorID:   actorID,
		MessageVi: msgVi,
		MessageEn: msgEn,
	})
	if len(g.Events) > MaxEventHistory {
		g.Events = g.Events[len(g.Events)-MaxEventHistory:]
	}
}

// ActiveActor returns a pointer to the currently acting ActorState, or nil.
func (g *GameState) ActiveActor() *ActorState {
	idx := g.findActorIndex(g.ActiveActorID)
	if idx < 0 {
		return nil
	}
	return &g.Actors[idx]
}

func (g *GameState) findActorIndex(id string) int {
	for i := range g.Actors {
		if g.Actors[i].ID == id {
			return i
		}
	}
	return -1
}

// ApplyAction validates and applies a player or bot turn command.
func (g *GameState) ApplyAction(actorID string, act ActionPayload) error {
	if g.Phase == PhaseGameOver {
		return ErrGameAlreadyOver
	}
	idx := g.findActorIndex(actorID)
	if idx < 0 || g.ActiveActorID != actorID {
		return ErrNotYourTurn
	}
	actor := &g.Actors[idx]
	if !actor.Alive {
		return ErrNotYourTurn
	}

	switch act.Type {
	case ActionMove:
		return g.applyMove(idx, act)
	case ActionUseItem:
		return ApplyUseItem(g, actor, act.ItemID)
	case ActionTogglePow:
		return ApplyTogglePow(g, actor)
	case ActionFire:
		return g.executeFire(idx, act)
	case ActionSkip:
		return g.applySkip(idx)
	default:
		return ErrInvalidAction
	}
}

func (g *GameState) applyMove(actorIdx int, act ActionPayload) error {
	actor := &g.Actors[actorIdx]
	dir := act.Direction
	if dir != -1 && dir != 1 {
		return ErrInvalidAction
	}
	steps := act.Steps
	if steps <= 0 {
		steps = 1
	}
	if steps > MaxWalkStepsPerAction {
		steps = MaxWalkStepsPerAction
	}

	actor.Facing = dir
	// 1 step = STEP_X (2px) = 2 Energy (exact 1 Energy/px, fixing BaseGunnyII Bug #1!).
	for s := 0; s < steps; s++ {
		if actor.Energy < StepX {
			break
		}
		nx, ny, moved, fell := g.Terrain.FindNextWalkPoint(actor.X, actor.Y, dir)
		if !moved {
			break
		}
		actor.X = nx
		actor.Y = ny
		actor.Energy -= StepX
		if fell {
			// Walked off edge into Abyss Pit-KO!
			actor.HP = 0
			actor.Alive = false
			actor.KOReason = "abyss"
			g.ElimCounter++
			actor.EliminationOrder = g.ElimCounter
			g.pushEvent("abyss", actor.ID,
				fmt.Sprintf("%s trượt chân rơi xuống vực thẳm!", actor.DisplayName),
				fmt.Sprintf("%s fell into the abyss!", actor.DisplayName))
			g.advanceTurn()
			return nil
		}
	}
	return nil
}

func (g *GameState) applySkip(actorIdx int) error {
	actor := &g.Actors[actorIdx]
	actor.Delay += 100
	actor.Dander = minInt(MaxDander, actor.Dander+40)
	g.pushEvent("info", actor.ID,
		fmt.Sprintf("%s bỏ lượt (+40 Nộ, +100 Delay)", actor.DisplayName),
		fmt.Sprintf("%s skipped turn (+40 Dander, +100 Delay)", actor.DisplayName))
	g.advanceTurn()
	return nil
}

func (g *GameState) executeFire(actorIdx int, act ActionPayload) error {
	actor := &g.Actors[actorIdx]
	w := GetWeapon(actor.WeaponID)

	minAng := w.MinAngle
	maxAng := w.MaxAngle
	if g.TurnMods.IsFly {
		minAng = 10
		maxAng = 80
	}
	if act.Angle < minAng || act.Angle > maxAng {
		return fmt.Errorf("%w (%d..%d)", ErrInvalidAngle, minAng, maxAng)
	}
	if act.Power < 5 || act.Power > 100 {
		return ErrInvalidPower
	}
	if act.Facing == -1 || act.Facing == 1 {
		actor.Facing = act.Facing
	}

	actor.Angle = act.Angle
	actor.LastPower = act.Power
	windBefore := float64(g.WindTenths) / 10.0

	isPow := g.TurnMods.IsPow && actor.Dander >= MaxDander
	isFly := g.TurnMods.IsFly
	isFrost := g.TurnMods.IsFrost

	if isPow {
		actor.Dander = 0
	}

	shootCount := g.TurnMods.ShootCount
	ballCount := g.TurnMods.BallCount
	damagePlus := g.TurnMods.DamagePlus
	shootMinus := g.TurnMods.ShootMinus
	craterR := w.CraterRadius
	blastR := w.BlastRadius
	bonusCrit := 0.0
	ballStyle := BallStyleNormal
	powFrost := false
	powBurn := false

	if isFly {
		shootCount = 1
		ballCount = 1
		craterR = 0
		blastR = 0
		ballStyle = BallStyleFly
	} else if isFrost {
		shootCount = 1
		ballCount = 1
		craterR = 0
		blastR = 64
		ballStyle = BallStyleFrost
	} else if isPow {
		ballStyle = BallStylePow
		shootMinus *= w.PowMultiplier
		craterR = w.PowCraterRadius
		blastR = w.PowBlastRadius
		ballCount = w.PowBallCount
		bonusCrit = w.PowBonusCritPct
		powFrost = w.PowAppliesFrost
		powBurn = w.PowAppliesBurn
		// Distribute multi-ball POW damage fairly across balls while preserving strong POW burst.
		if ballCount > 1 {
			damagePlus *= 1.0 / (0.65 + 0.35*float64(ballCount))
		}
	}

	ballParams := BallPhysicsParams{
		Weight: w.Weight,
		Wind:   w.WindFactor,
		Drag:   w.DragFactor,
		Mass:   w.Mass,
	}
	if isFly {
		ballParams = BallPhysicsParams{Weight: 0.9, Wind: 1.0, Drag: 0.95, Mass: 1.0}
	}

	spreads := SpreadParams(ballCount)
	usedCopy := make([]ItemID, len(g.TurnMods.UsedItems))
	copy(usedCopy, g.TurnMods.UsedItems)

	g.ReplaySeq++
	replay := &ShotReplay{
		Seq:         g.ReplaySeq,
		ShooterID:   actor.ID,
		ShooterName: actor.DisplayName,
		WeaponID:    actor.WeaponID,
		UsedItems:   usedCopy,
		IsPow:       isPow,
		IsFly:       isFly,
		IsFrost:     isFrost,
		Angle:       act.Angle,
		Power:       act.Power,
		Facing:      actor.Facing,
		WindBefore:  windBefore,
		Projectiles: make([]ProjectileReplay, 0, shootCount*len(spreads)),
	}

	projIdx := 0
	for salvo := 0; salvo < shootCount; salvo++ {
		for _, sp := range spreads {
			sim := SimulateProjectile(ProjectileSimInput{
				StartX:          float64(actor.X + actor.Facing*18),
				StartY:          float64(actor.Y - 24),
				AngleDeg:        float64(act.Angle),
				Facing:          actor.Facing,
				Power:           float64(act.Power),
				SpeedMultiplier: sp.SpeedMult,
				AngleOffsetDeg:  sp.AngleOffsetDeg,
				MapID:           g.MapID,
				Wind:            windBefore,
				Ball:            ballParams,
				ControlBall:     g.TurnMods.ControlBall && !isFly,
				ShooterID:       actor.ID,
				ShooterTeam:     actor.Team,
				IgnoreEntities:  isFly,
				Terrain:         g.Terrain,
				Actors:          g.Actors,
				CrystalWalls:    g.CrystalWalls,
			})

			dug := false
			hitMap := make(map[string]*HitResult)

			if isFly {
				// Paper Airplane teleport: safe no-op if out of bounds, else land above impact point.
				if sim.HitType != "out_of_bounds" {
					landX := clampInt(int(math.Round(sim.ImpactX)), 32, WorldWidth-32)
					landY, ok := g.Terrain.FindSurfaceNear(landX, int(math.Round(sim.ImpactY))-6)
					if ok && landY < AbyssY {
						actor.X = landX
						actor.Y = landY
						hitMap[actor.ID] = &HitResult{
							TargetID: actor.ID,
							NewHP:    actor.HP,
							NewX:     actor.X,
							NewY:     actor.Y,
						}
					}
				}
			} else if sim.HitType != "out_of_bounds" {
				if sim.HitType == "wall" && sim.HitWallID != "" {
					wallDmg := int(math.Round(float64(actor.BaseDamage) * damagePlus * shootMinus))
					if wallDmg < 120 {
						wallDmg = 120
					}
					damageCrystalWall(g, sim.HitWallID, wallDmg)
				}

				ix := int(math.Round(sim.ImpactX))
				iy := int(math.Round(sim.ImpactY))

				// Check if any affected living actor has NoHole shield active.
				noHoleBlocked := false
				if !isFrost && craterR > 0 && sim.HitType != "wall" {
					for k := range g.Actors {
						a := &g.Actors[k]
						if !a.Alive || a.Status.NoHoleTurns <= 0 {
							continue
						}
						if DistanceToHitbox(sim.ImpactX, sim.ImpactY, GetActorHitbox(a)) < float64(blastR) {
							noHoleBlocked = true
							break
						}
					}
					if !noHoleBlocked {
						dug = g.Terrain.DigCrater(ix, iy, craterR)
						if dug {
							g.Craters = append(g.Craters, CraterRecord{X: ix, Y: iy, Radius: craterR})
						}
					}
				}

				// Apply blast radius damage / frost / POW procs to all living actors.
				for k := range g.Actors {
					a := &g.Actors[k]
					if !a.Alive {
						continue
					}
					d := DistanceToHitbox(sim.ImpactX, sim.ImpactY, GetActorHitbox(a))
					if d >= float64(blastR) {
						continue
					}
					weakHit := sim.HitWeakPoint && sim.HitEntityID == a.ID
					tot, baseDmg, crit := CalcDamage(
						actor, a, d, float64(blastR),
						damagePlus, shootMinus,
						g.TurnMods.IgnoreArmor, bonusCrit, g.RNG,
					)
					hr := ApplyHitDamage(g, actor, a, tot, baseDmg, crit, isFrost, powFrost, powBurn, weakHit)
					cp := hr
					hitMap[a.ID] = &cp
				}

				// Post-blast gravity settling & instant Abyss Pit-KO check!
				if dug {
					SettleActorsAfterBlast(g, actor, hitMap)
				}
			}

			hits := make([]HitResult, 0, len(hitMap))
			for _, h := range hitMap {
				hits = append(hits, *h)
			}
			replay.Projectiles = append(replay.Projectiles, ProjectileReplay{
				Index:      projIdx,
				DelayMs:    salvo*420 + (projIdx%len(spreads))*95,
				BallStyle:  ballStyle,
				GuidedLock: sim.GuidedLock,
				Points:     sim.Points,
				Impact: ProjectileImpact{
					X:            round1(sim.ImpactX),
					Y:            round1(sim.ImpactY),
					HitType:      sim.HitType,
					CraterRadius: craterR,
					Dug:          dug,
					Hits:         hits,
				},
			})
			projIdx++
		}
	}

	g.LastShotReplay = replay

	// Firing grants +25 Dander (unless POW was fired this turn).
	if !isPow && actor.Alive {
		actor.Dander = minInt(MaxDander, actor.Dander+25)
	}

	// Exact CTB Fire Delay: baseDelay + weapon.delay + sum(usedItems.delay) + min(turnSecondsUsed, 20) * 15.
	secs := clampInt(act.TurnSecondsUsed, 0, 20)
	baseDelay := CalcBaseDelay(actor.Agility, actor.Attack)
	actor.Delay += baseDelay + w.Delay + g.TurnMods.ItemDelayAdded + secs*15

	g.pushEvent("shot", actor.ID,
		fmt.Sprintf("%s khai hỏa (góc %d°, lực %d)", actor.DisplayName, act.Angle, act.Power),
		fmt.Sprintf("%s fired (angle %d, power %d)", actor.DisplayName, act.Angle, act.Power))

	g.advanceTurn()
	return nil
}

// StepAI executes one AI turn if the active actor is a bot, boss, or minion.
func (g *GameState) StepAI() (bool, error) {
	if g.Phase == PhaseGameOver {
		return false, nil
	}
	idx := g.findActorIndex(g.ActiveActorID)
	if idx < 0 {
		return false, nil
	}
	active := &g.Actors[idx]
	if !active.Alive {
		g.advanceTurn()
		return true, nil
	}

	switch active.Kind {
	case ActorKindBoss:
		ExecuteBossTurn(g, idx)
		g.advanceTurn()
		return true, nil
	case ActorKindMinion:
		ExecuteMinionTurn(g, idx)
		g.advanceTurn()
		return true, nil
	case ActorKindPlayer:
		if !active.IsBot {
			return false, nil
		}
		if err := DecideAndExecuteBotTurn(g, idx); err != nil {
			return false, err
		}
		return true, nil
	default:
		return false, nil
	}
}

func (g *GameState) advanceTurn() {
	if g.checkVictory() {
		return
	}
	ms := GetMapSpec(g.MapID)

	for guard := 0; guard < 16; guard++ {
		if g.TurnNumber >= MaxMatchTurns {
			g.resolveTurnCap()
			return
		}
		// Pick living actor with minimum CTB Delay (tie-break by seat order).
		nextIdx := -1
		minDelay := math.MaxInt32
		for i := range g.Actors {
			if !g.Actors[i].Alive {
				continue
			}
			if g.Actors[i].Delay < minDelay {
				minDelay = g.Actors[i].Delay
				nextIdx = i
			}
		}
		if nextIdx < 0 {
			g.resolveTurnCap()
			return
		}

		// Subtract minDelay from all living actors.
		for i := range g.Actors {
			if g.Actors[i].Alive {
				g.Actors[i].Delay -= minDelay
				if g.Actors[i].Delay < 0 {
					g.Actors[i].Delay = 0
				}
			}
		}

		g.TurnNumber++
		active := &g.Actors[nextIdx]
		g.ActiveActorID = active.ID
		g.TurnMods = DefaultTurnModifiers()

		// Step wind random walk on player & boss turns (not every tiny minion).
		if active.Kind != ActorKindMinion {
			g.WindTenths, g.NextWindTenths = StepWindRandomWalk(
				g.WindTenths, g.NextWindTenths, g.RNG,
				ms.WindMinTenths, ms.WindMaxTenths, ms.WindStepMax,
			)
		}

		// Start-of-turn Burn DoT (non-lethal floor at 1 HP).
		if active.Status.BurnTurns > 0 {
			burn := active.Status.BurnDamage
			if burn <= 0 {
				burn = 95
			}
			if active.HP > 1 {
				active.HP = maxInt(1, active.HP-burn)
			}
			active.Status.BurnTurns--
			g.pushEvent("info", active.ID,
				fmt.Sprintf("%s chịu -%d HP sát thương Thiêu Đốt!", active.DisplayName, burn),
				fmt.Sprintf("%s took -%d Burn damage!", active.DisplayName, burn))
		}

		// Decrement cooldowns and timed buffs.
		if active.FlyCooldown > 0 {
			active.FlyCooldown--
		}
		if active.Status.StealthTurns > 0 {
			active.Status.StealthTurns--
		}
		if active.Status.NoHoleTurns > 0 {
			active.Status.NoHoleTurns--
		}
		if active.Status.SealedTurns > 0 {
			active.Status.SealedTurns--
		}

		// Frozen turn auto-skip: adds full turn-equivalent delay and decrements FrozenTurns
		// so a 2-turn Frost leaves target visibly frozen during the attacker's follow-up turn.
		if active.Status.FrozenTurns > 0 {
			active.Status.FrozenTurns--
			active.Delay += CalcBaseDelay(active.Agility, active.Attack) + 300
			g.pushEvent("info", active.ID,
				fmt.Sprintf("%s đang bị Đóng Băng và mất lượt!", active.DisplayName),
				fmt.Sprintf("%s is Frozen and skips turn!", active.DisplayName))
			if g.checkVictory() {
				return
			}
			continue
		}

		// Reset turn Energy (minus 50 if fatigued).
		fatigued := active.Status.FatigueTurns > 0
		if active.Status.FatigueTurns > 0 {
			active.Status.FatigueTurns--
		}
		active.MaxEnergy = CalcMaxEnergy(active.Agility, fatigued)
		active.Energy = active.MaxEnergy
		return
	}
}

func (g *GameState) checkVictory() bool {
	if g.Phase == PhaseGameOver {
		return true
	}

	if g.Mode == ModeBossRaid {
		bossAlive := false
		team1Alive := false
		for i := range g.Actors {
			a := &g.Actors[i]
			if a.Kind == ActorKindBoss && a.Alive {
				bossAlive = true
			}
			if a.Team == 1 && a.Kind == ActorKindPlayer && a.Alive {
				team1Alive = true
			}
		}
		if !bossAlive {
			// Boss defeated -> Team 1 wins! Clear remaining minions.
			for i := range g.Actors {
				if g.Actors[i].Kind == ActorKindMinion {
					g.Actors[i].Alive = false
					g.Actors[i].HP = 0
				}
			}
			g.finishMatch(1, "boss_defeated")
			return true
		}
		if !team1Alive {
			g.finishMatch(2, "raid_wiped")
			return true
		}
		return false
	}

	t1Alive, t2Alive := false, false
	for i := range g.Actors {
		a := &g.Actors[i]
		if !a.Alive {
			continue
		}
		if a.Team == 1 {
			t1Alive = true
		} else if a.Team == 2 {
			t2Alive = true
		}
	}
	if t1Alive && !t2Alive {
		g.finishMatch(1, "team_eliminated")
		return true
	}
	if t2Alive && !t1Alive {
		g.finishMatch(2, "team_eliminated")
		return true
	}
	if !t1Alive && !t2Alive {
		g.finishMatch(1, "double_ko")
		return true
	}
	return false
}

func (g *GameState) resolveTurnCap() {
	t1HP, t2HP := 0, 0
	for i := range g.Actors {
		a := &g.Actors[i]
		if !a.Alive {
			continue
		}
		if a.Team == 1 {
			t1HP += a.HP
		} else if a.Team == 2 {
			t2HP += a.HP
		}
	}
	winner := 1
	if t2HP > t1HP {
		winner = 2
	}
	g.finishMatch(winner, "turn_limit")
}

func (g *GameState) finishMatch(winnerTeam int, reason string) {
	g.Phase = PhaseGameOver
	g.WinnerTeam = winnerTeam
	g.EndReason = reason
	g.FinalStandings = ComputeFinalStandings(g)
	if len(g.FinalStandings) > 0 {
		g.WinnerID = g.FinalStandings[0].PlayerID
	}
	g.pushEvent("system", g.WinnerID,
		fmt.Sprintf("Trận đấu kết thúc! Đội %d giành chiến thắng!", winnerTeam),
		fmt.Sprintf("Match finished! Team %d wins!", winnerTeam))
}
