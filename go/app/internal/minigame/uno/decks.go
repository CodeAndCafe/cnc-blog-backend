package uno

import (
	"fmt"
	"strings"
)

// IsValidMode checks whether mode is one of the 3 official presets.
func IsValidMode(m Mode) bool {
	return m == ModeClassic || m == ModeParty || m == ModeNoMercy
}

// IsValidPlayableColor checks whether c is one of R, Y, G, B.
func IsValidPlayableColor(c Color) bool {
	return c == ColorRed || c == ColorYellow || c == ColorGreen || c == ColorBlue
}

// IsValidAvatarID checks whether id is one of the 6 Studio-HD chibi avatars.
func IsValidAvatarID(id AvatarID) bool {
	for _, a := range OrderedAvatarIDs {
		if a == id {
			return true
		}
	}
	return false
}

// IsValidTableTheme checks whether theme is one of the 4 table felts.
func IsValidTableTheme(t TableTheme) bool {
	return t == ThemeEmerald || t == ThemeArcade || t == ThemeObsidian || t == ThemeRoyal
}

// IsValidEmoteID checks whether emote is a supported quick reaction.
func IsValidEmoteID(e EmoteID) bool {
	switch e {
	case EmoteNice, EmoteGG, EmoteSweat, EmoteBoom, EmoteUno, EmoteLaugh:
		return true
	default:
		return false
	}
}

// IsValidDifficulty checks whether diff is easy, medium, or hard.
func IsValidDifficulty(d AIDifficulty) bool {
	return d == AIEasy || d == AIMedium || d == AIHard
}

// DefaultTableThemeForMode returns the canonical table felt for each mode.
func DefaultTableThemeForMode(m Mode) TableTheme {
	switch m {
	case ModeParty:
		return ThemeArcade
	case ModeNoMercy:
		return ThemeObsidian
	default:
		return ThemeEmerald
	}
}

// DefaultRulesForMode returns the exact preset rules from UNO_MASTER_SPEC.md.
func DefaultRulesForMode(m Mode) RulesConfig {
	switch m {
	case ModeParty:
		return RulesConfig{
			Mode:              ModeParty,
			StackDraw2:        true,
			StackDraw4:        true,
			CrossTierStacking: false,
			SevenZeroSwap:     true,
			JumpIn:            true,
			DrawUntilPlayable: false,
			Wild4Challenge:    true,
			ForcePlay:         false,
			MercyLimit:        0,
			TargetScore:       0,
			TurnTimeoutSec:    20,
		}
	case ModeNoMercy:
		return RulesConfig{
			Mode:              ModeNoMercy,
			StackDraw2:        true,
			StackDraw4:        true,
			CrossTierStacking: true,
			SevenZeroSwap:     true,
			JumpIn:            false,
			DrawUntilPlayable: true,
			Wild4Challenge:    false,
			ForcePlay:         true,
			MercyLimit:        DefaultMercyLimit,
			TargetScore:       0,
			TurnTimeoutSec:    20,
		}
	default:
		return RulesConfig{
			Mode:              ModeClassic,
			StackDraw2:        false,
			StackDraw4:        false,
			CrossTierStacking: false,
			SevenZeroSwap:     false,
			JumpIn:            false,
			DrawUntilPlayable: false,
			Wild4Challenge:    true,
			ForcePlay:         false,
			MercyLimit:        0,
			TargetScore:       0,
			TurnTimeoutSec:    20,
		}
	}
}

// NormalizeTargetScore clamps targetScore to allowed values: 0, 200, or 500.
func NormalizeTargetScore(v int) int {
	switch v {
	case 200, 500:
		return v
	default:
		return 0
	}
}

// NormalizeTurnTimeoutSec clamps turnTimeoutSec to allowed values: 15, 20, or 30.
func NormalizeTurnTimeoutSec(v int) int {
	switch v {
	case 15, 20, 30:
		return v
	default:
		return 20
	}
}

// NormalizeRules enforces mode invariants while preserving valid user-configurable options.
func NormalizeRules(cfg RulesConfig) RulesConfig {
	mode := Mode(strings.ToLower(strings.TrimSpace(string(cfg.Mode))))
	if !IsValidMode(mode) {
		mode = ModeClassic
	}
	target := NormalizeTargetScore(cfg.TargetScore)
	timeout := NormalizeTurnTimeoutSec(cfg.TurnTimeoutSec)

	switch mode {
	case ModeClassic:
		out := DefaultRulesForMode(ModeClassic)
		out.TargetScore = target
		out.TurnTimeoutSec = timeout
		return out
	case ModeNoMercy:
		out := DefaultRulesForMode(ModeNoMercy)
		out.TargetScore = target
		out.TurnTimeoutSec = timeout
		return out
	default:
		// Party mode allows all 7 configurable house-rule toggles cleanly.
		mercy := 0
		if cfg.MercyLimit >= 25 {
			mercy = DefaultMercyLimit
		}
		return RulesConfig{
			Mode:              ModeParty,
			StackDraw2:        cfg.StackDraw2,
			StackDraw4:        cfg.StackDraw4,
			CrossTierStacking: cfg.CrossTierStacking,
			SevenZeroSwap:     cfg.SevenZeroSwap,
			JumpIn:            cfg.JumpIn,
			DrawUntilPlayable: cfg.DrawUntilPlayable,
			Wild4Challenge:    cfg.Wild4Challenge,
			ForcePlay:         cfg.ForcePlay,
			MercyLimit:        mercy,
			TargetScore:       target,
			TurnTimeoutSec:    timeout,
		}
	}
}

// DeckSize returns the exact conserved card count for mode (108 or 168).
func DeckSize(m Mode) int {
	if m == ModeNoMercy {
		return 168
	}
	return 108
}

// CardPoints returns the official scoring value of a card code.
func CardPoints(code CardCode) int {
	switch code {
	case Code0:
		return 0
	case Code1:
		return 1
	case Code2:
		return 2
	case Code3:
		return 3
	case Code4:
		return 4
	case Code5:
		return 5
	case Code6:
		return 6
	case Code7:
		return 7
	case Code8:
		return 8
	case Code9:
		return 9
	case CodeSkip, CodeRev, CodeD2:
		return 20
	case CodeSkipEveryone, CodeDiscardAll:
		return 30
	case CodeWild, CodeWD4, CodeWRD4:
		return 50
	case CodeWD6:
		return 60
	case CodeWD10:
		return 100
	default:
		return 0
	}
}

// CardDrawPenalty returns the draw penalty count of a card code.
func CardDrawPenalty(code CardCode) int {
	switch code {
	case CodeD2:
		return 2
	case CodeWD4, CodeWRD4:
		return 4
	case CodeWD6:
		return 6
	case CodeWD10:
		return 10
	default:
		return 0
	}
}

func makeCard(color Color, code CardCode, copyIdx int) Card {
	return Card{
		ID:          fmt.Sprintf("%s_%s_%d", color, code, copyIdx),
		Color:       color,
		Code:        code,
		DrawPenalty: CardDrawPenalty(code),
		Points:      CardPoints(code),
	}
}

// BuildDeck constructs the exact deterministic UNO deck for mode:
// - classic & party: 108 cards
// - no_mercy: 168 cards
func BuildDeck(m Mode) []Card {
	if m == ModeNoMercy {
		return buildDeck168()
	}
	return buildDeck108()
}

func buildDeck108() []Card {
	deck := make([]Card, 0, 108)
	numbers1to9 := []CardCode{Code1, Code2, Code3, Code4, Code5, Code6, Code7, Code8, Code9}
	coloredActions := []CardCode{CodeSkip, CodeRev, CodeD2}

	for _, col := range PlayableColors {
		deck = append(deck, makeCard(col, Code0, 1))
		for _, code := range numbers1to9 {
			deck = append(deck, makeCard(col, code, 1), makeCard(col, code, 2))
		}
		for _, code := range coloredActions {
			deck = append(deck, makeCard(col, code, 1), makeCard(col, code, 2))
		}
	}
	for i := 1; i <= 4; i++ {
		deck = append(deck, makeCard(ColorWild, CodeWild, i))
	}
	for i := 1; i <= 4; i++ {
		deck = append(deck, makeCard(ColorWild, CodeWD4, i))
	}
	return deck
}

func buildDeck168() []Card {
	deck := make([]Card, 0, 168)
	numbers1to9 := []CardCode{Code1, Code2, Code3, Code4, Code5, Code6, Code7, Code8, Code9}

	for _, col := range PlayableColors {
		// 2x 0
		deck = append(deck, makeCard(col, Code0, 1), makeCard(col, Code0, 2))
		// 2x 1..9
		for _, code := range numbers1to9 {
			deck = append(deck, makeCard(col, code, 1), makeCard(col, code, 2))
		}
		// 3x SKIP, 3x REV, 4x D2, 3x SKIPEVERYONE, 3x DISCARDALL
		for i := 1; i <= 3; i++ {
			deck = append(deck, makeCard(col, CodeSkip, i))
		}
		for i := 1; i <= 3; i++ {
			deck = append(deck, makeCard(col, CodeRev, i))
		}
		for i := 1; i <= 4; i++ {
			deck = append(deck, makeCard(col, CodeD2, i))
		}
		for i := 1; i <= 3; i++ {
			deck = append(deck, makeCard(col, CodeSkipEveryone, i))
		}
		for i := 1; i <= 3; i++ {
			deck = append(deck, makeCard(col, CodeDiscardAll, i))
		}
	}
	// Wilds: 4x WILD, 8x WRD4, 8x WD6, 4x WD10 = 24
	for i := 1; i <= 4; i++ {
		deck = append(deck, makeCard(ColorWild, CodeWild, i))
	}
	for i := 1; i <= 8; i++ {
		deck = append(deck, makeCard(ColorWild, CodeWRD4, i))
	}
	for i := 1; i <= 8; i++ {
		deck = append(deck, makeCard(ColorWild, CodeWD6, i))
	}
	for i := 1; i <= 4; i++ {
		deck = append(deck, makeCard(ColorWild, CodeWD10, i))
	}
	return deck
}

// ShuffleCards performs an in-place Fisher-Yates shuffle using rng.
func ShuffleCards(cards []Card, rng *RNG) {
	for i := len(cards) - 1; i > 0; i-- {
		j := rng.Intn(i + 1)
		cards[i], cards[j] = cards[j], cards[i]
	}
}

func isWildDrawCard(code CardCode) bool {
	return code == CodeWD4 || code == CodeWRD4 || code == CodeWD6 || code == CodeWD10
}

// FormatColorNameVi returns a human-readable Vietnamese color name for HUD logs.
func FormatColorNameVi(c Color) string {
	switch c {
	case ColorRed:
		return "Đỏ"
	case ColorYellow:
		return "Vàng"
	case ColorGreen:
		return "Xanh Lá"
	case ColorBlue:
		return "Xanh Dương"
	default:
		return "Wild"
	}
}

// FormatCardNameVi formats a card into a clean player-facing Vietnamese label
// instead of exposing internal deck copy IDs like Y_8_2 or W_WILD_3.
func FormatCardNameVi(c Card) string {
	switch c.Code {
	case CodeWild:
		return "Wild Đổi Màu"
	case CodeWD4:
		return "Wild +4"
	case CodeWRD4:
		return "Wild Đảo Chiều +4"
	case CodeWD6:
		return "Wild +6"
	case CodeWD10:
		return "Wild +10"
	}
	col := FormatColorNameVi(c.Color)
	switch c.Code {
	case CodeSkip:
		return col + " Cấm Lượt"
	case CodeRev:
		return col + " Đảo Chiều"
	case CodeD2:
		return col + " +2"
	case CodeSkipEveryone:
		return col + " Cấm Tất Cả"
	case CodeDiscardAll:
		return col + " Bỏ Hết Màu"
	default:
		return col + " " + string(c.Code)
	}
}

