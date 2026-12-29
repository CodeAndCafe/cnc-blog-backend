package kittens

// IsValidMode checks whether m is one of the 3 official Exploding Kittens modes.
func IsValidMode(m Mode) bool {
	return m == ModeClassic || m == ModeImploding || m == ModeChaos
}

// IsValidTableTheme checks whether t is a supported Studio-HD table theme.
func IsValidTableTheme(t TableTheme) bool {
	return t == ThemeCatCafe || t == ThemeNeonLab || t == ThemeBombBunker
}

// DefaultTableThemeForMode returns the canonical Studio-HD table felt for each mode.
func DefaultTableThemeForMode(m Mode) TableTheme {
	switch m {
	case ModeImploding:
		return ThemeNeonLab
	case ModeChaos:
		return ThemeBombBunker
	default:
		return ThemeCatCafe
	}
}

// IsValidDifficulty checks whether d is easy, medium, or hard.
func IsValidDifficulty(d AIDifficulty) bool {
	return d == AIEasy || d == AIMedium || d == AIHard
}

// IsValidAvatarID checks whether a is one of the 6 cat avatars.
func IsValidAvatarID(a AvatarID) bool {
	for _, cand := range OrderedAvatarIDs {
		if cand == a {
			return true
		}
	}
	return false
}

// IsValidEmoteID checks whether e is one of the 6 allowed cosmetic emotes.
func IsValidEmoteID(e EmoteID) bool {
	switch e {
	case EmoteSweat, EmoteBoom, EmoteNope, EmoteEvil, EmoteCat, EmoteGG:
		return true
	default:
		return false
	}
}

// IsValidCardCode checks whether code is a known playable or catalog card code.
func IsValidCardCode(code CardCode) bool {
	_, ok := cardCatalog[code]
	return ok
}

// NormalizeTurnTimeoutSec clamps turn timeout to allowed presets (15, 20, or 30).
func NormalizeTurnTimeoutSec(sec int) int {
	switch sec {
	case 15, 20, 30:
		return sec
	default:
		return DefaultTurnTimeout
	}
}

// NormalizeNopeWindowMs clamps the Nope window duration safely.
func NormalizeNopeWindowMs(ms int) int {
	if ms <= 0 {
		return DefaultNopeWindowMs
	}
	if ms < 500 {
		return 500
	}
	if ms > 10000 {
		return 10000
	}
	return ms
}

// IsHazardCard reports whether code is an Exploding or Imploding Kitten.
func IsHazardCard(code CardCode) bool {
	return code == CodeExplodingKitten || code == CodeImplodingKitten
}

// IsCatCard reports whether code belongs to the Cat combo family (including Feral Cat wildcard).
func IsCatCard(code CardCode) bool {
	return CategoryForCode(code) == CategoryCat
}

// IsSinglePlayableAction reports whether a card can be played directly as a single action card.
func IsSinglePlayableAction(code CardCode) bool {
	return CategoryForCode(code) == CategoryAction
}

// RequiresTarget reports whether a single action card needs an alive opponent targetPlayerId.
func RequiresTarget(code CardCode) bool {
	switch code {
	case CodeFavor, CodeTargetedAttack, CodeCurseCatButt:
		return true
	default:
		return false
	}
}
