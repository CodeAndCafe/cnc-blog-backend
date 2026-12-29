package gunny

// WeaponSpec defines one of the 8 canonical Gunny II weapons (Section 3.1).
type WeaponSpec struct {
	ID              WeaponID `json:"id"`
	NameVi          string   `json:"nameVi"`
	NameEn          string   `json:"nameEn"`
	MinAngle        int      `json:"minAngle"`
	MaxAngle        int      `json:"maxAngle"`
	BaseDamage      int      `json:"baseDamage"`
	BonusAttack     int      `json:"bonusAttack"`
	BonusDefence    int      `json:"bonusDefence"`
	BonusAgility    int      `json:"bonusAgility"`
	BonusLucky      int      `json:"bonusLucky"`
	Delay           int      `json:"delay"`
	CraterRadius    int      `json:"craterRadius"`
	BlastRadius     int      `json:"blastRadius"`
	Weight          float64  `json:"weight"`
	WindFactor      float64  `json:"windFactor"`
	DragFactor      float64  `json:"dragFactor"`
	Mass            float64  `json:"mass"`
	PowNameVi       string   `json:"powNameVi"`
	PowNameEn       string   `json:"powNameEn"`
	PowMultiplier   float64  `json:"powMultiplier"`
	PowCraterRadius int      `json:"powCraterRadius"`
	PowBlastRadius  int      `json:"powBlastRadius"`
	PowBallCount    int      `json:"powBallCount"`
	PowBonusCritPct float64  `json:"powBonusCritPct"`
	PowAppliesFrost bool     `json:"powAppliesFrost"`
	PowAppliesBurn  bool     `json:"powAppliesBurn"`
}

// AvatarSpec defines one of the 4 stylized chibi gunner avatars (Section 3.5).
type AvatarSpec struct {
	ID     AvatarID `json:"id"`
	NameVi string   `json:"nameVi"`
	NameEn string   `json:"nameEn"`
}

// ItemSpec defines one of the 16 battle items / spells (Section 3.2).
type ItemSpec struct {
	ID             ItemID  `json:"id"`
	Category       string  `json:"category"` // "combat" | "utility"
	NameVi         string  `json:"nameVi"`
	NameEn         string  `json:"nameEn"`
	EnergyCost     int     `json:"energyCost"`
	DelayCost      int     `json:"delayCost"`
	InitialCharges int     `json:"initialCharges"` // -1 means unlimited per match
	CooldownTurns  int     `json:"cooldownTurns"`
	AddShoots      int     `json:"addShoots"`
	ShootMinusMult float64 `json:"shootMinusMult"`
	SetBallCount   int     `json:"setBallCount"`
	DamagePlusAdd  float64 `json:"damagePlusAdd"`
	DamagePlusMult float64 `json:"damagePlusMult"`
}

var weaponCatalog = map[WeaponID]WeaponSpec{
	WeaponLugach: {
		ID: WeaponLugach, NameVi: "Lu Gạch", NameEn: "Brick Stack",
		MinAngle: 15, MaxAngle: 65, BaseDamage: 215,
		BonusAttack: 55, BonusDefence: 110, BonusAgility: 35, BonusLucky: 60,
		Delay: 145, CraterRadius: 44, BlastRadius: 66,
		Weight: 1.15, WindFactor: 1.0, DragFactor: 1.0, Mass: 1.15,
		PowNameVi: "Mưa Gạch Thiên Thạch", PowNameEn: "Meteor Brick Rain",
		PowMultiplier: 1.75, PowCraterRadius: 58, PowBlastRadius: 82, PowBallCount: 2,
	},
	WeaponSamset: {
		ID: WeaponSamset, NameVi: "Sấm Sét", NameEn: "Thunderbolt",
		MinAngle: 20, MaxAngle: 65, BaseDamage: 220,
		BonusAttack: 75, BonusDefence: 45, BonusAgility: 75, BonusLucky: 145,
		Delay: 125, CraterRadius: 30, BlastRadius: 58,
		Weight: 0.95, WindFactor: 1.05, DragFactor: 0.95, Mass: 0.95,
		PowNameVi: "Lôi Đình Cửu Thiên", PowNameEn: "Nine-Heavens Thunder",
		PowMultiplier: 1.85, PowCraterRadius: 36, PowBlastRadius: 68, PowBallCount: 3, PowBonusCritPct: 35.0,
	},
	WeaponPhao: {
		ID: WeaponPhao, NameVi: "Pháo", NameEn: "Royal Cannon",
		MinAngle: 15, MaxAngle: 55, BaseDamage: 245,
		BonusAttack: 125, BonusDefence: 65, BonusAgility: 40, BonusLucky: 55,
		Delay: 155, CraterRadius: 40, BlastRadius: 68,
		Weight: 1.2, WindFactor: 0.95, DragFactor: 1.0, Mass: 1.2,
		PowNameVi: "Đại Bác Hủy Diệt", PowNameEn: "Annihilation Cannon",
		PowMultiplier: 2.0, PowCraterRadius: 56, PowBlastRadius: 88, PowBallCount: 1, PowBonusCritPct: 10.0,
	},
	WeaponPhitieu: {
		ID: WeaponPhitieu, NameVi: "Phi Tiêu", NameEn: "Ninja Darts",
		MinAngle: 25, MaxAngle: 65, BaseDamage: 200,
		BonusAttack: 65, BonusDefence: 50, BonusAgility: 145, BonusLucky: 95,
		Delay: 105, CraterRadius: 26, BlastRadius: 52,
		Weight: 0.9, WindFactor: 1.1, DragFactor: 0.9, Mass: 0.9,
		PowNameVi: "Bão Phi Tiêu Đoạt Mệnh", PowNameEn: "Tempest Shuriken",
		PowMultiplier: 1.75, PowCraterRadius: 32, PowBlastRadius: 62, PowBallCount: 3, PowBonusCritPct: 15.0,
	},
	WeaponLuudan: {
		ID: WeaponLuudan, NameVi: "Lựu Đạn", NameEn: "Star Grenade",
		MinAngle: 20, MaxAngle: 65, BaseDamage: 225,
		BonusAttack: 85, BonusDefence: 80, BonusAgility: 80, BonusLucky: 80,
		Delay: 130, CraterRadius: 36, BlastRadius: 64,
		Weight: 1.0, WindFactor: 1.0, DragFactor: 1.0, Mass: 1.0,
		PowNameVi: "Liên Hoàn Lựu Đạn", PowNameEn: "Cluster Grenade",
		PowMultiplier: 1.85, PowCraterRadius: 46, PowBlastRadius: 76, PowBallCount: 3, PowBonusCritPct: 5.0,
	},
	WeaponTulanh: {
		ID: WeaponTulanh, NameVi: "Tủ Lạnh", NameEn: "Frost Fridge",
		MinAngle: 20, MaxAngle: 55, BaseDamage: 215,
		BonusAttack: 60, BonusDefence: 125, BonusAgility: 45, BonusLucky: 75,
		Delay: 145, CraterRadius: 38, BlastRadius: 62,
		Weight: 1.15, WindFactor: 0.95, DragFactor: 1.0, Mass: 1.15,
		PowNameVi: "Bão Tuyết Băng Hà", PowNameEn: "Glacial Blizzard",
		PowMultiplier: 1.75, PowCraterRadius: 44, PowBlastRadius: 74, PowBallCount: 1, PowAppliesFrost: true,
	},
	WeaponBoomerang: {
		ID: WeaponBoomerang, NameVi: "Boomerang", NameEn: "Wind Boomerang",
		MinAngle: 15, MaxAngle: 65, BaseDamage: 235,
		BonusAttack: 110, BonusDefence: 45, BonusAgility: 85, BonusLucky: 125,
		Delay: 120, CraterRadius: 28, BlastRadius: 56,
		Weight: 0.85, WindFactor: 1.35, DragFactor: 0.9, Mass: 0.85,
		PowNameVi: "Vòng Xoáy Thần Phong", PowNameEn: "Gale Vortex",
		PowMultiplier: 1.95, PowCraterRadius: 34, PowBlastRadius: 68, PowBallCount: 2, PowBonusCritPct: 25.0,
	},
	WeaponRonglua: {
		ID: WeaponRonglua, NameVi: "Rồng Lửa", NameEn: "Fire Dragon",
		MinAngle: 20, MaxAngle: 70, BaseDamage: 240,
		BonusAttack: 115, BonusDefence: 70, BonusAgility: 75, BonusLucky: 110,
		Delay: 135, CraterRadius: 38, BlastRadius: 66,
		Weight: 1.0, WindFactor: 1.0, DragFactor: 0.95, Mass: 1.0,
		PowNameVi: "Hỏa Long Nộ Hống", PowNameEn: "Dragon Flame Roar",
		PowMultiplier: 1.9, PowCraterRadius: 46, PowBlastRadius: 78, PowBallCount: 2, PowBonusCritPct: 15.0, PowAppliesBurn: true,
	},
}

// OrderedWeaponIDs lists all 8 canonical weapons in stable UI order.
var OrderedWeaponIDs = []WeaponID{
	WeaponLugach, WeaponSamset, WeaponPhao, WeaponPhitieu,
	WeaponLuudan, WeaponTulanh, WeaponBoomerang, WeaponRonglua,
}

var avatarCatalog = map[AvatarID]AvatarSpec{
	AvatarKnight: {ID: AvatarKnight, NameVi: "Hiệp Sĩ Gà", NameEn: "Chicken Knight"},
	AvatarMage:   {ID: AvatarMage, NameVi: "Pháp Sư Lửa", NameEn: "Fire Mage"},
	AvatarRanger: {ID: AvatarRanger, NameVi: "Xạ Thủ Gió", NameEn: "Wind Ranger"},
	AvatarCyber:  {ID: AvatarCyber, NameVi: "Chiến Binh Công Nghệ", NameEn: "Cyber Trooper"},
}

// OrderedAvatarIDs lists all 4 canonical avatars in stable order.
var OrderedAvatarIDs = []AvatarID{AvatarKnight, AvatarMage, AvatarRanger, AvatarCyber}

var itemCatalog = map[ItemID]ItemSpec{
	// Row 1: Combat Combo Props (unlimited stock per match, limited by turn Energy & Seal)
	ItemAddTwo: {
		ID: ItemAddTwo, Category: "combat", NameVi: "+2 Lượt bắn", NameEn: "+2 Shots",
		EnergyCost: 110, DelayCost: 110, InitialCharges: -1, AddShoots: 2, ShootMinusMult: 0.6, DamagePlusMult: 1.0,
	},
	ItemAddOne: {
		ID: ItemAddOne, Category: "combat", NameVi: "+1 Lượt bắn", NameEn: "+1 Shot",
		EnergyCost: 65, DelayCost: 80, InitialCharges: -1, AddShoots: 1, ShootMinusMult: 0.9, DamagePlusMult: 1.0,
	},
	ItemTriple: {
		ID: ItemTriple, Category: "combat", NameVi: "Bắn 3 tia (x3)", NameEn: "Triple Spread",
		EnergyCost: 110, DelayCost: 120, InitialCharges: -1, SetBallCount: 3, ShootMinusMult: 1.0, DamagePlusMult: 0.5,
	},
	ItemDmg50: {
		ID: ItemDmg50, Category: "combat", NameVi: "Tăng 50% sát thương", NameEn: "+50% Damage",
		EnergyCost: 85, DelayCost: 85, InitialCharges: -1, ShootMinusMult: 1.0, DamagePlusAdd: 0.50, DamagePlusMult: 1.0,
	},
	ItemDmg40: {
		ID: ItemDmg40, Category: "combat", NameVi: "Tăng 40% sát thương", NameEn: "+40% Damage",
		EnergyCost: 80, DelayCost: 75, InitialCharges: -1, ShootMinusMult: 1.0, DamagePlusAdd: 0.40, DamagePlusMult: 1.0,
	},
	ItemDmg30: {
		ID: ItemDmg30, Category: "combat", NameVi: "Tăng 30% sát thương", NameEn: "+30% Damage",
		EnergyCost: 70, DelayCost: 65, InitialCharges: -1, ShootMinusMult: 1.0, DamagePlusAdd: 0.30, DamagePlusMult: 1.0,
	},
	ItemDmg20: {
		ID: ItemDmg20, Category: "combat", NameVi: "Tăng 20% sát thương", NameEn: "+20% Damage",
		EnergyCost: 55, DelayCost: 55, InitialCharges: -1, ShootMinusMult: 1.0, DamagePlusAdd: 0.20, DamagePlusMult: 1.0,
	},
	ItemDmg10: {
		ID: ItemDmg10, Category: "combat", NameVi: "Tăng 10% sát thương", NameEn: "+10% Damage",
		EnergyCost: 50, DelayCost: 45, InitialCharges: -1, ShootMinusMult: 1.0, DamagePlusAdd: 0.10, DamagePlusMult: 1.0,
	},

	// Row 2: Tactical Utility Skills (cooldown or per-match charges)
	ItemFly: {
		ID: ItemFly, Category: "utility", NameVi: "Bay (Máy Bay Giấy)", NameEn: "Paper Airplane Fly",
		EnergyCost: 0, DelayCost: 60, InitialCharges: -1, CooldownTurns: 2, ShootMinusMult: 1.0, DamagePlusMult: 1.0,
	},
	ItemFrost: {
		ID: ItemFrost, Category: "utility", NameVi: "Đạn Băng", NameEn: "Frost Bomb",
		EnergyCost: 80, DelayCost: 90, InitialCharges: 2, ShootMinusMult: 1.0, DamagePlusMult: 1.0,
	},
	ItemHeal: {
		ID: ItemHeal, Category: "utility", NameVi: "Thiên Sứ Hồi Máu", NameEn: "Angel Heal",
		EnergyCost: 85, DelayCost: 95, InitialCharges: 2, ShootMinusMult: 1.0, DamagePlusMult: 1.0,
	},
	ItemHide: {
		ID: ItemHide, Category: "utility", NameVi: "Tàng Hình", NameEn: "Stealth",
		EnergyCost: 75, DelayCost: 70, InitialCharges: 2, ShootMinusMult: 1.0, DamagePlusMult: 1.0,
	},
	ItemGuide: {
		ID: ItemGuide, Category: "utility", NameVi: "Dẫn Đường", NameEn: "Homing Guide",
		EnergyCost: 80, DelayCost: 85, InitialCharges: 2, ShootMinusMult: 0.55, DamagePlusMult: 1.0,
	},
	ItemPierce: {
		ID: ItemPierce, Category: "utility", NameVi: "Xuyên Giáp", NameEn: "Armor Pierce",
		EnergyCost: 75, DelayCost: 80, InitialCharges: 2, ShootMinusMult: 1.0, DamagePlusMult: 1.0,
	},
	ItemNoHole: {
		ID: ItemNoHole, Category: "utility", NameVi: "Miễn Hố", NameEn: "No-Hole Shield",
		EnergyCost: 65, DelayCost: 60, InitialCharges: 2, ShootMinusMult: 1.0, DamagePlusMult: 1.0,
	},
	ItemVane: {
		ID: ItemVane, Category: "utility", NameVi: "Đổi Gió", NameEn: "Wind Vane",
		EnergyCost: 45, DelayCost: 40, InitialCharges: 2, ShootMinusMult: 1.0, DamagePlusMult: 1.0,
	},
}

func IsValidWeaponID(id WeaponID) bool {
	_, ok := weaponCatalog[id]
	return ok
}

func GetWeapon(id WeaponID) WeaponSpec {
	if w, ok := weaponCatalog[id]; ok {
		return w
	}
	return weaponCatalog[WeaponLuudan]
}

func IsValidAvatarID(id AvatarID) bool {
	_, ok := avatarCatalog[id]
	return ok
}

func GetAvatar(id AvatarID) AvatarSpec {
	if a, ok := avatarCatalog[id]; ok {
		return a
	}
	return avatarCatalog[AvatarKnight]
}

func IsValidItemID(id ItemID) bool {
	_, ok := itemCatalog[id]
	return ok
}

func GetItem(id ItemID) (ItemSpec, bool) {
	spec, ok := itemCatalog[id]
	return spec, ok
}

// InitialItemCharges allocates a fresh per-match utility charge map for a player.
func InitialItemCharges() map[ItemID]int {
	charges := make(map[ItemID]int, 8)
	for id, spec := range itemCatalog {
		if spec.InitialCharges > 0 {
			charges[id] = spec.InitialCharges
		}
	}
	return charges
}
