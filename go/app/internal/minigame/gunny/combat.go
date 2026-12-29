package gunny

import "math"

// CalcBaseDelay implements the exact BaseGunnyII CTB delay formula:
// baseDelay = 1600 - floor(1200 * agility / (agility + 1200)) + floor(attack / 10).
func CalcBaseDelay(agility, attack int) int {
	if agility < 0 {
		agility = 0
	}
	if attack < 0 {
		attack = 0
	}
	return 1600 - (1200*agility)/(agility+1200) + attack/10
}

// CalcMaxEnergy implements the exact BaseGunnyII per-turn energy formula:
// maxEnergy = 240 + floor(agility / 30), minus 50 if fatigued.
func CalcMaxEnergy(agility int, fatigued bool) int {
	if agility < 0 {
		agility = 0
	}
	e := 240 + agility/30
	if fatigued {
		e -= 50
		if e < 80 {
			e = 80
		}
	}
	return e
}

// CalcDamage computes exact BaseGunnyII damage with all documented bugs FIXED:
// - ignoreArmor properly zeroes effGuard and effDef (DR1 = 0, DR2 = 0)
// - effGuard clamped >= 0
// - critBonus properly parenthesized: floor((0.5 + lucky * 0.0003) * baseDmg)
func CalcDamage(
	attacker *ActorState,
	target *ActorState,
	dist float64,
	blastRadius float64,
	damagePlus float64,
	shootMinus float64,
	ignoreArmor bool,
	bonusCritPct float64,
	rng *DeterministicRNG,
) (totalDmg int, baseDmgInt int, isCrit bool) {
	if attacker == nil || target == nil || blastRadius <= 0 || dist >= blastRadius {
		return 0, 0, false
	}

	effGuard := 0.0
	effDef := 0.0
	if !ignoreArmor {
		effGuard = math.Max(0, float64(target.BaseGuard-3*attacker.Grade))
		effDef = math.Max(0, float64(target.Defence-attacker.Lucky))
	}

	dr1 := 0.0
	if effGuard > 0 {
		dr1 = 0.95 * effGuard / (500.0 + effGuard)
	}
	dr2 := 0.0
	if effDef > 0 {
		dr2 = 0.95 * effDef / (600.0 + effDef)
	}
	mitigation := 1.0 - (dr1 + dr2 - dr1*dr2)

	falloff := 1.0 - dist/(blastRadius*4.0)
	if falloff < 0.75 {
		falloff = 0.75
	}
	if falloff > 1.0 {
		falloff = 1.0
	}

	baseDmg := float64(attacker.BaseDamage) *
		(1.0 + float64(attacker.Attack)*0.001) *
		mitigation *
		damagePlus *
		shootMinus *
		falloff
	if baseDmg < 1.0 {
		baseDmg = 1.0
	}
	baseDmgInt = int(math.Floor(baseDmg))

	critChance := float64(attacker.Lucky)*75.0/(800.0+float64(attacker.Lucky)) + bonusCritPct
	if critChance > 95.0 {
		critChance = 95.0
	}
	if critChance < 0 {
		critChance = 0
	}

	totalDmg = baseDmgInt
	if rng != nil && rng.Float64()*100.0 < critChance {
		isCrit = true
		critBonus := int(math.Floor((0.5 + float64(attacker.Lucky)*0.0003) * baseDmg))
		if critBonus < 1 {
			critBonus = 1
		}
		totalDmg = baseDmgInt + critBonus
	}
	return totalDmg, baseDmgInt, isCrit
}

// ApplyHitDamage mutates target HP/status/dander and attacker stats for one blast hit.
func ApplyHitDamage(
	g *GameState,
	attacker *ActorState,
	target *ActorState,
	totalDmg int,
	baseDmg int,
	isCrit bool,
	isFrostBall bool,
	applyPowFrost bool,
	applyPowBurn bool,
	hitWeakPoint bool,
) HitResult {
	res := HitResult{
		TargetID: target.ID,
		NewHP:    target.HP,
		NewX:     target.X,
		NewY:     target.Y,
	}
	if !target.Alive {
		return res
	}

	// Frost bomb: freezes living target (or thaws if already frozen) without dealing damage.
	if isFrostBall {
		if target.Status.FrozenTurns > 0 {
			target.Status.FrozenTurns = 0
			res.Thawed = true
		} else {
			freezeTurns := 2
			if target.Kind == ActorKindBoss {
				freezeTurns = 1
				// Freezing Mathias during rage charge interrupts the wipe!
				if target.BossID == BossMathias && target.BossRageState == "charging" {
					target.BossRageState = "interrupted"
				}
			}
			target.Status.FrozenTurns = freezeTurns
			res.Froze = true
		}
		target.Status.StealthTurns = 0
		res.NewHP = target.HP
		return res
	}

	// Standard Gunny Frost rule: hitting a frozen target deals 0 damage and immediately thaws it!
	if target.Status.FrozenTurns > 0 {
		target.Status.FrozenTurns = 0
		res.Thawed = true
		res.Damage = 0
		res.NewHP = target.HP
		return res
	}

	// Weak-point hit on Mathias during rage charge grants 1.5x bonus damage + immediate interrupt!
	if hitWeakPoint && target.BossID == BossMathias && target.BossRageState == "charging" {
		totalDmg = int(math.Round(float64(totalDmg) * 1.5))
		isCrit = true
		target.BossRageState = "interrupted"
	}

	// Friendly / self-fire clamp: cannot self-KO via damage (only Abyss Pit-KO kills).
	if attacker != nil && attacker.Team == target.Team && totalDmg >= target.HP {
		totalDmg = maxInt(0, target.HP-1)
		isCrit = false
	}

	target.HP -= totalDmg
	target.Status.StealthTurns = 0
	if target.Status.NoHoleTurns > 0 {
		// NoHole protects the crater dig for this impact, then breaks on hit.
		target.Status.NoHoleTurns = 0
	}

	res.Damage = totalDmg
	res.IsCrit = isCrit

	if attacker != nil && attacker.Team != target.Team && totalDmg > 0 {
		attacker.DamageDealt += totalDmg
		if totalDmg > attacker.BestHit {
			attacker.BestHit = totalDmg
		}
	}

	// Mathias rage damage threshold check (>= 450 dmg interrupts rage charge).
	if target.Kind == ActorKindBoss && target.BossID == BossMathias && target.BossRageState == "charging" {
		target.BossRageDamageTaken += totalDmg
		if target.BossRageDamageTaken >= 450 {
			target.BossRageState = "interrupted"
		}
	}

	if target.HP <= 0 {
		target.HP = 0
		target.Alive = false
		target.KOReason = "damage"
		g.ElimCounter++
		target.EliminationOrder = g.ElimCounter
		res.Killed = true
		if attacker != nil && attacker.Team != target.Team {
			attacker.Kills++
			if target.Kind == ActorKindBoss {
				attacker.BossKilled = true
			}
		}
	} else {
		// Non-lethal damage Dander gain: +floor((baseDmg * 2 / 5 + 5) / 2), capped 200.
		if baseDmg > 0 {
			danderGain := (baseDmg*2/5 + 5) / 2
			if danderGain > 0 {
				target.Dander = minInt(MaxDander, target.Dander+danderGain)
			}
		}
		// Weapon POW status procs (Tu Lanh Frost, Rong Lua Burn)
		if applyPowFrost {
			target.Status.FrozenTurns = 1
			res.Froze = true
			if target.BossID == BossMathias && target.BossRageState == "charging" {
				target.BossRageState = "interrupted"
			}
		}
		if applyPowBurn {
			target.Status.BurnTurns = 2
			target.Status.BurnDamage = 95
			res.Burned = true
		}
	}

	res.NewHP = target.HP
	return res
}

// SettleActorsAfterBlast drops every living actor vertically after terrain destruction.
// Any actor with no solid pixel below falls to AbyssY for an INSTANT ABYSS PIT-KO!
func SettleActorsAfterBlast(g *GameState, attacker *ActorState, hitsByTarget map[string]*HitResult) {
	if g == nil || g.Terrain == nil {
		return
	}
	for i := range g.Actors {
		a := &g.Actors[i]
		if !a.Alive {
			continue
		}
		// Boss thrones sit on Bedrock, but still settle vertically if fore above bedrock was dug.
		groundY, ok := g.Terrain.FindGroundY(a.X, maxInt(0, a.Y-2))
		if !ok || groundY >= AbyssY {
			// INSTANT ABYSS PIT-KO! Bypasses self-damage clamp and shields!
			a.Y = AbyssY
			a.HP = 0
			a.Alive = false
			a.KOReason = "abyss"
			g.ElimCounter++
			a.EliminationOrder = g.ElimCounter

			if attacker != nil && attacker.Team != a.Team {
				attacker.Kills++
				attacker.PitKOs++
				if a.Kind == ActorKindBoss {
					attacker.BossKilled = true
				}
			}
			if h, exists := hitsByTarget[a.ID]; exists {
				h.AbyssKO = true
				h.Killed = true
				h.NewHP = 0
				h.NewX = a.X
				h.NewY = AbyssY
			} else {
				hitsByTarget[a.ID] = &HitResult{
					TargetID: a.ID,
					Damage:   0,
					Killed:   true,
					AbyssKO:  true,
					NewHP:    0,
					NewX:     a.X,
					NewY:     AbyssY,
				}
			}
			continue
		}

		a.Y = groundY
		if h, exists := hitsByTarget[a.ID]; exists {
			h.NewX = a.X
			h.NewY = a.Y
		}
	}
}
