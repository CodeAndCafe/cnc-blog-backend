package gunny

import (
	"fmt"
	"math"
)

// BossSpec defines one of the 3 iconic PvE Boss Raids (Section 3.4).
type BossSpec struct {
	ID             BossID
	NameVi         string
	NameEn         string
	MapID          MapID
	MaxHP          int
	BaseDamage     int
	Attack         int
	Defence        int
	BaseGuard      int
	Agility        int
	Lucky          int
	Delay          int
	HitboxHalfW    int
	HitboxH        int
	ProximityRange int
	MinionKind     string
	MinionNameVi   string
	MinionHP       int
	MinionDamage   int
}

var bossCatalog = map[BossID]BossSpec{
	BossAntQueen: {
		ID: BossAntQueen, NameVi: "Kiến Chúa", NameEn: "Ant Queen",
		MapID: MapAntCave, MaxHP: 4200, BaseDamage: 185,
		Attack: 135, Defence: 110, BaseGuard: 110, Agility: 85, Lucky: 60, Delay: 1450,
		HitboxHalfW: 54, HitboxH: 112, ProximityRange: 170,
		MinionKind: "worker_ant", MinionNameVi: "Kiến Thợ", MinionHP: 340, MinionDamage: 115,
	},
	BossGuluKing: {
		ID: BossGuluKing, NameVi: "Vua Gà Gulu", NameEn: "Gulu King",
		MapID: MapGulu, MaxHP: 5600, BaseDamage: 215,
		Attack: 165, Defence: 135, BaseGuard: 130, Agility: 95, Lucky: 85, Delay: 1420,
		HitboxHalfW: 56, HitboxH: 122, ProximityRange: 160,
		MinionKind: "gulu_guard", MinionNameVi: "Lính Gà Gulu", MinionHP: 420, MinionDamage: 135,
	},
	BossMathias: {
		ID: BossMathias, NameVi: "Vua Bom Mathias", NameEn: "Bomb King Mathias",
		MapID: MapVolcano, MaxHP: 6800, BaseDamage: 240,
		Attack: 195, Defence: 155, BaseGuard: 145, Agility: 110, Lucky: 100, Delay: 1380,
		HitboxHalfW: 60, HitboxH: 130, ProximityRange: 165,
		MinionKind: "bombling", MinionNameVi: "Bom Cảm Tử", MinionHP: 280, MinionDamage: 260,
	},
}

func IsValidBossID(id BossID) bool {
	_, ok := bossCatalog[id]
	return ok
}

func GetBossSpec(id BossID) BossSpec {
	if b, ok := bossCatalog[id]; ok {
		return b
	}
	return bossCatalog[BossAntQueen]
}

// SpawnBossActor constructs the Boss ActorState settled onto the arena's boss throne.
func SpawnBossActor(g *GameState, bossID BossID, seatIndex int) ActorState {
	spec := GetBossSpec(bossID)
	ms := GetMapSpec(g.MapID)
	spawnX := ms.BossSpawnX
	spawnY, ok := g.Terrain.FindSurfaceNear(spawnX, ms.BossSpawnY)
	if !ok {
		spawnY = 500
	}
	return ActorState{
		ID:            fmt.Sprintf("boss_%s", spec.ID),
		Kind:          ActorKindBoss,
		PlayerType:    PlayerTypeBot,
		DisplayName:   spec.NameVi,
		Team:          2,
		SeatIndex:     seatIndex,
		IsBot:         true,
		BotDifficulty: g.BotDifficulty,
		WeaponID:      WeaponPhao,
		AvatarID:      AvatarKnight,
		BossID:        spec.ID,
		X:             spawnX,
		Y:             spawnY,
		Facing:        -1,
		Angle:         45,
		HP:            spec.MaxHP,
		MaxHP:         spec.MaxHP,
		Alive:         true,
		Grade:         DefaultBaseGrade,
		Attack:        spec.Attack,
		Defence:       spec.Defence,
		Agility:       spec.Agility,
		Lucky:         spec.Lucky,
		BaseDamage:    spec.BaseDamage,
		BaseGuard:     spec.BaseGuard,
		Delay:         spec.Delay / 2,
		Energy:        300,
		MaxEnergy:     300,
		ItemCharges:   map[ItemID]int{},
		BossRageState: "idle",
		BossSweepSide: -1,
		HitboxHalfW:   spec.HitboxHalfW,
		HitboxH:       spec.HitboxH,
	}
}

func countLivingMinions(g *GameState) int {
	n := 0
	for i := range g.Actors {
		if g.Actors[i].Alive && g.Actors[i].Kind == ActorKindMinion {
			n++
		}
	}
	return n
}

func spawnMinions(g *GameState, spec BossSpec, xs []int, maxAlive int) []string {
	spawnedIDs := make([]string, 0, len(xs))
	for _, mx := range xs {
		if countLivingMinions(g) >= maxAlive {
			break
		}
		my, ok := g.Terrain.FindSurfaceNear(mx, 430)
		if !ok {
			continue
		}
		g.MinionSeq++
		id := fmt.Sprintf("minion_%s_%d", spec.MinionKind, g.MinionSeq)
		g.Actors = append(g.Actors, ActorState{
			ID:          id,
			Kind:        ActorKindMinion,
			PlayerType:  PlayerTypeBot,
			DisplayName: spec.MinionNameVi,
			Team:        2,
			SeatIndex:   len(g.Actors),
			IsBot:       true,
			WeaponID:    WeaponLuudan,
			AvatarID:    AvatarKnight,
			MinionKind:  spec.MinionKind,
			X:           mx,
			Y:           my,
			Facing:      -1,
			Angle:       45,
			HP:          spec.MinionHP,
			MaxHP:       spec.MinionHP,
			Alive:       true,
			Grade:       10,
			Attack:      80,
			Defence:     40,
			Agility:     75,
			Lucky:       30,
			BaseDamage:  spec.MinionDamage,
			BaseGuard:   45,
			Delay:       900,
			Energy:      200,
			MaxEnergy:   200,
			ItemCharges: map[ItemID]int{},
			HitboxHalfW: 18,
			HitboxH:     34,
		})
		spawnedIDs = append(spawnedIDs, id)
	}
	return spawnedIDs
}

func livingTeamPlayers(g *GameState, team int) []int {
	out := make([]int, 0, 2)
	for i := range g.Actors {
		if g.Actors[i].Alive && g.Actors[i].Team == team && g.Actors[i].Kind == ActorKindPlayer {
			out = append(out, i)
		}
	}
	return out
}

func applyDirectBossDamage(g *GameState, boss *ActorState, target *ActorState, rawDmg int, reason string) int {
	if !target.Alive {
		return 0
	}
	// Frozen target takes 0 on standard non-shatter hits and thaws (shatter is handled explicitly).
	if reason != "shatter" && reason != "wipe" && target.Status.FrozenTurns > 0 {
		target.Status.FrozenTurns = 0
		return 0
	}
	if rawDmg < 1 {
		rawDmg = 1
	}
	target.HP -= rawDmg
	target.Status.StealthTurns = 0
	if target.HP <= 0 {
		target.HP = 0
		target.Alive = false
		if reason == "wipe" {
			target.KOReason = "wipe"
		} else {
			target.KOReason = "damage"
		}
		g.ElimCounter++
		target.EliminationOrder = g.ElimCounter
		boss.Kills++
	} else {
		gain := (rawDmg*2/5 + 5) / 2
		target.Dander = minInt(MaxDander, target.Dander+gain)
	}
	return rawDmg
}

// fireBossProjectiles runs N aimed boss ballistic shots and returns ProjectileReplays.
func fireBossProjectiles(
	g *GameState,
	bossIdx int,
	targetIdx int,
	count int,
	style BallStyle,
	craterR int,
	blastR int,
	dmgScale float64,
	preferHighArc bool,
	isFrost bool,
) ([]ProjectileReplay, int, int) {
	boss := &g.Actors[bossIdx]
	target := &g.Actors[targetIdx]
	targetBox := GetActorHitbox(target)

	ball := BallPhysicsParams{Weight: 1.0, Wind: 1.0, Drag: 0.95, Mass: 1.0}
	sol := SolveBallisticShot(BallisticSolveParams{
		Shooter:          boss,
		TargetX:          targetBox.CenterX,
		TargetY:          targetBox.CenterY,
		MinAngle:         20,
		MaxAngle:         75,
		MapID:            g.MapID,
		Wind:             float64(g.WindTenths) / 10.0,
		WindCompensation: 0.92,
		Ball:             ball,
		Terrain:          g.Terrain,
		Actors:           g.Actors,
		CrystalWalls:     g.CrystalWalls,
		PreferHighArc:    preferHighArc,
	})
	boss.Facing = sol.Facing
	boss.Angle = sol.Angle
	boss.LastPower = sol.Power

	projs := make([]ProjectileReplay, 0, count)
	for i := 0; i < count; i++ {
		scatterP := float64(g.RNG.Intn(7)-3) * 0.8
		scatterA := float64(i) * 3.0
		if i > 0 {
			scatterP += float64(i) * 2.0
		}
		pwr := math.Max(12, math.Min(100, float64(sol.Power)+scatterP))
		ang := math.Max(15, math.Min(78, float64(sol.Angle)+scatterA))
		sim := SimulateProjectile(ProjectileSimInput{
			StartX:       float64(boss.X + boss.Facing*36),
			StartY:       float64(boss.Y - boss.HitboxH/2),
			AngleDeg:     ang,
			Facing:       boss.Facing,
			Power:        pwr,
			MapID:        g.MapID,
			Wind:         float64(g.WindTenths) / 10.0,
			Ball:         ball,
			ShooterID:    boss.ID,
			ShooterTeam:  boss.Team,
			Terrain:      g.Terrain,
			Actors:       g.Actors,
			CrystalWalls: g.CrystalWalls,
		})

		dug := false
		hitMap := make(map[string]*HitResult)
		if sim.HitType == "wall" && sim.HitWallID != "" {
			damageCrystalWall(g, sim.HitWallID, 180)
		}
		if sim.HitType != "out_of_bounds" {
			ix := int(math.Round(sim.ImpactX))
			iy := int(math.Round(sim.ImpactY))
			if !isFrost && craterR > 0 && sim.HitType != "wall" {
				noHoleBlocked := false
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

			for k := range g.Actors {
				a := &g.Actors[k]
				if !a.Alive || a.Team == boss.Team {
					continue
				}
				d := DistanceToHitbox(sim.ImpactX, sim.ImpactY, GetActorHitbox(a))
				if d < float64(blastR) {
					tot, baseDmg, crit := CalcDamage(boss, a, d, float64(blastR), dmgScale, 1.0, false, 0, g.RNG)
					hr := ApplyHitDamage(g, boss, a, tot, baseDmg, crit, isFrost, false, false, false)
					cp := hr
					hitMap[a.ID] = &cp
				}
			}
			if dug {
				SettleActorsAfterBlast(g, boss, hitMap)
			}
		}

		hits := make([]HitResult, 0, len(hitMap))
		for _, h := range hitMap {
			hits = append(hits, *h)
		}
		projs = append(projs, ProjectileReplay{
			Index:      i,
			DelayMs:    i * 320,
			BallStyle:  style,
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
	}
	return projs, sol.Angle, sol.Power
}

// ExecuteBossTurn runs one full iconic PvE Boss Raid turn (Ant Queen, Gulu King, or Mathias).
func ExecuteBossTurn(g *GameState, bossIdx int) {
	boss := &g.Actors[bossIdx]
	spec := GetBossSpec(boss.BossID)
	windBefore := float64(g.WindTenths) / 10.0

	g.ReplaySeq++
	replay := &ShotReplay{
		Seq:         g.ReplaySeq,
		ShooterID:   boss.ID,
		ShooterName: boss.DisplayName,
		WeaponID:    boss.WeaponID,
		UsedItems:   []ItemID{},
		Angle:       45,
		Power:       50,
		Facing:      boss.Facing,
		WindBefore:  windBefore,
		Projectiles: []ProjectileReplay{},
		BossEvents:  []BossEvent{},
	}
	g.BossBanner = ""

	players := livingTeamPlayers(g, 1)
	if len(players) == 0 {
		g.LastShotReplay = replay
		boss.Delay += spec.Delay
		return
	}

	// Check Proximity Punish Zone first (authentic BaseGunnyII anti-cheese mechanic!).
	nearTargets := make([]int, 0, len(players))
	for _, pi := range players {
		p := &g.Actors[pi]
		tooClose := false
		if boss.BossID == BossAntQueen && p.X > 1140 {
			tooClose = true
		} else if math.Abs(float64(p.X-boss.X)) < float64(spec.ProximityRange) {
			tooClose = true
		}
		if tooClose {
			nearTargets = append(nearTargets, pi)
		}
	}
	if len(nearTargets) > 0 && boss.BossRageState != "charging" {
		slamDmg := 440
		tids := make([]string, 0, len(nearTargets))
		for _, pi := range nearTargets {
			applyDirectBossDamage(g, boss, &g.Actors[pi], slamDmg, "proximity")
			tids = append(tids, g.Actors[pi].ID)
		}
		bx, by := boss.X, boss.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:      "sweep",
			Label:     fmt.Sprintf("%s trừng phạt cận chiến (-%d HP)!", boss.DisplayName, slamDmg),
			X:         &bx,
			Y:         &by,
			Damage:    &slamDmg,
			TargetIDs: tids,
		})
		g.pushEvent("boss", boss.ID,
			fmt.Sprintf("%s vung đòn cận chiến trừng phạt!", boss.DisplayName),
			fmt.Sprintf("%s unleashed a proximity punish slam!", boss.DisplayName))
		g.LastShotReplay = replay
		boss.Delay += spec.Delay
		return
	}

	switch boss.BossID {
	case BossAntQueen:
		runAntQueenCycle(g, bossIdx, spec, players, replay)
	case BossGuluKing:
		runGuluKingCycle(g, bossIdx, spec, players, replay)
	case BossMathias:
		runMathiasCycle(g, bossIdx, spec, players, replay)
	}

	// Re-fetch pointer after cycle in case spawnMinions reallocated g.Actors.
	boss = &g.Actors[bossIdx]
	boss.BossPhaseTurn++
	boss.Delay += spec.Delay
	g.LastShotReplay = replay
}

func runAntQueenCycle(g *GameState, bossIdx int, spec BossSpec, players []int, replay *ShotReplay) {
	boss := &g.Actors[bossIdx]
	phase := boss.BossPhaseTurn % 3
	switch phase {
	case 0:
		ids := spawnMinions(g, spec, []int{950, 1070}, 4)
		boss = &g.Actors[bossIdx]
		bx, by := 1010, boss.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:      "summon",
			Label:     fmt.Sprintf("Kiến Chúa triệu hồi %d Kiến Thợ!", len(ids)),
			X:         &bx,
			Y:         &by,
			TargetIDs: ids,
		})
		g.pushEvent("boss", boss.ID, "Kiến Chúa triệu hồi đàn Kiến Thợ!", "Ant Queen summoned Worker Ants!")
	case 1:
		targetIdx := players[g.RNG.Intn(len(players))]
		projs, ang, pwr := fireBossProjectiles(g, bossIdx, targetIdx, 2, BallStyleAcid, 30, 60, 0.85, true, false)
		replay.Projectiles = projs
		replay.Angle = ang
		replay.Power = pwr
		g.pushEvent("boss", boss.ID, "Kiến Chúa phóng song tiễn Độc Axit góc cao!", "Ant Queen fired Twin High-Arc Acid Volley!")
	case 2:
		healAmt := 280
		boss.HP = minInt(boss.MaxHP, boss.HP+healAmt)
		bx, by := boss.X, boss.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:   "heal",
			Label:  fmt.Sprintf("Kiến Chúa hấp thụ Sương Mật (+%d HP)!", healAmt),
			X:      &bx,
			Y:      &by,
			Damage: &healAmt,
		})
		g.pushEvent("boss", boss.ID, "Kiến Chúa hồi +280 HP bằng Sương Mật!", "Ant Queen healed +280 HP with Healing Dew!")
	}
}

func runGuluKingCycle(g *GameState, bossIdx int, spec BossSpec, players []int, replay *ShotReplay) {
	boss := &g.Actors[bossIdx]
	phase := boss.BossPhaseTurn % 4
	switch phase {
	case 0:
		// Turn 0: Royal Quake + clears old crystal walls
		g.CrystalWalls = []CrystalWall{}
		quakeDmg := 180
		tids := make([]string, 0, len(players))
		for _, pi := range players {
			applyDirectBossDamage(g, boss, &g.Actors[pi], quakeDmg, "quake")
			tids = append(tids, g.Actors[pi].ID)
		}
		bx, by := boss.X, boss.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:      "quake",
			Label:     fmt.Sprintf("Vua Gà Gulu giáng Địa Chấn Hoàng Gia (-%d HP)!", quakeDmg),
			X:         &bx,
			Y:         &by,
			Damage:    &quakeDmg,
			TargetIDs: tids,
		})
		g.pushEvent("boss", boss.ID, "Vua Gà Gulu giáng Địa Chấn Hoàng Gia!", "Gulu King triggered Royal Quake!")

	case 1:
		// Turn 1: Ice Bomb freezing a player + summons Crystal Ice Barrier
		targetIdx := players[g.RNG.Intn(len(players))]
		projs, ang, pwr := fireBossProjectiles(g, bossIdx, targetIdx, 1, BallStyleFrost, 0, 74, 0.0, false, true)
		replay.Projectiles = projs
		replay.IsFrost = true
		replay.Angle = ang
		replay.Power = pwr

		// Guarantee frost lands tactically if projectile landed close or summon barrier
		wallX := boss.X - 96
		wallY, ok := g.Terrain.FindSurfaceNear(wallX, boss.Y)
		if !ok {
			wallY = boss.Y
		}
		g.CrystalWalls = []CrystalWall{{
			ID:     fmt.Sprintf("cwall_%d", g.TurnNumber),
			X:      wallX,
			Y:      wallY,
			Width:  36,
			Height: 220,
			HP:     450,
			MaxHP:  450,
		}}
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:  "crystal_wall",
			Label: "Vua Gà Gulu dựng Tường Băng Pha Lê chắn đạn!",
			X:     &wallX,
			Y:     &wallY,
		})
		g.BossBanner = "Cảnh báo: Phá băng cho đồng đội ngay trước đòn Phá Băng lượt sau!"
		g.pushEvent("boss", boss.ID, "Vua Gà Gulu bắn Đạn Băng và dựng Tường Pha Lê!", "Gulu King fired Frost Bomb and raised Crystal Wall!")

	case 2:
		// Turn 2: SHATTER CHECK!
		frozenIDs := make([]string, 0)
		shatterDmg := 960
		for _, pi := range players {
			p := &g.Actors[pi]
			if p.Status.FrozenTurns > 0 {
				p.Status.FrozenTurns = 0
				applyDirectBossDamage(g, boss, p, shatterDmg, "shatter")
				frozenIDs = append(frozenIDs, p.ID)
			}
		}
		bx, by := boss.X, boss.Y
		if len(frozenIDs) > 0 {
			replay.BossEvents = append(replay.BossEvents, BossEvent{
				Kind:      "shatter",
				Label:     fmt.Sprintf("Vua Gà Gulu PHÁ BĂNG 3x (-%d HP)!", shatterDmg),
				X:         &bx,
				Y:         &by,
				Damage:    &shatterDmg,
				TargetIDs: frozenIDs,
			})
			g.pushEvent("boss", boss.ID, "Vua Gà Gulu tung đòn PHÁ BĂNG cực mạnh!", "Gulu King unleashed 3x Ice Shatter!")
		} else {
			ids := spawnMinions(g, spec, []int{940, 1040}, 4)
			boss = &g.Actors[bossIdx]
			replay.BossEvents = append(replay.BossEvents, BossEvent{
				Kind:      "summon",
				Label:     fmt.Sprintf("Phá Băng thất bại! Vua Gà triệu hồi %d Lính Gà Gulu!", len(ids)),
				X:         &bx,
				Y:         &by,
				TargetIDs: ids,
			})
			g.pushEvent("boss", boss.ID, "Không có mục tiêu bị đóng băng! Vua Gà gọi Lính Gà!", "Shatter dodged! Gulu King summoned Gulu Guards!")
		}

	case 3:
		// Turn 3: Royal Cannon Double-Shot + Self-Heal (+380 HP)
		targetIdx := players[g.RNG.Intn(len(players))]
		projs, ang, pwr := fireBossProjectiles(g, bossIdx, targetIdx, 2, BallStyleBossCannon, 34, 62, 0.90, false, false)
		replay.Projectiles = projs
		replay.Angle = ang
		replay.Power = pwr
		healAmt := 380
		boss.HP = minInt(boss.MaxHP, boss.HP+healAmt)
		bx, by := boss.X, boss.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:   "heal",
			Label:  fmt.Sprintf("Vua Gà Gulu khai hỏa Song Pháo và hồi +%d HP!", healAmt),
			X:      &bx,
			Y:      &by,
			Damage: &healAmt,
		})
		g.pushEvent("boss", boss.ID, "Vua Gà Gulu bắn Song Pháo và hồi +380 HP!", "Gulu King fired Royal Double Cannon and healed +380 HP!")
	}
}

func runMathiasCycle(g *GameState, bossIdx int, spec BossSpec, players []int, replay *ShotReplay) {
	boss := &g.Actors[bossIdx]
	phase := boss.BossPhaseTurn % 5
	switch phase {
	case 0:
		// Turn 0: Directional Half-Map Flame Sweep!
		sweepSide := boss.BossSweepSide
		if sweepSide != -1 && sweepSide != 1 {
			sweepSide = -1
		}
		sweepDmg := 340
		tids := make([]string, 0, len(players))
		for _, pi := range players {
			p := &g.Actors[pi]
			if (sweepSide < 0 && p.X <= boss.X) || (sweepSide > 0 && p.X >= boss.X) {
				applyDirectBossDamage(g, boss, p, sweepDmg, "sweep")
				tids = append(tids, p.ID)
			}
		}
		sideName := "trái"
		if sweepSide > 0 {
			sideName = "phải"
		}
		bx, by := boss.X, boss.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:      "sweep",
			Label:     fmt.Sprintf("Vua Bom Mathias Quét Lửa cánh %s (-%d HP)!", sideName, sweepDmg),
			X:         &bx,
			Y:         &by,
			Damage:    &sweepDmg,
			TargetIDs: tids,
		})
		boss.BossSweepSide = -sweepSide
		g.pushEvent("boss", boss.ID, fmt.Sprintf("Mathias quét lửa cánh %s!", sideName), "Mathias unleashed Directional Flame Sweep!")

	case 1:
		// Turn 1: Summons 2 Kamikaze Bomblings
		ids := spawnMinions(g, spec, []int{960, 1080}, 4)
		boss = &g.Actors[bossIdx]
		bx, by := 1020, boss.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:      "summon",
			Label:     fmt.Sprintf("Vua Bom Mathias thả %d Bom Cảm Tử!", len(ids)),
			X:         &bx,
			Y:         &by,
			TargetIDs: ids,
		})
		g.pushEvent("boss", boss.ID, "Mathias thả Bom Cảm Tử lao về phía xạ thủ!", "Mathias deployed Kamikaze Bomblings!")

	case 2:
		// Turn 2: Seal Curse + Twin Bomb Lob
		sealedTarget := &g.Actors[players[g.RNG.Intn(len(players))]]
		sealedTarget.Status.SealedTurns = 1
		targetIdx := players[g.RNG.Intn(len(players))]
		projs, ang, pwr := fireBossProjectiles(g, bossIdx, targetIdx, 2, BallStyleBossCannon, 34, 62, 0.90, true, false)
		replay.Projectiles = projs
		replay.Angle = ang
		replay.Power = pwr
		bx, by := sealedTarget.X, sealedTarget.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:      "sweep",
			Label:     fmt.Sprintf("Mathias Phong Ấn đạo cụ của %s và ném Song Bom!", sealedTarget.DisplayName),
			X:         &bx,
			Y:         &by,
			TargetIDs: []string{sealedTarget.ID},
		})
		g.pushEvent("boss", boss.ID, "Mathias tung Phong Ấn và ném Song Bom!", "Mathias cast Seal Curse and Twin Bomb Lob!")

	case 3:
		// Turn 3: RAGE CHARGE - raises Glowing Bomb Crown Weak-Point!
		boss.BossRageState = "charging"
		boss.BossRageDamageTaken = 0
		bx, by := boss.X, boss.Y-150
		banner := "Bắn trúng điểm yếu hoặc đóng Băng để ngắt chiêu!"
		g.BossBanner = banner
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:  "rage_charge",
			Label: "Vua Bom Mathias TỤ LỰC HỦY DIỆT! " + banner,
			X:     &bx,
			Y:     &by,
		})
		g.pushEvent("boss", boss.ID, "Mathias tụ lực Vương Miện Bom! "+banner, "Mathias is charging Calamity Blast! Hit weak-point or freeze to interrupt!")

	case 4:
		// Turn 4: INTERRUPT OR WIPE CHECK!
		bx, by := boss.X, boss.Y
		if boss.BossRageState == "interrupted" || boss.Status.FrozenTurns > 0 || boss.BossRageDamageTaken >= 450 {
			stunRecoil := 350
			boss.BossRageState = "idle"
			boss.BossRageDamageTaken = 0
			boss.Status.StunnedTurns = 0
			boss.HP -= stunRecoil
			if boss.HP <= 0 {
				boss.HP = 0
				boss.Alive = false
				boss.KOReason = "damage"
				g.ElimCounter++
				boss.EliminationOrder = g.ElimCounter
			}
			replay.BossEvents = append(replay.BossEvents, BossEvent{
				Kind:   "rage_interrupt",
				Label:  fmt.Sprintf("NGẮT CHIÊU THÀNH CÔNG! Mathias bị choáng phản dame -%d HP!", stunRecoil),
				X:      &bx,
				Y:      &by,
				Damage: &stunRecoil,
			})
			g.pushEvent("boss", boss.ID, "Ngắt chiêu thành công! Mathias bị choáng nặng!", "Rage interrupted! Mathias stunned!")
		} else {
			wipeDmg := 850
			boss.BossRageState = "idle"
			boss.BossRageDamageTaken = 0
			tids := make([]string, 0, len(players))
			for _, pi := range players {
				applyDirectBossDamage(g, boss, &g.Actors[pi], wipeDmg, "wipe")
				tids = append(tids, g.Actors[pi].ID)
			}
			replay.BossEvents = append(replay.BossEvents, BossEvent{
				Kind:      "rage_wipe",
				Label:     fmt.Sprintf("ĐẠI HỦY DIỆT MATHIAS! Toàn bản đồ chịu -%d HP!", wipeDmg),
				X:         &bx,
				Y:         &by,
				Damage:    &wipeDmg,
				TargetIDs: tids,
			})
			g.pushEvent("boss", boss.ID, "Vua Bom Mathias kích nổ Đại Hủy Diệt (-850 HP)!", "Mathias unleashed Calamity Blast (-850 HP)!")
		}
	}
}

// ExecuteMinionTurn moves a living minion toward nearest Team 1 player and attacks/detonates.
func ExecuteMinionTurn(g *GameState, minionIdx int) {
	m := &g.Actors[minionIdx]
	players := livingTeamPlayers(g, 1)
	if len(players) == 0 {
		m.Delay += 800
		return
	}

	// Pick nearest living player
	targetIdx := players[0]
	bestD := math.MaxFloat64
	for _, pi := range players {
		d := math.Hypot(float64(g.Actors[pi].X-m.X), float64(g.Actors[pi].Y-m.Y))
		if d < bestD {
			bestD = d
			targetIdx = pi
		}
	}
	target := &g.Actors[targetIdx]
	dir := -1
	if target.X > m.X {
		dir = 1
	}
	m.Facing = dir

	// March up to 35 steps (70px) stopping if within melee/detonation range or edge of pit.
	for step := 0; step < 35; step++ {
		if math.Hypot(float64(target.X-m.X), float64(target.Y-m.Y)) <= 85 {
			break
		}
		nx, ny, moved, fell := g.Terrain.FindNextWalkPoint(m.X, m.Y, dir)
		if !moved || fell {
			break
		}
		m.X = nx
		m.Y = ny
	}

	dist := math.Hypot(float64(target.X-m.X), float64(target.Y-m.Y))
	g.ReplaySeq++
	replay := &ShotReplay{
		Seq:         g.ReplaySeq,
		ShooterID:   m.ID,
		ShooterName: m.DisplayName,
		WeaponID:    m.WeaponID,
		UsedItems:   []ItemID{},
		Angle:       45,
		Power:       45,
		Facing:      m.Facing,
		WindBefore:  float64(g.WindTenths) / 10.0,
		Projectiles: []ProjectileReplay{},
		BossEvents:  []BossEvent{},
	}

	if m.MinionKind == "bombling" && dist <= 115 {
		detDmg := 280
		hitMap := make(map[string]*HitResult)
		dug := g.Terrain.DigCrater(m.X, m.Y, 36)
		if dug {
			g.Craters = append(g.Craters, CraterRecord{X: m.X, Y: m.Y, Radius: 36})
		}
		tids := make([]string, 0)
		for _, pi := range players {
			p := &g.Actors[pi]
			if math.Hypot(float64(p.X-m.X), float64(p.Y-m.Y)) <= 130 {
				applyDirectBossDamage(g, m, p, detDmg, "bombling")
				tids = append(tids, p.ID)
			}
		}
		m.HP = 0
		m.Alive = false
		m.KOReason = "detonate"
		if dug {
			SettleActorsAfterBlast(g, m, hitMap)
		}
		mx, my := m.X, m.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:      "bombling_explode",
			Label:     fmt.Sprintf("Bom Cảm Tử phát nổ (-%d HP)!", detDmg),
			X:         &mx,
			Y:         &my,
			Damage:    &detDmg,
			TargetIDs: tids,
		})
		g.LastShotReplay = replay
		m.Delay += 900
		return
	}

	if dist <= 95 {
		dmg := m.BaseDamage
		applyDirectBossDamage(g, m, target, dmg, "minion")
		mx, my := target.X, target.Y
		replay.BossEvents = append(replay.BossEvents, BossEvent{
			Kind:      "sweep",
			Label:     fmt.Sprintf("%s tấn công %s (-%d HP)!", m.DisplayName, target.DisplayName, dmg),
			X:         &mx,
			Y:         &my,
			Damage:    &dmg,
			TargetIDs: []string{target.ID},
		})
		g.LastShotReplay = replay
		m.Delay += 900
		return
	}

	// Non-bombling minions lob a short-range pebble when out of melee reach.
	if m.MinionKind != "bombling" {
		projs, ang, pwr := fireBossProjectiles(g, minionIdx, targetIdx, 1, BallStyleNormal, 18, 44, 0.75, false, false)
		replay.Projectiles = projs
		replay.Angle = ang
		replay.Power = pwr
		g.LastShotReplay = replay
	}
	m.Delay += 900
}

func damageCrystalWall(g *GameState, wallID string, dmg int) {
	kept := make([]CrystalWall, 0, len(g.CrystalWalls))
	for _, w := range g.CrystalWalls {
		if w.ID == wallID {
			w.HP -= dmg
			if w.HP > 0 {
				kept = append(kept, w)
			}
			continue
		}
		kept = append(kept, w)
	}
	g.CrystalWalls = kept
}
