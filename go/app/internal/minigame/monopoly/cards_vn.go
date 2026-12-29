package monopoly

// ChanceCardsVN defines the complete 16-card Co Hoi (Chance) deck in Vietnamese.
var ChanceCardsVN = []MonopolyCardSpec{
	{
		ID: "CH01", Deck: DeckChance,
		Title:       "Tiến đến Bắt Đầu",
		Description: "Tiến thẳng đến ô Bắt Đầu (GO) và nhận lương 2.000K.",
		Effect:      CardEffectAdvanceToTile, Sentiment: SentimentPositive, TargetTile: 0,
	},
	{
		ID: "CH02", Deck: DeckChance,
		Title:       "Du lịch Vịnh Hạ Long",
		Description: "Tiến đến Vịnh Hạ Long (ô 24). Nếu đi qua Bắt Đầu, nhận 2.000K.",
		Effect:      CardEffectAdvanceToTile, Sentiment: SentimentNeutral, TargetTile: 24,
	},
	{
		ID: "CH03", Deck: DeckChance,
		Title:       "Thăm Cố Đô Huế",
		Description: "Tiến đến Cố Đô Huế (ô 11). Nếu đi qua Bắt Đầu, nhận 2.000K.",
		Effect:      CardEffectAdvanceToTile, Sentiment: SentimentNeutral, TargetTile: 11,
	},
	{
		ID: "CH04", Deck: DeckChance,
		Title:       "Chinh phục Landmark 81",
		Description: "Tiến đến Landmark 81 (ô 39).",
		Effect:      CardEffectAdvanceToTile, Sentiment: SentimentNeutral, TargetTile: 39,
	},
	{
		ID: "CH05", Deck: DeckChance,
		Title:       "Chuyến tàu về Ga Hà Nội",
		Description: "Tiến đến Ga Hà Nội (ô 5). Nếu đi qua Bắt Đầu, nhận 2.000K.",
		Effect:      CardEffectAdvanceToTile, Sentiment: SentimentNeutral, TargetTile: 5,
	},
	{
		ID: "CH06", Deck: DeckChance,
		Title:       "Tàu tốc hành Bắc Nam",
		Description: "Tiến đến Nhà Ga gần nhất. Nếu có chủ, trả gấp đôi tiền thuê; nếu chưa có chủ, bạn có thể mua.",
		Effect:      CardEffectAdvanceNearestRR, Sentiment: SentimentNeutral,
	},
	{
		ID: "CH07", Deck: DeckChance,
		Title:       "Vé tàu khẩn cấp",
		Description: "Tiến đến Nhà Ga gần nhất. Nếu có chủ, trả gấp đôi tiền thuê; nếu chưa có chủ, bạn có thể mua.",
		Effect:      CardEffectAdvanceNearestRR, Sentiment: SentimentNeutral,
	},
	{
		ID: "CH08", Deck: DeckChance,
		Title:       "Kiểm tra Điện Nước",
		Description: "Tiến đến Công Ty Tiện Ích gần nhất. Nếu có chủ, tung lại 2 xúc xắc và trả 100K nhân tổng số nút.",
		Effect:      CardEffectAdvanceNearestUtl, Sentiment: SentimentNeutral,
	},
	{
		ID: "CH09", Deck: DeckChance,
		Title:       "Cổ tức ngân hàng",
		Description: "Ngân hàng trả cổ tức cho bạn 500K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 500,
	},
	{
		ID: "CH10", Deck: DeckChance,
		Title:       "Thẻ Ra Tù Miễn Phí",
		Description: "Giữ thẻ này để ra tù miễn phí hoặc dùng trao đổi với người chơi khác.",
		Effect:      CardEffectGOOJF, Sentiment: SentimentPositive,
	},
	{
		ID: "CH11", Deck: DeckChance,
		Title:       "Kẹt xe giờ cao điểm",
		Description: "Lùi lại 3 ô và thực hiện hiệu ứng tại ô đó.",
		Effect:      CardEffectGoBackSpaces, Sentiment: SentimentNeutral, Amount: 3,
	},
	{
		ID: "CH12", Deck: DeckChance,
		Title:       "Vào Tù ngay lập tức",
		Description: "Đi thẳng vào Nhà Tù. Không đi qua ô Bắt Đầu, không nhận 2.000K.",
		Effect:      CardEffectGoToJail, Sentiment: SentimentNegative,
	},
	{
		ID: "CH13", Deck: DeckChance,
		Title:       "Bảo trì bất động sản",
		Description: "Sửa chữa toàn bộ bất động sản: trả 250K cho mỗi Nhà và 1.000K cho mỗi Khách sạn.",
		Effect:      CardEffectRepairs, Sentiment: SentimentNegative, PerHouse: 250, PerHotel: 1000,
	},
	{
		ID: "CH14", Deck: DeckChance,
		Title:       "Phạt vi phạm giao thông",
		Description: "Đóng tiền phạt giao thông 150K.",
		Effect:      CardEffectPayBank, Sentiment: SentimentNegative, Amount: 150,
	},
	{
		ID: "CH15", Deck: DeckChance,
		Title:       "Chủ tịch Hội đồng",
		Description: "Bạn được bầu làm Chủ tịch Hội đồng: trả mỗi người chơi khác 500K.",
		Effect:      CardEffectPayEachPlayer, Sentiment: SentimentNegative, Amount: 500,
	},
	{
		ID: "CH16", Deck: DeckChance,
		Title:       "Đầu tư đáo hạn",
		Description: "Khoản đầu tư xây dựng đáo hạn: nhận 1.500K từ Ngân hàng.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 1500,
	},
}

// CommunityChestCardsVN defines the complete 16-card Khi Van (Community Chest) deck in Vietnamese.
var CommunityChestCardsVN = []MonopolyCardSpec{
	{
		ID: "CC01", Deck: DeckCommunityChest,
		Title:       "Tiến đến Bắt Đầu",
		Description: "Tiến thẳng đến ô Bắt Đầu (GO) và nhận lương 2.000K.",
		Effect:      CardEffectAdvanceToTile, Sentiment: SentimentPositive, TargetTile: 0,
	},
	{
		ID: "CC02", Deck: DeckCommunityChest,
		Title:       "Lỗi sổ sách ngân hàng",
		Description: "Lỗi sổ sách ngân hàng có lợi cho bạn: nhận 2.000K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 2000,
	},
	{
		ID: "CC03", Deck: DeckCommunityChest,
		Title:       "Đóng viện phí",
		Description: "Thanh toán chi phí khám chữa bệnh 500K.",
		Effect:      CardEffectPayBank, Sentiment: SentimentNegative, Amount: 500,
	},
	{
		ID: "CC04", Deck: DeckCommunityChest,
		Title:       "Chốt lời cổ phiếu",
		Description: "Bán cổ phiếu sinh lời: nhận 500K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 500,
	},
	{
		ID: "CC05", Deck: DeckCommunityChest,
		Title:       "Thẻ Ra Tù Miễn Phí",
		Description: "Giữ thẻ này để ra tù miễn phí hoặc dùng trao đổi với người chơi khác.",
		Effect:      CardEffectGOOJF, Sentiment: SentimentPositive,
	},
	{
		ID: "CC06", Deck: DeckCommunityChest,
		Title:       "Vào Tù ngay lập tức",
		Description: "Đi thẳng vào Nhà Tù. Không đi qua ô Bắt Đầu, không nhận 2.000K.",
		Effect:      CardEffectGoToJail, Sentiment: SentimentNegative,
	},
	{
		ID: "CC07", Deck: DeckCommunityChest,
		Title:       "Quỹ nghỉ dưỡng đáo hạn",
		Description: "Quỹ tiết kiệm nghỉ dưỡng đến kỳ tất toán: nhận 1.000K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 1000,
	},
	{
		ID: "CC08", Deck: DeckCommunityChest,
		Title:       "Hoàn thuế thu nhập",
		Description: "Nhận tiền hoàn thuế thu nhập cá nhân 200K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 200,
	},
	{
		ID: "CC09", Deck: DeckCommunityChest,
		Title:       "Chúc mừng sinh nhật",
		Description: "Hôm nay là sinh nhật bạn! Nhận 100K từ mỗi người chơi khác.",
		Effect:      CardEffectCollectEachPlayer, Sentiment: SentimentPositive, Amount: 100,
	},
	{
		ID: "CC10", Deck: DeckCommunityChest,
		Title:       "Bảo hiểm nhân thọ đáo hạn",
		Description: "Hợp đồng bảo hiểm nhân thọ đáo hạn: nhận 1.000K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 1000,
	},
	{
		ID: "CC11", Deck: DeckCommunityChest,
		Title:       "Đóng học phí",
		Description: "Đóng học phí khóa đào tạo quản trị: trả 500K.",
		Effect:      CardEffectPayBank, Sentiment: SentimentNegative, Amount: 500,
	},
	{
		ID: "CC12", Deck: DeckCommunityChest,
		Title:       "Phí tư vấn pháp lý",
		Description: "Nhận thù lao tư vấn dự án 250K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 250,
	},
	{
		ID: "CC13", Deck: DeckCommunityChest,
		Title:       "Khám sức khỏe tổng quát",
		Description: "Thanh toán gói khám sức khỏe cao cấp 1.000K.",
		Effect:      CardEffectPayBank, Sentiment: SentimentNegative, Amount: 1000,
	},
	{
		ID: "CC14", Deck: DeckCommunityChest,
		Title:       "Chỉnh trang đô thị",
		Description: "Đóng góp chỉnh trang đường phố: trả 400K cho mỗi Nhà và 1.150K cho mỗi Khách sạn.",
		Effect:      CardEffectRepairs, Sentiment: SentimentNegative, PerHouse: 400, PerHotel: 1150,
	},
	{
		ID: "CC15", Deck: DeckCommunityChest,
		Title:       "Giải nhì cuộc thi thiết kế",
		Description: "Bạn đạt giải nhì cuộc thi kiến trúc: nhận 100K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 100,
	},
	{
		ID: "CC16", Deck: DeckCommunityChest,
		Title:       "Thừa kế gia sản",
		Description: "Bạn được thừa kế tài sản gia đình: nhận 1.000K.",
		Effect:      CardEffectCollectBank, Sentiment: SentimentPositive, Amount: 1000,
	},
}

var cardIndexByID = func() map[string]MonopolyCardSpec {
	m := make(map[string]MonopolyCardSpec, len(ChanceCardsVN)+len(CommunityChestCardsVN))
	for _, c := range ChanceCardsVN {
		m[c.ID] = c
	}
	for _, c := range CommunityChestCardsVN {
		m[c.ID] = c
	}
	return m
}()

// GetCardSpec looks up a card specification by ID (e.g. "CH10", "CC05").
func GetCardSpec(cardID string) (MonopolyCardSpec, bool) {
	c, ok := cardIndexByID[cardID]
	return c, ok
}

func (g *GameState) initShuffledDecks() {
	g.ChanceDeck = make([]string, len(ChanceCardsVN))
	for i, c := range ChanceCardsVN {
		g.ChanceDeck[i] = c.ID
	}
	g.CommunityDeck = make([]string, len(CommunityChestCardsVN))
	for i, c := range CommunityChestCardsVN {
		g.CommunityDeck[i] = c.ID
	}
	g.shuffleStringSlice(g.ChanceDeck)
	g.shuffleStringSlice(g.CommunityDeck)
}

func (g *GameState) shuffleStringSlice(items []string) {
	for i := len(items) - 1; i > 0; i-- {
		j := g.randIntN(i + 1)
		items[i], items[j] = items[j], items[i]
	}
}

// drawCard draws the top card from deck.
// Non-GOOJF cards are placed at the bottom of the deck; GOOJF cards stay out of the deck
// until returned via returnGOOJFToOriginDeck.
func (g *GameState) drawCard(deck CardDeckType) MonopolyCardSpec {
	var deckPtr *[]string
	if deck == DeckChance {
		deckPtr = &g.ChanceDeck
	} else {
		deckPtr = &g.CommunityDeck
	}
	if len(*deckPtr) == 0 {
		// Defensive fallback: should never happen because non-GOOJF cards recycle.
		if deck == DeckChance {
			return ChanceCardsVN[0]
		}
		return CommunityChestCardsVN[0]
	}
	cardID := (*deckPtr)[0]
	*deckPtr = (*deckPtr)[1:]
	spec, _ := GetCardSpec(cardID)
	if spec.Effect != CardEffectGOOJF {
		*deckPtr = append(*deckPtr, cardID)
	}
	return spec
}

// EvaluateCardSentiment returns the dynamic gameplay sentiment ("positive" | "negative" | "neutral")
// for card when drawn by playerID at their current board position.
func (g *GameState) EvaluateCardSentiment(playerID string, card MonopolyCardSpec) CardSentiment {
	p, _ := g.findPlayer(playerID)
	if p == nil {
		if card.Sentiment != "" {
			return card.Sentiment
		}
		return SentimentNeutral
	}

	var targetTile int
	isTravel := false
	switch card.Effect {
	case CardEffectAdvanceToTile:
		targetTile = card.TargetTile
		isTravel = true
	case CardEffectAdvanceNearestRR:
		targetTile, _ = NearestRailroad(p.Position)
		isTravel = true
	case CardEffectAdvanceNearestUtl:
		targetTile, _ = NearestUtility(p.Position)
		isTravel = true
	case CardEffectGoBackSpaces:
		targetTile = (p.Position - card.Amount + BoardSize) % BoardSize
		isTravel = true
	}

	if !isTravel {
		if card.Sentiment != "" {
			return card.Sentiment
		}
		return SentimentNeutral
	}

	tile, ok := GetTile(targetTile)
	if !ok {
		return SentimentNeutral
	}
	switch tile.Type {
	case TileTypeGo:
		return SentimentPositive
	case TileTypeTax, TileTypeGoToJail:
		return SentimentNegative
	case TileTypeFreeParking:
		if g.Rules.FreeParkingPot && g.FreeParkingPot > 0 {
			return SentimentPositive
		}
		return SentimentNeutral
	case TileTypeProperty, TileTypeRailroad, TileTypeUtility:
		prop := g.Properties[targetTile]
		if prop != nil && prop.OwnerID != "" && prop.OwnerID != p.ID && !prop.Mortgaged {
			if g.Rules.NoRentInJail {
				if owner, _ := g.findPlayer(prop.OwnerID); owner != nil && owner.InJail {
					return SentimentPositive
				}
			}
			return SentimentNegative
		}
		return SentimentPositive
	default:
		return SentimentNeutral
	}
}

// returnGOOJFToOriginDeck returns a GOOJF card to the exact bottom of its originating deck (CH10 -> Chance, CC05 -> Community Chest).
func (g *GameState) returnGOOJFToOriginDeck(card GOOJFCard) {
	if card.Deck == DeckChance {
		for _, id := range g.ChanceDeck {
			if id == card.CardID {
				return
			}
		}
		g.ChanceDeck = append(g.ChanceDeck, card.CardID)
		return
	}
	for _, id := range g.CommunityDeck {
		if id == card.CardID {
			return
		}
	}
	g.CommunityDeck = append(g.CommunityDeck, card.CardID)
}
