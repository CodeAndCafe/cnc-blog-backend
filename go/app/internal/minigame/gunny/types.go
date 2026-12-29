// Package gunny implements the deterministic server-authoritative Gunny II
// (DDTank II / Huyen Thoai Ga) ballistic artillery and PvE boss raid engine.
package gunny

import "errors"

const (
	WorldWidth   = 1600
	WorldHeight  = 900
	AbyssY       = 885
	CellSize     = 2
	GridW        = WorldWidth / CellSize  // 800
	GridH        = WorldHeight / CellSize // 450
	GridStride   = GridW / 8              // 100 bytes per row -> 45,000 bytes per layer
	DT           = 0.04                   // 25 Hz fixed Euler timestep
	MaxSimSteps  = 250                    // 10.0s max projectile flight
	MapWeight    = 70.0
	MapDrag      = 1.0
	BallMass     = 10.0
	StepX        = 2
	MaxClimbY    = 7
	MaxDropStepY = 12
	MaxDander    = 200
	MaxWindTenth = 40 // [-4.0 .. +4.0] in 0.1 steps
	HomingRadius = 160.0
	HomingSpeed  = 950.0

	DefaultBaseGrade = 15
	DefaultBaseHP    = 1650
	BaseAtkStat      = 120
	BaseDefStat      = 90
	BaseAgiStat      = 110
	BaseLukStat      = 100
	BaseGuardStat    = 95

	MaxWalkStepsPerAction = 40
	MaxMatchTurns         = 200
	MaxEventHistory       = 80
)

// Sentinel errors mapped by HTTP handlers to status codes.
var (
	ErrNotYourTurn        = errors.New("chưa đến lượt của bạn")
	ErrGameAlreadyOver    = errors.New("trận đấu đã kết thúc")
	ErrInvalidAction      = errors.New("hành động không hợp lệ")
	ErrInsufficientEnergy = errors.New("không đủ thể lực cho hành động này")
	ErrItemSealed         = errors.New("bạn đang bị phong ấn đạo cụ")
	ErrItemNoCharges      = errors.New("đã hết lượt sử dụng đạo cụ này")
	ErrItemOnCooldown     = errors.New("kỹ năng đang trong thời gian hồi chiêu")
	ErrInsufficientDander = errors.New("chưa đủ 200 điểm Nộ để kích hoạt POW")
	ErrInvalidAngle       = errors.New("góc bắn nằm ngoài phạm vi vũ khí")
	ErrInvalidPower       = errors.New("lực bắn phải nằm trong khoảng 5 đến 100")
	ErrInvalidConfig      = errors.New("cấu hình phòng đấu Gunny không hợp lệ")
)

type GameMode string

const (
	ModeSoloPvP   GameMode = "solo_pvp"
	ModeOnlinePvP GameMode = "online_pvp"
	ModeBossRaid  GameMode = "boss_raid"
)

type PlayerType string

const (
	PlayerTypeUser  PlayerType = "user"
	PlayerTypeGuest PlayerType = "guest"
	PlayerTypeBot   PlayerType = "bot"
)

type ActorKind string

const (
	ActorKindPlayer ActorKind = "player"
	ActorKindBoss   ActorKind = "boss"
	ActorKindMinion ActorKind = "minion"
)

type BotDifficulty string

const (
	BotEasy   BotDifficulty = "easy"
	BotMedium BotDifficulty = "medium"
	BotHard   BotDifficulty = "hard"
)

type WeaponID string

const (
	WeaponLugach    WeaponID = "lugach"
	WeaponSamset    WeaponID = "samset"
	WeaponPhao      WeaponID = "phao"
	WeaponPhitieu   WeaponID = "phitieu"
	WeaponLuudan    WeaponID = "luudan"
	WeaponTulanh    WeaponID = "tulanh"
	WeaponBoomerang WeaponID = "boomerang"
	WeaponRonglua   WeaponID = "ronglua"
)

type AvatarID string

const (
	AvatarKnight AvatarID = "knight"
	AvatarMage   AvatarID = "mage"
	AvatarRanger AvatarID = "ranger"
	AvatarCyber  AvatarID = "cyber"
)

type MapID string

const (
	MapBridge  MapID = "bridge"
	MapGulu    MapID = "gulu"
	MapAntCave MapID = "antcave"
	MapIcePeak MapID = "icepeak"
	MapVolcano MapID = "volcano"
)

type BossID string

const (
	BossAntQueen BossID = "ant_queen"
	BossGuluKing BossID = "gulu_king"
	BossMathias  BossID = "mathias"
)

type ItemID string

const (
	ItemAddTwo  ItemID = "add_two"
	ItemAddOne  ItemID = "add_one"
	ItemTriple  ItemID = "triple"
	ItemDmg50   ItemID = "dmg_50"
	ItemDmg40   ItemID = "dmg_40"
	ItemDmg30   ItemID = "dmg_30"
	ItemDmg20   ItemID = "dmg_20"
	ItemDmg10   ItemID = "dmg_10"
	ItemFly     ItemID = "fly"
	ItemFrost   ItemID = "frost"
	ItemHeal    ItemID = "heal"
	ItemHide    ItemID = "hide"
	ItemGuide   ItemID = "guide"
	ItemPierce  ItemID = "pierce"
	ItemNoHole  ItemID = "no_hole"
	ItemVane    ItemID = "vane"
)

type ActionType string

const (
	ActionMove      ActionType = "move"
	ActionUseItem   ActionType = "use_item"
	ActionTogglePow ActionType = "toggle_pow"
	ActionFire      ActionType = "fire"
	ActionSkip      ActionType = "skip"
)

type GamePhase string

const (
	PhasePlaying  GamePhase = "playing"
	PhaseGameOver GamePhase = "game_over"
)

type BallStyle string

const (
	BallStyleNormal     BallStyle = "normal"
	BallStylePow        BallStyle = "pow"
	BallStyleFly        BallStyle = "fly"
	BallStyleFrost      BallStyle = "frost"
	BallStyleAcid       BallStyle = "acid"
	BallStyleBossCannon BallStyle = "boss_cannon"
)

// CraterRecord is a compact, deterministic terrain destruction event replayed identically on client and server.
type CraterRecord struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Radius int `json:"radius"`
}

// CrystalWall represents Gulu King's destructible ice barrier that blocks projectiles.
type CrystalWall struct {
	ID     string `json:"id"`
	X      int    `json:"x"`
	Y      int    `json:"y"` // ground foot Y
	Width  int    `json:"width"`
	Height int    `json:"height"`
	HP     int    `json:"hp"`
	MaxHP  int    `json:"maxHp"`
}

// StatusEffects tracks turn-based status conditions on an actor.
type StatusEffects struct {
	FrozenTurns  int `json:"frozenTurns"`
	BurnTurns    int `json:"burnTurns"`
	BurnDamage   int `json:"burnDamage"`
	StealthTurns int `json:"stealthTurns"`
	NoHoleTurns  int `json:"noHoleTurns"`
	SealedTurns  int `json:"sealedTurns"`
	FatigueTurns int `json:"fatigueTurns"`
	StunnedTurns int `json:"stunnedTurns"`
}

// TurnModifiers holds the active actor's queued item/POW modifiers for the current shot.
type TurnModifiers struct {
	ShootCount     int      `json:"shootCount"`
	BallCount      int      `json:"ballCount"`
	DamagePlus     float64  `json:"damagePlus"`
	ShootMinus     float64  `json:"shootMinus"`
	ControlBall    bool     `json:"controlBall"`
	IgnoreArmor    bool     `json:"ignoreArmor"`
	IsPow          bool     `json:"isPow"`
	IsFly          bool     `json:"isFly"`
	IsFrost        bool     `json:"isFrost"`
	UsedItems      []ItemID `json:"usedItems"`
	ItemDelayAdded int      `json:"itemDelayAdded"`
}

// DefaultTurnModifiers returns clean initial modifiers at turn start.
func DefaultTurnModifiers() TurnModifiers {
	return TurnModifiers{
		ShootCount: 1,
		BallCount:  1,
		DamagePlus: 1.0,
		ShootMinus: 1.0,
		UsedItems:  []ItemID{},
	}
}

// ActorState is a living participant in the Gunny battle (player, bot, boss, or minion).
type ActorState struct {
	ID            string         `json:"id"`
	Kind          ActorKind      `json:"kind"`
	PlayerType    PlayerType     `json:"playerType"`
	DisplayName   string         `json:"displayName"`
	Username      string         `json:"username,omitempty"`
	AvatarURL     string         `json:"avatarUrl,omitempty"`
	AvatarSeed    string         `json:"avatarSeed,omitempty"`
	Team          int            `json:"team"`
	SeatIndex     int            `json:"seatIndex"`
	IsBot         bool           `json:"isBot"`
	BotDifficulty BotDifficulty  `json:"botDifficulty,omitempty"`
	WeaponID      WeaponID       `json:"weaponId"`
	AvatarID      AvatarID       `json:"avatarId"`
	BossID        BossID         `json:"bossId,omitempty"`
	MinionKind    string         `json:"minionKind,omitempty"`
	X             int            `json:"x"`
	Y             int            `json:"y"`
	Facing        int            `json:"facing"` // -1 left | 1 right
	Angle         int            `json:"angle"`
	LastPower     int            `json:"lastPower"`
	HP            int            `json:"hp"`
	MaxHP         int            `json:"maxHp"`
	Alive         bool           `json:"alive"`
	KOReason      string         `json:"koReason,omitempty"` // "" | "damage" | "abyss" | "detonate"
	Grade         int            `json:"grade"`
	Attack        int            `json:"attack"`
	Defence       int            `json:"defence"`
	Agility       int            `json:"agility"`
	Lucky         int            `json:"lucky"`
	BaseDamage    int            `json:"baseDamage"`
	BaseGuard     int            `json:"baseGuard"`
	Delay         int            `json:"delay"`
	Energy        int            `json:"energy"`
	MaxEnergy     int            `json:"maxEnergy"`
	Dander        int            `json:"dander"`
	FlyCooldown   int            `json:"flyCooldown"`
	ItemCharges   map[ItemID]int `json:"itemCharges"`
	Status        StatusEffects  `json:"status"`

	// Boss-specific tactical state
	BossPhaseTurn       int    `json:"bossPhaseTurn,omitempty"`
	BossRageState       string `json:"bossRageState,omitempty"` // "" | "idle" | "charging" | "interrupted"
	BossRageDamageTaken int    `json:"bossRageDamageTaken,omitempty"`
	BossSweepSide       int    `json:"bossSweepSide,omitempty"` // -1 left | 1 right

	// Match telemetry for scoring & leaderboard
	DamageDealt      int `json:"damageDealt"`
	Kills            int `json:"kills"`
	PitKOs           int `json:"pitKos"`
	BestHit          int `json:"bestHit"`
	BossKilled       bool `json:"bossKilled"`
	CurrentELO       int `json:"-"`
	EliminationOrder int `json:"-"`

	// Collision AABB relative to foot (X, Y)
	HitboxHalfW int `json:"-"`
	HitboxH     int `json:"-"`
}

// TrajectoryPoint is one 0.04s ballistic waypoint inside ShotReplay.
type TrajectoryPoint struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	T float64 `json:"t"`
}

// HitResult describes the effect of a single projectile explosion on one actor.
type HitResult struct {
	TargetID string `json:"targetId"`
	Damage   int    `json:"damage"`
	IsCrit   bool   `json:"isCrit"`
	Thawed   bool   `json:"thawed,omitempty"`
	Froze    bool   `json:"froze,omitempty"`
	Burned   bool   `json:"burned,omitempty"`
	Sealed   bool   `json:"sealed,omitempty"`
	Killed   bool   `json:"killed,omitempty"`
	AbyssKO  bool   `json:"abyssKo,omitempty"`
	NewHP    int    `json:"newHp"`
	NewX     int    `json:"newX"`
	NewY     int    `json:"newY"`
}

// ProjectileImpact records where a projectile terminated and every entity hit.
type ProjectileImpact struct {
	X            float64     `json:"x"`
	Y            float64     `json:"y"`
	HitType      string      `json:"hitType"` // "terrain" | "entity" | "out_of_bounds" | "wall"
	CraterRadius int         `json:"craterRadius"`
	Dug          bool        `json:"dug"`
	Hits         []HitResult `json:"hits"`
}

// ProjectileReplay represents one individual projectile path inside a ShotReplay.
type ProjectileReplay struct {
	Index      int               `json:"index"`
	DelayMs    int               `json:"delayMs"`
	BallStyle  BallStyle         `json:"ballStyle"`
	GuidedLock bool              `json:"guidedLock,omitempty"`
	Points     []TrajectoryPoint `json:"points"`
	Impact     ProjectileImpact  `json:"impact"`
}

// BossEvent describes a special PvE boss script action emitted during a boss turn.
type BossEvent struct {
	Kind      string   `json:"kind"`
	Label     string   `json:"label"`
	X         *int     `json:"x,omitempty"`
	Y         *int     `json:"y,omitempty"`
	Damage    *int     `json:"damage,omitempty"`
	TargetIDs []string `json:"targetIds,omitempty"`
}

// ShotReplay matches Section 5.3 of GUNNY_MASTER_SPEC.md verbatim.
type ShotReplay struct {
	Seq         int64              `json:"seq"`
	ShooterID   string             `json:"shooterId"`
	ShooterName string             `json:"shooterName"`
	WeaponID    WeaponID           `json:"weaponId"`
	UsedItems   []ItemID           `json:"usedItems"`
	IsPow       bool               `json:"isPow"`
	IsFly       bool               `json:"isFly"`
	IsFrost     bool               `json:"isFrost"`
	Angle       int                `json:"angle"`
	Power       int                `json:"power"`
	Facing      int                `json:"facing"`
	WindBefore  float64            `json:"windBefore"`
	Projectiles []ProjectileReplay `json:"projectiles"`
	BossEvents  []BossEvent        `json:"bossEvents,omitempty"`
}

// GameEvent is a concise bilingual match feed item.
type GameEvent struct {
	Seq       int64  `json:"seq"`
	Type      string `json:"type"`
	ActorID   string `json:"actorId,omitempty"`
	MessageVi string `json:"messageVi"`
	MessageEn string `json:"messageEn"`
}

// PlayerStanding is the authoritative post-match ranking row for one participant.
type PlayerStanding struct {
	PlayerID    string     `json:"playerId"`
	PlayerType  PlayerType `json:"playerType"`
	DisplayName string     `json:"displayName"`
	Username    string     `json:"username,omitempty"`
	AvatarURL   string     `json:"avatarUrl,omitempty"`
	AvatarSeed  string     `json:"avatarSeed,omitempty"`
	Team        int        `json:"team"`
	WeaponID    WeaponID   `json:"weaponId"`
	AvatarID    AvatarID   `json:"avatarId"`
	IsBot       bool       `json:"isBot"`
	Placement   int        `json:"placement"`
	DamageDealt int        `json:"damageDealt"`
	Kills       int        `json:"kills"`
	PitKOs      int        `json:"pitKos"`
	BestHit     int        `json:"bestHit"`
	BossKilled  bool       `json:"bossKilled"`
	Score       int        `json:"score"`
	EloDelta    int        `json:"eloDelta"`
	NewELO      int        `json:"newElo"`
}

// PlayerConfig configures a human or bot participant when creating a Gunny match.
type PlayerConfig struct {
	ID            string
	PlayerType    PlayerType
	DisplayName   string
	Username      string
	AvatarURL     string
	AvatarSeed    string
	Team          int
	IsBot         bool
	BotDifficulty BotDifficulty
	WeaponID      WeaponID
	AvatarID      AvatarID
	CurrentELO    int
}

// NewGameConfig configures a new deterministic Gunny II match.
type NewGameConfig struct {
	GameID        string
	RoomCode      string
	Mode          GameMode
	MapID         MapID
	BossID        BossID
	BotDifficulty BotDifficulty
	Seed          int64
	Players       []PlayerConfig
}

// ActionPayload represents a player's submitted turn command.
type ActionPayload struct {
	Type            ActionType `json:"type"`
	Direction       int        `json:"direction,omitempty"`
	Steps           int        `json:"steps,omitempty"`
	ItemID          ItemID     `json:"itemId,omitempty"`
	Angle           int        `json:"angle,omitempty"`
	Power           int        `json:"power,omitempty"`
	Facing          int        `json:"facing,omitempty"`
	TurnSecondsUsed int        `json:"turnSecondsUsed,omitempty"`
}

// DeterministicRNG is an Xorshift64* PRNG ensuring 100% reproducible simulations.
type DeterministicRNG struct {
	State uint64
}

func NewDeterministicRNG(seed int64) *DeterministicRNG {
	s := uint64(seed)
	if s == 0 {
		s = 0x9e3779b97f4a7c15
	}
	return &DeterministicRNG{State: s}
}

func (r *DeterministicRNG) NextUint64() uint64 {
	x := r.State
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	r.State = x
	return x * 2685821657736338717
}

func (r *DeterministicRNG) Intn(n int) int {
	if n <= 1 {
		return 0
	}
	return int(r.NextUint64() % uint64(n))
}

func (r *DeterministicRNG) Float64() float64 {
	return float64(r.NextUint64()>>11) / (1 << 53)
}

// GameState holds the complete authoritative state of one Gunny II match.
type GameState struct {
	ID              string           `json:"gameId"`
	RoomCode        string           `json:"roomCode"`
	Mode            GameMode         `json:"mode"`
	MapID           MapID            `json:"mapId"`
	BossID          BossID           `json:"bossId,omitempty"`
	BotDifficulty   BotDifficulty    `json:"botDifficulty"`
	TerrainSeed     int64            `json:"terrainSeed"`
	Phase           GamePhase        `json:"phase"`
	TurnNumber      int              `json:"turnNumber"`
	WindTenths      int              `json:"windTenths"`
	NextWindTenths  int              `json:"nextWindTenths"`
	ActiveActorID   string           `json:"activeActorId"`
	TurnMods        TurnModifiers    `json:"turnMods"`
	Actors          []ActorState     `json:"actors"`
	Craters         []CraterRecord   `json:"craters"`
	CrystalWalls    []CrystalWall    `json:"crystalWalls"`
	LastShotReplay  *ShotReplay      `json:"lastShotReplay"`
	ReplaySeq       int64            `json:"-"`
	Events          []GameEvent      `json:"events"`
	EventSeq        int64            `json:"-"`
	WinnerTeam      int              `json:"winnerTeam"`
	WinnerID        string           `json:"winnerId,omitempty"`
	EndReason       string           `json:"endReason,omitempty"`
	BossBanner      string           `json:"bossBanner,omitempty"`
	FinalStandings  []PlayerStanding `json:"standings"`
	Terrain         *TerrainMask     `json:"-"`
	RNG             *DeterministicRNG `json:"-"`
	ElimCounter     int              `json:"-"`
	MinionSeq       int              `json:"-"`
}
