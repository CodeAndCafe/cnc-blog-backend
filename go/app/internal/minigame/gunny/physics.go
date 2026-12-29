package gunny

import "math"

// BallPhysicsParams configures one projectile's aerodynamic constants.
type BallPhysicsParams struct {
	Weight float64
	Wind   float64
	Drag   float64
	Mass   float64
}

// ActorHitbox is an actor's world-space collision bounding box.
type ActorHitbox struct {
	Left    float64
	Right   float64
	Top     float64
	Bottom  float64
	CenterX float64
	CenterY float64
}

// WeakPointRect is Mathias's exposed glowing crown hitbox during rage charge.
type WeakPointRect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// SpreadParam defines one projectile in a multi-ball spread (exact BaseGunnyII Living.cs:593-613).
type SpreadParam struct {
	SpeedMult      float64
	AngleOffsetDeg float64
}

// SpreadParams returns the exact multi-ball launch multipliers for ballCount.
func SpreadParams(ballCount int) []SpreadParam {
	switch ballCount {
	case 3:
		return []SpreadParam{
			{SpeedMult: 1.0, AngleOffsetDeg: 0},
			{SpeedMult: 0.9, AngleOffsetDeg: -5},
			{SpeedMult: 1.1, AngleOffsetDeg: 5},
		}
	case 2:
		return []SpreadParam{
			{SpeedMult: 1.0, AngleOffsetDeg: 0},
			{SpeedMult: 0.94, AngleOffsetDeg: 4},
		}
	default:
		return []SpreadParam{{SpeedMult: 1.0, AngleOffsetDeg: 0}}
	}
}

// LaunchSpeed maps UI power [0..100] to launch velocity in px/s (120..1270).
func LaunchSpeed(power float64) float64 {
	p := math.Max(0, math.Min(100, power))
	return 120.0 + p*11.5
}

// WorldAngleDeg maps facing (-1 | 1) and aim angleDeg into screen-space degrees (+Y down, upward < 0).
func WorldAngleDeg(angleDeg float64, facing int) float64 {
	if facing >= 0 {
		return -angleDeg
	}
	return -(180.0 - angleDeg)
}

// GetActorHitbox returns the world-space collision AABB for an actor.
func GetActorHitbox(a *ActorState) ActorHitbox {
	hw := float64(a.HitboxHalfW)
	hh := float64(a.HitboxH)
	if hw <= 0 {
		if a.Kind == ActorKindBoss {
			hw = 56
		} else {
			hw = 18
		}
	}
	if hh <= 0 {
		if a.Kind == ActorKindBoss {
			hh = 120
		} else if a.Kind == ActorKindMinion {
			hh = 34
		} else {
			hh = 38
		}
	}
	ax := float64(a.X)
	ay := float64(a.Y)
	return ActorHitbox{
		Left:    ax - hw,
		Right:   ax + hw,
		Top:     ay - hh,
		Bottom:  ay,
		CenterX: ax,
		CenterY: ay - hh*0.5,
	}
}

// GetMathiasWeakPointRect returns the raised bomb crown rect when Mathias is charging rage.
func GetMathiasWeakPointRect(a *ActorState) *WeakPointRect {
	if a == nil || a.Kind != ActorKindBoss || a.BossID != BossMathias || a.BossRageState != "charging" {
		return nil
	}
	return &WeakPointRect{
		X:      a.X - 38,
		Y:      a.Y - 178,
		Width:  76,
		Height: 50,
	}
}

// DistanceToHitbox computes Euclidean distance from (px, py) to the closest point on box.
func DistanceToHitbox(px, py float64, box ActorHitbox) float64 {
	cx := math.Max(box.Left, math.Min(box.Right, px))
	cy := math.Max(box.Top, math.Min(box.Bottom, py))
	return math.Hypot(px-cx, py-cy)
}

// StepWindRandomWalk advances windTenths toward nextWindTenths by rng(0..stepMax),
// immediately re-rolling nextWindTenths when reaching or crossing target (fixing BaseGunnyII Bug #3).
func StepWindRandomWalk(windTenths, nextWindTenths int, rng *DeterministicRNG, minT, maxT, stepMax int) (int, int) {
	if stepMax <= 0 {
		stepMax = 10
	}
	delta := rng.Intn(stepMax + 1)
	nextW := windTenths
	target := nextWindTenths

	if nextW < target {
		nextW += delta
		if nextW >= target {
			if nextW > maxT {
				nextW = maxT
			}
			target = minT + rng.Intn(maxT-minT+1)
		}
	} else if nextW > target {
		nextW -= delta
		if nextW <= target {
			if nextW < minT {
				nextW = minT
			}
			target = minT + rng.Intn(maxT-minT+1)
		}
	} else {
		target = minT + rng.Intn(maxT-minT+1)
		if target > nextW {
			nextW += delta
		} else if target < nextW {
			nextW -= delta
		}
	}

	nextW = clampInt(nextW, minT, maxT)
	target = clampInt(target, minT, maxT)
	return nextW, target
}

// ProjectileSimInput configures one deterministic 25Hz semi-implicit Euler simulation.
type ProjectileSimInput struct {
	StartX          float64
	StartY          float64
	AngleDeg        float64
	Facing          int
	Power           float64
	SpeedMultiplier float64
	AngleOffsetDeg  float64
	MapID           MapID
	Wind            float64
	Ball            BallPhysicsParams
	ControlBall     bool
	ShooterID       string
	ShooterTeam     int
	IgnoreEntities  bool
	Terrain         *TerrainMask
	Actors          []ActorState
	CrystalWalls    []CrystalWall
}

// ProjectileSimOutput holds the full sampled trajectory and impact metadata.
type ProjectileSimOutput struct {
	Points       []TrajectoryPoint
	ImpactX      float64
	ImpactY      float64
	HitType      string // "terrain" | "entity" | "out_of_bounds" | "wall"
	HitEntityID  string
	HitWeakPoint bool
	HitWallID    string
	GuidedLock   bool
	FlightSteps  int
}

func round1(v float64) float64 {
	return math.Round(v*10.0) / 10.0
}

func round2(v float64) float64 {
	return math.Round(v*100.0) / 100.0
}

// SimulateProjectile runs the exact 25 Hz (dt = 0.04s) semi-implicit Euler integrator
// with 3px collision sweeps, 6x6 terrain checks, Crystal Walls, Mathias weak-point, and Guide homing.
func SimulateProjectile(in ProjectileSimInput) ProjectileSimOutput {
	mapSpec := GetMapSpec(in.MapID)
	speedMult := in.SpeedMultiplier
	if speedMult <= 0 {
		speedMult = 1.0
	}
	facing := 1
	if in.Facing < 0 {
		facing = -1
	}

	speed := LaunchSpeed(in.Power) * speedMult
	wAngle := WorldAngleDeg(in.AngleDeg, facing) + in.AngleOffsetDeg*float64(facing)
	rad := wAngle * math.Pi / 180.0

	x := in.StartX
	y := in.StartY
	vx := math.Cos(rad) * speed
	vy := math.Sin(rad) * speed

	// Canonical Gunny II Euler scaling: effMass = ball.Mass * 10 (10.0 standard),
	// gravity = map.Weight * 10 * ball.Weight (700 px/s^2), wind accel = wind * 18 * ball.Wind.
	baseMass := in.Ball.Mass
	if baseMass <= 0.25 {
		baseMass = 1.0
	}
	effMass := baseMass * 10.0
	arf := mapSpec.DragIndex * in.Ball.Drag
	gf := (mapSpec.Weight * 10.0) * in.Ball.Weight * effMass
	wf := in.Wind * 18.0 * in.Ball.Wind * effMass
	guidedLock := false

	points := make([]TrajectoryPoint, 0, 64)
	points = append(points, TrajectoryPoint{X: round1(x), Y: round1(y), T: 0})

	for step := 1; step <= MaxSimSteps; step++ {
		prevX := x
		prevY := y

		// Homing / Guide lock on descent within 160px -> 950 px/s straight lock, zero forces.
		if in.ControlBall && !guidedLock && vy > 0 {
			bestIdx := -1
			bestDist := HomingRadius
			for i := range in.Actors {
				a := &in.Actors[i]
				if !a.Alive || a.Team == in.ShooterTeam {
					continue
				}
				box := GetActorHitbox(a)
				d := math.Hypot(box.CenterX-x, box.CenterY-y)
				if d <= bestDist {
					bestDist = d
					bestIdx = i
				}
			}
			if bestIdx >= 0 {
				box := GetActorHitbox(&in.Actors[bestIdx])
				dx := box.CenterX - x
				dy := box.CenterY - y
				l := math.Max(1.0, math.Hypot(dx, dy))
				vx = (dx / l) * HomingSpeed
				vy = (dy / l) * HomingSpeed
				arf = 0
				gf = 0
				wf = 0
				guidedLock = true
			}
		}

		ax := (wf - arf*vx) / effMass
		vx += ax * DT
		x += vx * DT

		ay := (gf - arf*vy) / effMass
		vy += ay * DT
		y += vy * DT

		stepDist := math.Hypot(x-prevX, y-prevY)
		subSteps := maxInt(1, int(math.Ceil(stepDist/3.0)))
		tNow := round2(float64(step) * DT)

		for s := 1; s <= subSteps; s++ {
			frac := float64(s) / float64(subSteps)
			sx := prevX + (x-prevX)*frac
			sy := prevY + (y-prevY)*frac

			if sx < -120 || sx > float64(WorldWidth)+120 || sy > float64(WorldHeight)+70 {
				points = append(points, TrajectoryPoint{X: round1(sx), Y: round1(sy), T: tNow})
				return ProjectileSimOutput{
					Points:      points,
					ImpactX:     sx,
					ImpactY:     sy,
					HitType:     "out_of_bounds",
					GuidedLock:  guidedLock,
					FlightSteps: step,
				}
			}

			// Destructible Crystal Walls (Gulu King barrier)
			for i := range in.CrystalWalls {
				w := &in.CrystalWalls[i]
				if w.HP <= 0 {
					continue
				}
				halfW := float64(w.Width) * 0.5
				if sx >= float64(w.X)-halfW-3 && sx <= float64(w.X)+halfW+3 &&
					sy >= float64(w.Y-w.Height) && sy <= float64(w.Y) {
					points = append(points, TrajectoryPoint{X: round1(sx), Y: round1(sy), T: tNow})
					return ProjectileSimOutput{
						Points:      points,
						ImpactX:     sx,
						ImpactY:     sy,
						HitType:     "wall",
						HitWallID:   w.ID,
						GuidedLock:  guidedLock,
						FlightSteps: step,
					}
				}
			}

			// Living entity hitboxes (muzzle grace for shooter during first 4 steps = 0.16s)
			if !in.IgnoreEntities {
				for i := range in.Actors {
					a := &in.Actors[i]
					if !a.Alive {
						continue
					}
					if a.ID == in.ShooterID && step < 4 {
						continue
					}
					// Check Mathias glowing Bomb Crown Weak-Point first!
					if wp := GetMathiasWeakPointRect(a); wp != nil && a.Team != in.ShooterTeam {
						if sx >= float64(wp.X-6) && sx <= float64(wp.X+wp.Width+6) &&
							sy >= float64(wp.Y-6) && sy <= float64(wp.Y+wp.Height+6) {
							points = append(points, TrajectoryPoint{X: round1(sx), Y: round1(sy), T: tNow})
							return ProjectileSimOutput{
								Points:       points,
								ImpactX:      sx,
								ImpactY:      sy,
								HitType:      "entity",
								HitEntityID:  a.ID,
								HitWeakPoint: true,
								GuidedLock:   guidedLock,
								FlightSteps:  step,
							}
						}
					}

					box := GetActorHitbox(a)
					if sx >= box.Left-3 && sx <= box.Right+3 && sy >= box.Top-3 && sy <= box.Bottom+3 {
						points = append(points, TrajectoryPoint{X: round1(sx), Y: round1(sy), T: tNow})
						return ProjectileSimOutput{
							Points:      points,
							ImpactX:     sx,
							ImpactY:     sy,
							HitType:     "entity",
							HitEntityID: a.ID,
							GuidedLock:  guidedLock,
							FlightSteps: step,
						}
					}
				}
			}

			// 6x6 terrain collision check (only inside vertical arena bounds)
			if sy >= 0 && in.Terrain != nil && in.Terrain.IsBoxSolid(int(math.Round(sx)), int(math.Round(sy))) {
				points = append(points, TrajectoryPoint{X: round1(sx), Y: round1(sy), T: tNow})
				return ProjectileSimOutput{
					Points:      points,
					ImpactX:     sx,
					ImpactY:     sy,
					HitType:     "terrain",
					GuidedLock:  guidedLock,
					FlightSteps: step,
				}
			}
		}

		points = append(points, TrajectoryPoint{X: round1(x), Y: round1(y), T: tNow})
	}

	return ProjectileSimOutput{
		Points:      points,
		ImpactX:     x,
		ImpactY:     y,
		HitType:     "out_of_bounds",
		GuidedLock:  guidedLock,
		FlightSteps: MaxSimSteps,
	}
}
