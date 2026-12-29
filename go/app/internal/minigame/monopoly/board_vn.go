package monopoly

// VietnamBoard defines the exact 40-tile Vietnamese Monopoly board (00..39)
// using integer K currency (1 classic unit = 10K).
var VietnamBoard = [BoardSize]BoardTileSpec{
	{ID: 0, Name: "Bắt Đầu", Type: TileTypeGo},
	{
		ID: 1, Name: "Chợ Nổi Cái Răng", Type: TileTypeProperty, Group: ColorBrown,
		Price: 600, HouseCost: 500, MortgageValue: 300,
		Rents: [6]int{20, 100, 300, 900, 1600, 2500}, Region: "south",
	},
	{ID: 2, Name: "Khí Vận", Type: TileTypeCommunityChest},
	{
		ID: 3, Name: "Đất Mũi Cà Mau", Type: TileTypeProperty, Group: ColorBrown,
		Price: 600, HouseCost: 500, MortgageValue: 300,
		Rents: [6]int{40, 200, 600, 1800, 3200, 4500}, Region: "south",
	},
	{ID: 4, Name: "Thuế Thu Nhập", Type: TileTypeTax, TaxAmount: 2000},
	{
		ID: 5, Name: "Ga Hà Nội", Type: TileTypeRailroad, Group: ColorRailroad,
		Price: 2000, MortgageValue: 1000, Region: "north",
	},
	{
		ID: 6, Name: "Buôn Ma Thuột", Type: TileTypeProperty, Group: ColorLightBlue,
		Price: 1000, HouseCost: 500, MortgageValue: 500,
		Rents: [6]int{60, 300, 900, 2700, 4000, 5500}, Region: "central",
	},
	{ID: 7, Name: "Cơ Hội", Type: TileTypeChance},
	{
		ID: 8, Name: "Đồi Chè Cầu Đất", Type: TileTypeProperty, Group: ColorLightBlue,
		Price: 1000, HouseCost: 500, MortgageValue: 500,
		Rents: [6]int{60, 300, 900, 2700, 4000, 5500}, Region: "central",
	},
	{
		ID: 9, Name: "Hồ Xuân Hương", Type: TileTypeProperty, Group: ColorLightBlue,
		Price: 1200, HouseCost: 500, MortgageValue: 600,
		Rents: [6]int{80, 400, 1000, 3000, 4500, 6000}, Region: "central",
	},
	{ID: 10, Name: "Nhà Tù / Thăm Tù", Type: TileTypeJail},
	{
		ID: 11, Name: "Cố Đô Huế", Type: TileTypeProperty, Group: ColorPink,
		Price: 1400, HouseCost: 1000, MortgageValue: 700,
		Rents: [6]int{100, 500, 1500, 4500, 6250, 7500}, Region: "central",
	},
	{
		ID: 12, Name: "Công Ty Điện Lực", Type: TileTypeUtility, Group: ColorUtility,
		Price: 1500, MortgageValue: 750, Region: "north",
	},
	{
		ID: 13, Name: "Phố Cổ Hội An", Type: TileTypeProperty, Group: ColorPink,
		Price: 1400, HouseCost: 1000, MortgageValue: 700,
		Rents: [6]int{100, 500, 1500, 4500, 6250, 7500}, Region: "central",
	},
	{
		ID: 14, Name: "Bà Nà Hills", Type: TileTypeProperty, Group: ColorPink,
		Price: 1600, HouseCost: 1000, MortgageValue: 800,
		Rents: [6]int{120, 600, 1800, 5000, 7000, 9000}, Region: "central",
	},
	{
		ID: 15, Name: "Ga Huế", Type: TileTypeRailroad, Group: ColorRailroad,
		Price: 2000, MortgageValue: 1000, Region: "central",
	},
	{
		ID: 16, Name: "Biển Mỹ Khê", Type: TileTypeProperty, Group: ColorOrange,
		Price: 1800, HouseCost: 1000, MortgageValue: 900,
		Rents: [6]int{140, 700, 2000, 5500, 7500, 9500}, Region: "central",
	},
	{ID: 17, Name: "Khí Vận", Type: TileTypeCommunityChest},
	{
		ID: 18, Name: "Vịnh Nha Trang", Type: TileTypeProperty, Group: ColorOrange,
		Price: 1800, HouseCost: 1000, MortgageValue: 900,
		Rents: [6]int{140, 700, 2000, 5500, 7500, 9500}, Region: "central",
	},
	{
		ID: 19, Name: "Đảo Ngọc Phú Quốc", Type: TileTypeProperty, Group: ColorOrange,
		Price: 2000, HouseCost: 1000, MortgageValue: 1000,
		Rents: [6]int{160, 800, 2200, 6000, 8000, 10000}, Region: "south",
	},
	{ID: 20, Name: "Đỗ Xe Miễn Phí", Type: TileTypeFreeParking},
	{
		ID: 21, Name: "Sa Pa - Fansipan", Type: TileTypeProperty, Group: ColorRed,
		Price: 2200, HouseCost: 1500, MortgageValue: 1100,
		Rents: [6]int{180, 900, 2500, 7000, 8750, 10500}, Region: "north",
	},
	{ID: 22, Name: "Cơ Hội", Type: TileTypeChance},
	{
		ID: 23, Name: "Cảng Hải Phòng", Type: TileTypeProperty, Group: ColorRed,
		Price: 2200, HouseCost: 1500, MortgageValue: 1100,
		Rents: [6]int{180, 900, 2500, 7000, 8750, 10500}, Region: "north",
	},
	{
		ID: 24, Name: "Vịnh Hạ Long", Type: TileTypeProperty, Group: ColorRed,
		Price: 2400, HouseCost: 1500, MortgageValue: 1200,
		Rents: [6]int{200, 1000, 3000, 7500, 9250, 11000}, Region: "north",
	},
	{
		ID: 25, Name: "Ga Đà Nẵng", Type: TileTypeRailroad, Group: ColorRailroad,
		Price: 2000, MortgageValue: 1000, Region: "central",
	},
	{
		ID: 26, Name: "Phố Cổ Hà Nội", Type: TileTypeProperty, Group: ColorYellow,
		Price: 2600, HouseCost: 1500, MortgageValue: 1300,
		Rents: [6]int{220, 1100, 3300, 8000, 9750, 11500}, Region: "north",
	},
	{
		ID: 27, Name: "Hồ Tây", Type: TileTypeProperty, Group: ColorYellow,
		Price: 2600, HouseCost: 1500, MortgageValue: 1300,
		Rents: [6]int{220, 1100, 3300, 8000, 9750, 11500}, Region: "north",
	},
	{
		ID: 28, Name: "Công Ty Cấp Nước", Type: TileTypeUtility, Group: ColorUtility,
		Price: 1500, MortgageValue: 750, Region: "south",
	},
	{
		ID: 29, Name: "Hồ Hoàn Kiếm", Type: TileTypeProperty, Group: ColorYellow,
		Price: 2800, HouseCost: 1500, MortgageValue: 1400,
		Rents: [6]int{240, 1200, 3600, 8500, 10250, 12000}, Region: "north",
	},
	{ID: 30, Name: "Vào Tù", Type: TileTypeGoToJail},
	{
		ID: 31, Name: "Chợ Bến Thành", Type: TileTypeProperty, Group: ColorGreen,
		Price: 3000, HouseCost: 2000, MortgageValue: 1500,
		Rents: [6]int{260, 1300, 3900, 9000, 11000, 12750}, Region: "south",
	},
	{
		ID: 32, Name: "Phố Đi Bộ Nguyễn Huệ", Type: TileTypeProperty, Group: ColorGreen,
		Price: 3000, HouseCost: 2000, MortgageValue: 1500,
		Rents: [6]int{260, 1300, 3900, 9000, 11000, 12750}, Region: "south",
	},
	{ID: 33, Name: "Khí Vận", Type: TileTypeCommunityChest},
	{
		ID: 34, Name: "Đường Đồng Khởi", Type: TileTypeProperty, Group: ColorGreen,
		Price: 3200, HouseCost: 2000, MortgageValue: 1600,
		Rents: [6]int{280, 1500, 4500, 10000, 12000, 14000}, Region: "south",
	},
	{
		ID: 35, Name: "Ga Sài Gòn", Type: TileTypeRailroad, Group: ColorRailroad,
		Price: 2000, MortgageValue: 1000, Region: "south",
	},
	{ID: 36, Name: "Cơ Hội", Type: TileTypeChance},
	{
		ID: 37, Name: "Quảng Trường Ba Đình", Type: TileTypeProperty, Group: ColorDarkBlue,
		Price: 3500, HouseCost: 2000, MortgageValue: 1750,
		Rents: [6]int{350, 1750, 5000, 11000, 13000, 15000}, Region: "north",
	},
	{ID: 38, Name: "Thuế Đặc Biệt", Type: TileTypeTax, TaxAmount: 1000},
	{
		ID: 39, Name: "Landmark 81", Type: TileTypeProperty, Group: ColorDarkBlue,
		Price: 4000, HouseCost: 2000, MortgageValue: 2000,
		Rents: [6]int{500, 2000, 6000, 14000, 17000, 20000}, Region: "south",
	},
}

// ColorGroupTiles maps each street, railroad, and utility group to its ordered tile IDs.
var ColorGroupTiles = map[ColorGroup][]int{
	ColorBrown:     {1, 3},
	ColorLightBlue: {6, 8, 9},
	ColorPink:      {11, 13, 14},
	ColorOrange:    {16, 18, 19},
	ColorRed:       {21, 23, 24},
	ColorYellow:    {26, 27, 29},
	ColorGreen:     {31, 32, 34},
	ColorDarkBlue:  {37, 39},
	ColorRailroad:  {5, 15, 25, 35},
	ColorUtility:   {12, 28},
}

// StreetColorGroups lists the 8 buildable color sets in board order.
var StreetColorGroups = []ColorGroup{
	ColorBrown,
	ColorLightBlue,
	ColorPink,
	ColorOrange,
	ColorRed,
	ColorYellow,
	ColorGreen,
	ColorDarkBlue,
}

// CollectibleTokens lists the 6 Vietnamese game pieces.
var CollectibleTokens = []TokenSpec{
	{ID: TokenNonLa, NameVi: "Nón Lá", NameEn: "Conical Hat", AccentColor: "#D97706", ImagePath: "/minigames/monopoly/token-nonla.webp"},
	{ID: TokenXichLo, NameVi: "Xích Lô", NameEn: "Cyclo", AccentColor: "#DC2626", ImagePath: "/minigames/monopoly/token-xichlo.webp"},
	{ID: TokenDragon, NameVi: "Rồng Thăng Long", NameEn: "Thang Long Dragon", AccentColor: "#CA8A04", ImagePath: "/minigames/monopoly/token-dragon.webp"},
	{ID: TokenCoffee, NameVi: "Phin Cà Phê", NameEn: "Coffee Phin", AccentColor: "#78350F", ImagePath: "/minigames/monopoly/token-coffee.webp"},
	{ID: TokenLotus, NameVi: "Hoa Sen", NameEn: "Golden Lotus", AccentColor: "#DB2777", ImagePath: "/minigames/monopoly/token-lotus.webp"},
	{ID: TokenVespa, NameVi: "Xe Máy Cổ", NameEn: "Vintage Scooter", AccentColor: "#0D9488", ImagePath: "/minigames/monopoly/token-vespa.webp"},
}

// IsValidTokenID reports whether tok is one of the 6 collectible token IDs.
func IsValidTokenID(tok TokenID) bool {
	for _, spec := range CollectibleTokens {
		if spec.ID == tok {
			return true
		}
	}
	return false
}

// DefaultTokenForSeat selects a distinct collectible token for seatIndex.
func DefaultTokenForSeat(seatIndex int) TokenID {
	if seatIndex < 0 {
		seatIndex = 0
	}
	return CollectibleTokens[seatIndex%len(CollectibleTokens)].ID
}

// GetTile returns the static board specification for tileID.
func GetTile(tileID int) (BoardTileSpec, bool) {
	if tileID < 0 || tileID >= BoardSize {
		return BoardTileSpec{}, false
	}
	return VietnamBoard[tileID], true
}

// IsPurchasableTile reports whether tileID can be owned by a player.
func IsPurchasableTile(tileID int) bool {
	tile, ok := GetTile(tileID)
	if !ok {
		return false
	}
	return tile.Type == TileTypeProperty || tile.Type == TileTypeRailroad || tile.Type == TileTypeUtility
}

// GetColorGroupTiles returns the tile IDs belonging to group.
func GetColorGroupTiles(group ColorGroup) []int {
	return ColorGroupTiles[group]
}

// NearestRailroad returns the next Railroad tile moving clockwise from pos,
// and reports whether advancing to it passes GO.
func NearestRailroad(pos int) (tileID int, passesGo bool) {
	railroads := ColorGroupTiles[ColorRailroad]
	for _, rr := range railroads {
		if rr > pos {
			return rr, false
		}
	}
	return railroads[0], true
}

// NearestUtility returns the next Utility tile moving clockwise from pos,
// and reports whether advancing to it passes GO.
func NearestUtility(pos int) (tileID int, passesGo bool) {
	utilities := ColorGroupTiles[ColorUtility]
	for _, ut := range utilities {
		if ut > pos {
			return ut, false
		}
	}
	return utilities[0], true
}
