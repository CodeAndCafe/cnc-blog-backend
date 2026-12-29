package kittens

import "fmt"

type cardSpec struct {
	Code     CardCode
	Category CardCategory
	NameVI   string
}

var cardCatalog = map[CardCode]cardSpec{
	CodeExplodingKitten: {Code: CodeExplodingKitten, Category: CategoryHazard, NameVI: "Mèo Nổ"},
	CodeImplodingKitten: {Code: CodeImplodingKitten, Category: CategoryHazard, NameVI: "Mèo Tự Hủy"},
	CodeDefuse:          {Code: CodeDefuse, Category: CategoryDefense, NameVI: "Gỡ Bom"},
	CodeNope:            {Code: CodeNope, Category: CategoryInterrupt, NameVI: "Không Đâu (NOPE)"},
	CodeAttack:          {Code: CodeAttack, Category: CategoryAction, NameVI: "Tấn Công x2"},
	CodeTargetedAttack:  {Code: CodeTargetedAttack, Category: CategoryAction, NameVI: "Tấn Công Chỉ Định"},
	CodeSkip:            {Code: CodeSkip, Category: CategoryAction, NameVI: "Bỏ Lượt"},
	CodeSuperSkip:       {Code: CodeSuperSkip, Category: CategoryAction, NameVI: "Siêu Bỏ Lượt"},
	CodeReverse:         {Code: CodeReverse, Category: CategoryAction, NameVI: "Đảo Chiều"},
	CodeFavor:           {Code: CodeFavor, Category: CategoryAction, NameVI: "Xin Xỏ"},
	CodeShuffle:         {Code: CodeShuffle, Category: CategoryAction, NameVI: "Xào Bài"},
	CodeSeeFuture:       {Code: CodeSeeFuture, Category: CategoryAction, NameVI: "Nhìn Tương Lai"},
	CodeAlterFuture:     {Code: CodeAlterFuture, Category: CategoryAction, NameVI: "Đổi Tương Lai"},
	CodeDrawBottom:      {Code: CodeDrawBottom, Category: CategoryAction, NameVI: "Rút Đáy"},
	CodeSwapTopBottom:   {Code: CodeSwapTopBottom, Category: CategoryAction, NameVI: "Tráo Đỉnh & Đáy"},
	CodeBury:            {Code: CodeBury, Category: CategoryAction, NameVI: "Chôn Bài"},
	CodeCatomicBomb:     {Code: CodeCatomicBomb, Category: CategoryAction, NameVI: "Bom Nguyên Tử Mèo"},
	CodeCurseCatButt:    {Code: CodeCurseCatButt, Category: CategoryAction, NameVI: "Lời Nguyền Mù Bài"},
	CodeStreakingKitten: {Code: CodeStreakingKitten, Category: CategoryPassive, NameVI: "Mèo Trần Truồng"},
	CodeFeralCat:        {Code: CodeFeralCat, Category: CategoryCat, NameVI: "Mèo Hoang Đa Năng"},
	CodeTacocat:         {Code: CodeTacocat, Category: CategoryCat, NameVI: "Mèo Taco"},
	CodeCatermelon:      {Code: CodeCatermelon, Category: CategoryCat, NameVI: "Mèo Dưa Hấu"},
	CodeHairyPotato:     {Code: CodeHairyPotato, Category: CategoryCat, NameVI: "Mèo Khoai Tây"},
	CodeBeardCat:        {Code: CodeBeardCat, Category: CategoryCat, NameVI: "Mèo Râu Rậm"},
	CodeRainbowRalph:    {Code: CodeRainbowRalph, Category: CategoryCat, NameVI: "Mèo Cầu Vồng"},
}

// CardNameVI returns the human-readable Vietnamese name for any card code.
func CardNameVI(code CardCode) string {
	if spec, ok := cardCatalog[code]; ok {
		return spec.NameVI
	}
	return string(code)
}

// CategoryForCode returns the CardCategory for a given CardCode.
func CategoryForCode(code CardCode) CardCategory {
	if spec, ok := cardCatalog[code]; ok {
		return spec.Category
	}
	return CategoryAction
}

// MakeCard constructs a deterministic Card instance for copyIndex (1-indexed).
func MakeCard(code CardCode, copyIndex int) Card {
	return Card{
		ID:       fmt.Sprintf("%s_%d", code, copyIndex),
		Code:     code,
		Category: CategoryForCode(code),
	}
}

type deckEntry struct {
	code  CardCode
	count int
}

// BuildSafeBaseDeck returns the non-hazard, non-defuse deck for the chosen mode.
// Classic = 46 cards, Imploding = 65 cards, Chaos = 78 cards.
func BuildSafeBaseDeck(mode Mode) []Card {
	entries := []deckEntry{
		{CodeNope, 5},
		{CodeAttack, 4},
		{CodeSkip, 4},
		{CodeFavor, 4},
		{CodeShuffle, 4},
		{CodeSeeFuture, 5},
		{CodeTacocat, 4},
		{CodeCatermelon, 4},
		{CodeHairyPotato, 4},
		{CodeBeardCat, 4},
		{CodeRainbowRalph, 4},
	}

	if mode == ModeImploding || mode == ModeChaos {
		entries = append(entries,
			deckEntry{CodeTargetedAttack, 3},
			deckEntry{CodeReverse, 4},
			deckEntry{CodeAlterFuture, 4},
			deckEntry{CodeDrawBottom, 4},
			deckEntry{CodeFeralCat, 4},
		)
	}

	if mode == ModeChaos {
		// Chaos adds +1 Nope (total 6) plus Streaking & Chaos Pro action/passive cards.
		entries[0].count = 6
		entries = append(entries,
			deckEntry{CodeSuperSkip, 2},
			deckEntry{CodeSwapTopBottom, 3},
			deckEntry{CodeBury, 3},
			deckEntry{CodeCatomicBomb, 1},
			deckEntry{CodeCurseCatButt, 2},
			deckEntry{CodeStreakingKitten, 1},
		)
	}

	cards := make([]Card, 0, 80)
	for _, e := range entries {
		for i := 1; i <= e.count; i++ {
			cards = append(cards, MakeCard(e.code, i))
		}
	}
	return cards
}

// TotalDefuseCount returns the exact number of Defuse cards in the match (4 for 2P, 6 for 3P..5P).
func TotalDefuseCount(numPlayers int) int {
	if numPlayers <= 2 {
		return 4
	}
	extra := 6 - numPlayers
	if extra < 1 {
		extra = 1
	}
	return numPlayers + extra
}

// BuildHazardCards returns the exact Exploding Kitten and Imploding Kitten cards for mode + player count.
func BuildHazardCards(mode Mode, numPlayers int) []Card {
	hazards := make([]Card, 0, numPlayers+1)
	switch mode {
	case ModeImploding:
		ekCount := numPlayers - 2
		if ekCount < 1 {
			ekCount = 1
		}
		for i := 1; i <= ekCount; i++ {
			hazards = append(hazards, MakeCard(CodeExplodingKitten, i))
		}
		ik := MakeCard(CodeImplodingKitten, 1)
		ik.FaceUp = false
		hazards = append(hazards, ik)
	case ModeChaos:
		for i := 1; i <= numPlayers; i++ {
			hazards = append(hazards, MakeCard(CodeExplodingKitten, i))
		}
		ik := MakeCard(CodeImplodingKitten, 1)
		ik.FaceUp = false
		hazards = append(hazards, ik)
	default:
		ekCount := numPlayers - 1
		if ekCount < 1 {
			ekCount = 1
		}
		for i := 1; i <= ekCount; i++ {
			hazards = append(hazards, MakeCard(CodeExplodingKitten, i))
		}
	}
	return hazards
}

// ExpectedDeckSize returns the exact conserved card count for a given mode and player count.
func ExpectedDeckSize(mode Mode, numPlayers int) int {
	return len(BuildSafeBaseDeck(mode)) + TotalDefuseCount(numPlayers) + len(BuildHazardCards(mode, numPlayers))
}

// ShuffleCards performs an unbiased Fisher-Yates shuffle using rng.
func ShuffleCards(rng *RNG, cards []Card) {
	for i := len(cards) - 1; i > 0; i-- {
		j := rng.Intn(i + 1)
		cards[i], cards[j] = cards[j], cards[i]
	}
}
