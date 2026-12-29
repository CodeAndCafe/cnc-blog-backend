package gunny

import "math"

// TerrainMask stores the dual-layer 1-bit packed arena terrain at 2px resolution (800x450 = 45,000 bytes/layer).
// Fore is destructible soil/bridge/stone; Bedrock is indestructible foundation/ribs.
type TerrainMask struct {
	Fore    []byte
	Bedrock []byte
}

// NewTerrainMask allocates an empty 800x450 dual-layer 1-bit packed terrain mask.
func NewTerrainMask() *TerrainMask {
	size := GridH * GridStride
	return &TerrainMask{
		Fore:    make([]byte, size),
		Bedrock: make([]byte, size),
	}
}

// Clone returns an independent deep copy of the TerrainMask.
func (t *TerrainMask) Clone() *TerrainMask {
	if t == nil {
		return NewTerrainMask()
	}
	cp := NewTerrainMask()
	copy(cp.Fore, t.Fore)
	copy(cp.Bedrock, t.Bedrock)
	return cp
}

func clampInt(val, minV, maxV int) int {
	if val < minV {
		return minV
	}
	if val > maxV {
		return maxV
	}
	return val
}

// hashCraterNoise matches the JS/TS Math.imul hash bit-for-bit for deterministic crater edges.
func hashCraterNoise(cx, cy, gx, gy int) float64 {
	h := uint32(int32(cx)*73856093) ^
		uint32(int32(cy)*19349663) ^
		uint32(int32(gx)*83492791) ^
		uint32(int32(gy)*-1323752223) // 2971215073 as int32
	h ^= h >> 13
	h = uint32(int32(h) * 1274126177)
	h ^= h >> 16
	return float64(h%1000) / 1000.0
}

func setBit(layer []byte, gx, gy int, solid bool) {
	if gx < 0 || gx >= GridW || gy < 0 || gy >= GridH {
		return
	}
	idx := gy*GridStride + (gx >> 3)
	mask := byte(0x80 >> (uint(gx) & 7))
	if solid {
		layer[idx] |= mask
	} else {
		layer[idx] &^= mask
	}
}

func getBit(layer []byte, gx, gy int) bool {
	if gx < 0 || gx >= GridW || gy < 0 || gy >= GridH {
		return false
	}
	idx := gy*GridStride + (gx >> 3)
	mask := byte(0x80 >> (uint(gx) & 7))
	return (layer[idx] & mask) != 0
}

// SetFore sets a single world coordinate's 2x2 cell on the destructible foreground layer.
func (t *TerrainMask) SetFore(wx, wy int, solid bool) {
	if wx < 0 || wx >= WorldWidth || wy < 0 || wy >= WorldHeight {
		return
	}
	setBit(t.Fore, wx/CellSize, wy/CellSize, solid)
}

// SetBedrock sets a single world coordinate's 2x2 cell on the indestructible bedrock layer.
func (t *TerrainMask) SetBedrock(wx, wy int, solid bool) {
	if wx < 0 || wx >= WorldWidth || wy < 0 || wy >= WorldHeight {
		return
	}
	setBit(t.Bedrock, wx/CellSize, wy/CellSize, solid)
}

// IsFore checks whether the destructible foreground cell at (wx, wy) is solid.
func (t *TerrainMask) IsFore(wx, wy int) bool {
	if wx < 0 || wx >= WorldWidth || wy < 0 || wy >= WorldHeight {
		return false
	}
	return getBit(t.Fore, wx/CellSize, wy/CellSize)
}

// IsBedrock checks whether the indestructible bedrock cell at (wx, wy) is solid.
func (t *TerrainMask) IsBedrock(wx, wy int) bool {
	if wx < 0 || wx >= WorldWidth || wy < 0 || wy >= WorldHeight {
		return false
	}
	return getBit(t.Bedrock, wx/CellSize, wy/CellSize)
}

// IsSolid returns true if either the destructible foreground or indestructible bedrock layer is solid.
func (t *TerrainMask) IsSolid(wx, wy int) bool {
	if t == nil || wx < 0 || wx >= WorldWidth || wy < 0 || wy >= WorldHeight {
		return false
	}
	gx := wx / CellSize
	gy := wy / CellSize
	idx := gy*GridStride + (gx >> 3)
	mask := byte(0x80 >> (uint(gx) & 7))
	return ((t.Fore[idx] | t.Bedrock[idx]) & mask) != 0
}

// FillRectFore fills an inclusive world-coordinate rectangle on the Fore layer.
func (t *TerrainMask) FillRectFore(x0, y0, x1, y1 int) {
	t.fillRect(t.Fore, x0, y0, x1, y1, true)
}

// FillRectBedrock fills an inclusive world-coordinate rectangle on the Bedrock layer.
func (t *TerrainMask) FillRectBedrock(x0, y0, x1, y1 int) {
	t.fillRect(t.Bedrock, x0, y0, x1, y1, true)
}

func (t *TerrainMask) fillRect(layer []byte, x0, y0, x1, y1 int, solid bool) {
	gx0 := clampInt(x0/CellSize, 0, GridW-1)
	gx1 := clampInt(x1/CellSize, 0, GridW-1)
	gy0 := clampInt(y0/CellSize, 0, GridH-1)
	gy1 := clampInt(y1/CellSize, 0, GridH-1)
	for gy := gy0; gy <= gy1; gy++ {
		for gx := gx0; gx <= gx1; gx++ {
			setBit(layer, gx, gy, solid)
		}
	}
}

// FillCurveBand fills terrain between topFn(wx) and botFn(wx) matching JS Math.floor cell bounds.
func (t *TerrainMask) FillCurveBand(xStart, xEnd int, bedrock bool, topFn, botFn func(wx float64) float64) {
	layer := t.Fore
	if bedrock {
		layer = t.Bedrock
	}
	gx0 := clampInt(xStart/CellSize, 0, GridW-1)
	gx1 := clampInt(xEnd/CellSize, 0, GridW-1)
	for gx := gx0; gx <= gx1; gx++ {
		wx := float64(gx * CellSize)
		gy0 := clampInt(int(math.Floor(topFn(wx)/float64(CellSize))), 0, GridH-1)
		gy1 := clampInt(int(math.Floor(botFn(wx)/float64(CellSize))), 0, GridH-1)
		for gy := gy0; gy <= gy1; gy++ {
			setBit(layer, gx, gy, true)
		}
	}
}

// CarveEllipseFore clears an ellipse on Fore (used for castle stone archways).
func (t *TerrainMask) CarveEllipseFore(cx, cy, rx, ry float64) {
	gx0 := clampInt(int(math.Floor((cx-rx)/float64(CellSize))), 0, GridW-1)
	gx1 := clampInt(int(math.Floor((cx+rx)/float64(CellSize))), 0, GridW-1)
	gy0 := clampInt(int(math.Floor((cy-ry)/float64(CellSize))), 0, GridH-1)
	gy1 := clampInt(int(math.Floor((cy+ry)/float64(CellSize))), 0, GridH-1)
	for gy := gy0; gy <= gy1; gy++ {
		dy := (float64(gy*CellSize) - cy) / ry
		for gx := gx0; gx <= gx1; gx++ {
			dx := (float64(gx*CellSize) - cx) / rx
			if dx*dx+dy*dy <= 1.0 {
				setBit(t.Fore, gx, gy, false)
			}
		}
	}
}

// DigCrater clears a circle (with deterministic jagged edge noise) ONLY on the Fore layer.
// Bedrock bits are never cleared. Returns true if at least one Fore bit was cleared.
func (t *TerrainMask) DigCrater(cx, cy, radiusPx int) bool {
	if t == nil || radiusPx <= 0 {
		return false
	}
	rCells := int(math.Ceil(float64(radiusPx+4) / float64(CellSize)))
	gcx := cx / CellSize
	gcy := cy / CellSize
	gx0 := clampInt(gcx-rCells, 0, GridW-1)
	gx1 := clampInt(gcx+rCells, 0, GridW-1)
	gy0 := clampInt(gcy-rCells, 0, GridH-1)
	gy1 := clampInt(gcy+rCells, 0, GridH-1)

	maxJitter := math.Min(7.0, float64(radiusPx)*0.16)
	dug := false
	for gy := gy0; gy <= gy1; gy++ {
		wy := gy*CellSize + 1
		dy := float64(wy - cy)
		dy2 := dy * dy
		for gx := gx0; gx <= gx1; gx++ {
			if !getBit(t.Fore, gx, gy) {
				continue
			}
			wx := gx*CellSize + 1
			dx := float64(wx - cx)
			dist := math.Sqrt(dx*dx + dy2)
			jitter := (hashCraterNoise(cx, cy, gx, gy) - 0.5) * maxJitter
			if dist <= float64(radiusPx)+jitter {
				setBit(t.Fore, gx, gy, false)
				dug = true
			}
		}
	}
	return dug
}

// ApplyCraters deterministically replays a slice of CraterRecords in order.
func (t *TerrainMask) ApplyCraters(craters []CraterRecord) {
	for _, c := range craters {
		t.DigCrater(c.X, c.Y, c.Radius)
	}
}

// IsBoxSolid checks the 6x6 bomb AABB (-3,-3,+3,+3) centered at (wx, wy).
func (t *TerrainMask) IsBoxSolid(wx, wy int) bool {
	if t == nil {
		return false
	}
	return t.IsSolid(wx, wy) ||
		t.IsSolid(wx-3, wy-3) ||
		t.IsSolid(wx+3, wy-3) ||
		t.IsSolid(wx-3, wy+3) ||
		t.IsSolid(wx+3, wy+3)
}

// FindGroundY locates the foot Y coordinate scanning downward from startY to AbyssY.
// Returns (AbyssY, false) if no solid ground exists down to AbyssY (Abyss Pit-KO!).
func (t *TerrainMask) FindGroundY(wx, startY int) (int, bool) {
	if t == nil || wx < 0 || wx >= WorldWidth {
		return AbyssY, false
	}
	x := clampInt(wx, 4, WorldWidth-5)
	y0 := maxInt(0, startY)
	for y := y0; y < AbyssY; y += CellSize {
		if t.IsSolid(x, y) || t.IsSolid(x-2, y) || t.IsSolid(x+2, y) {
			return y, true
		}
	}
	return AbyssY, false
}

// FindSurfaceNear finds the surface Y near hintY (lifting out if slightly inside solid).
func (t *TerrainMask) FindSurfaceNear(wx, hintY int) (int, bool) {
	if t == nil || wx < 0 || wx >= WorldWidth {
		return AbyssY, false
	}
	x := clampInt(wx, 8, WorldWidth-9)
	y := clampInt(hintY, 20, AbyssY-2)
	if t.IsSolid(x, y) {
		up := y
		for up > 20 && t.IsSolid(x, up) {
			up -= CellSize
		}
		if up > 20 {
			return up + CellSize, true
		}
	}
	return t.FindGroundY(x, y)
}

// FindNextWalkPoint performs one authoritative STEP_X=2, MAX_CLIMB_Y=7, MAX_DROP_STEP_Y=12 walk tick.
// Returns (newX, newY, moved, fellToAbyss).
func (t *TerrainMask) FindNextWalkPoint(wx, wy, dir int) (int, int, bool, bool) {
	if t == nil || (dir != -1 && dir != 1) {
		return wx, wy, false, false
	}
	nx := wx + dir*StepX
	if nx < 28 || nx > WorldWidth-28 {
		return wx, wy, false, false
	}

	minScanY := maxInt(20, wy-MaxClimbY)
	maxScanY := minInt(AbyssY-1, wy+MaxDropStepY)

	foundY := -1
	for sy := minScanY; sy <= maxScanY; sy++ {
		hasFloor := t.IsSolid(nx, sy) || t.IsSolid(nx-1, sy) || t.IsSolid(nx+1, sy)
		airAbove := !t.IsSolid(nx, sy-4) && !t.IsSolid(nx, sy-14)
		if hasFloor && airAbove {
			foundY = sy
			break
		}
	}

	if foundY >= 0 {
		if foundY < wy && wy-foundY > MaxClimbY {
			return wx, wy, false, false
		}
		return nx, foundY, true, false
	}

	// Steep crater wall taller than MaxClimbY blocks walking out!
	if t.IsSolid(nx, wy-MaxClimbY) {
		return wx, wy, false, false
	}

	// Stepped off a ledge -> drop via gravity!
	landY, hasGround := t.FindGroundY(nx, wy+2)
	if !hasGround || landY >= AbyssY {
		return nx, AbyssY, true, true
	}
	return nx, landY, true, false
}

// MeasureTerrainDepth measures diggable Fore depth beneath (wx, wy).
// Returns -1 if Bedrock protects the floor directly below, else solid thickness in pixels.
func (t *TerrainMask) MeasureTerrainDepth(wx, wy int) int {
	if t == nil || wx < 0 || wx >= WorldWidth {
		return 0
	}
	depth := 0
	started := false
	for y := maxInt(0, wy); y < AbyssY; y += CellSize {
		if t.IsBedrock(wx, y) {
			return -1
		}
		if t.IsFore(wx, y) {
			started = true
			depth += CellSize
		} else if started {
			break
		}
	}
	return depth
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
