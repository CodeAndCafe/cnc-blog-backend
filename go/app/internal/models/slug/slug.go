// Package slug implements the exact speakingurl@7.0.0 + mongoose-slug-generator@1.0.4
// slug generator ported from rust/app/src/units/util/models/slug.rs.
//
// Preserves exact runtime behavior in cnc-blog-backend:
//   - Post: separator '-', lang false, symbols false, truncate 120
//   - Blog: separator '-', lang "en", symbols true, truncate 120
package slug

import (
	"strings"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

// SpeakingURLOptions controls transliteration, symbol expansion, and truncation.
type SpeakingURLOptions struct {
	Separator      rune
	EnglishSymbols bool
	Truncate       *int
	ExactV7Quirks  bool
}

// PostOptions returns effective options for Post (lang: false, symbols: false, truncate: 120).
func PostOptions() SpeakingURLOptions {
	limit := 120
	return SpeakingURLOptions{
		Separator:      '-',
		EnglishSymbols: false,
		Truncate:       &limit,
		ExactV7Quirks:  true,
	}
}

// BlogOptions returns effective options for Blog (lang: "en", symbols: true, truncate: 120).
func BlogOptions() SpeakingURLOptions {
	limit := 120
	return SpeakingURLOptions{
		Separator:      '-',
		EnglishSymbols: true,
		Truncate:       &limit,
		ExactV7Quirks:  true,
	}
}

// GenerateSlugFromFields joins optional fields with " " (nil -> "") and runs SpeakingURL,
// matching mongoose-slug-generator@1.0.4.
func GenerateSlugFromFields(fields []*string, opts SpeakingURLOptions) string {
	var joined strings.Builder
	for idx, field := range fields {
		if idx > 0 {
			joined.WriteByte(' ')
		}
		if field != nil {
			joined.WriteString(*field)
		}
	}
	return SpeakingURL(joined.String(), opts)
}

// GeneratePostSlug generates a Post.slug from title (lang: false, symbols: false, truncate: 120).
func GeneratePostSlug(title string) string {
	return GenerateSlugFromFields([]*string{&title}, PostOptions())
}

// GenerateBlogSlug generates a Blog.slug from [name, description] (lang: "en", symbols: true, truncate: 120).
func GenerateBlogSlug(name string, description *string) string {
	return GenerateSlugFromFields([]*string{&name, description}, BlogOptions())
}

func isASCIIAlnum(c rune) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func hasASCIIAlnum(s string) bool {
	for _, r := range s {
		if isASCIIAlnum(r) {
			return true
		}
	}
	return false
}

func symbolMapEN(c rune) (string, bool) {
	switch c {
	case '∆':
		return "delta", true
	case '∞':
		return "infinity", true
	case '♥':
		return "love", true
	case '&':
		return "and", true
	case '|':
		return "or", true
	case '<':
		return "less than", true
	case '>':
		return "greater than", true
	case '∑':
		return "sum", true
	case '¤':
		return "currency", true
	default:
		return "", false
	}
}

func isLookAheadChar(c rune) bool {
	return c == '\u103A' || c == '\u07B0'
}

func isSingleDiatricChar(c rune) bool {
	switch c {
	case '\u102C', '\u102B', '\u1031', '\u1032', '\u102D', '\u102E', '\u102F', '\u1030', '\u103A', '\u1036':
		return true
	default:
		return false
	}
}

func diatricMap(seq string) string {
	switch seq {
	case "\u102C", "\u102B":
		return "a"
	case "\u1031", "\u1032", "\u101A\u103A":
		return "e"
	case "\u102D", "\u102E", "\u100A\u103A":
		return "i"
	case "\u102D\u102F":
		return "o"
	case "\u102F", "\u1030":
		return "u"
	case "\u1031\u102B\u1004\u103A", "\u1031\u102C\u1004\u103A":
		return "aung"
	case "\u1031\u102C", "\u1031\u102C\u103A", "\u1031\u102B", "\u1031\u102B\u103A":
		return "aw"
	case "\u103A":
		return "\u103A"
	case "\u1000\u103A":
		return "et"
	case "\u102D\u102F\u1000\u103A":
		return "aik"
	case "\u1031\u102C\u1000\u103A":
		return "auk"
	case "\u1004\u103A", "\u1009\u103A":
		return "in"
	case "\u102D\u102F\u1004\u103A":
		return "aing"
	case "\u1005\u103A", "\u1031\u1010\u103A":
		return "it"
	case "\u1010\u103A", "\u1015\u103A":
		return "at"
	case "\u102D\u1010\u103A", "\u102D\u1015\u103A":
		return "eik"
	case "\u102F\u1010\u103A", "\u102D\u102F\u1012\u103A", "\u102F\u1015\u103A":
		return "ok"
	case "\u103D\u1010\u103A", "\u103D\u1015\u103A":
		return "ut"
	case "\u1012\u103A":
		return "d"
	case "\u102F\u1012\u103A":
		return "ait"
	case "\u1014\u103A", "\u102C\u1014\u103A", "\u1019\u103A", "\u1036":
		return "an"
	case "\u102D\u1014\u103A", "\u102D\u1019\u103A", "\u102D\u1036":
		return "ein"
	case "\u102F\u1014\u103A", "\u102F\u1019\u103A", "\u102F\u1036":
		return "on"
	case "\u103D\u1014\u103A", "\u103D\u1019\u103A":
		return "un"
	case "\u1014\u103A\u102F\u1015\u103A":
		return "nub"
	case "\u102D\u102F\u101C\u103A":
		return "ol"
	case "\u07A6\u0787\u07B0", "\u07A6\u0781\u07B0":
		return "ah"
	default:
		return "undefined"
	}
}

// Complete single-character charMap from speakingurl@7.0.0/lib/speakingurl.js:41-720.
func charMap(c rune, exactV7Quirks bool) (string, bool) {
	if !exactV7Quirks {
		switch c {
		case 'ỏ':
			return "o", true
		case 'Ỏ':
			return "O", true
		case 'Ử':
			return "U", true
		}
	}
	switch c {
	case 'À', 'Á', 'Â', 'Ã', 'Å', 'Α', 'Ά', 'Ā', 'Ą', 'Ă', 'А', 'Ả', 'Ẳ', 'Ẩ', 'Ạ', 'Ấ', 'Ầ', 'Ậ', 'Ẫ', 'Ắ', 'Ằ', 'Ặ', 'Ẵ':
		return "A", true
	case 'Ä':
		return "Ae", true
	case 'Æ':
		return "AE", true
	case 'Ç', 'Č', 'Ć', 'Ц', 'Ћ':
		return "C", true
	case 'È', 'É', 'Ê', 'Ë', 'Ě', 'Ε', 'Έ', 'Ē', 'Ę', 'Е', 'Э', 'Ẹ', 'Ẽ', 'Ẻ', 'Ế', 'Ề', 'Ệ', 'Ễ', 'Ể':
		return "E", true
	case 'Ì', 'Í', 'Î', 'Ï', 'Η', 'Ι', 'Ί', 'Ή', 'Ϊ', 'Ī', 'І', 'И', 'İ', 'Ị', 'Ĩ':
		return "I", true
	case 'Ð', 'Ď', 'Δ', 'Д', 'Đ':
		return "D", true
	case 'Ñ', 'Ň', 'Ν', 'Ņ', 'Ń', 'Н':
		return "N", true
	case 'Ò', 'Ó', 'Ô', 'Õ', 'Ő', 'Ø', 'Ο', 'Ό', 'Ώ', 'О', 'Ố', 'Ồ', 'Ổ', 'Ộ', 'Ỗ', 'Ơ', 'Ớ', 'Ờ', 'Ợ', 'Ỡ':
		return "O", true
	case 'Ö':
		return "Oe", true
	case 'Ù', 'Ú', 'Û', 'Ű', 'Ů', 'Ū', 'У', 'Ủ', 'Ụ', 'Ũ', 'Ư', 'Ứ', 'Ừ', 'Ự', 'Ữ':
		return "U", true
	case 'Ü':
		return "Ue", true
	case 'Ý', 'Υ', 'Ύ', 'Ϋ', 'Ы', 'Ỳ', 'Ỵ', 'Ỹ':
		return "Y", true
	case 'Þ', 'Θ':
		return "TH", true
	case 'ß':
		return "ss", true
	case 'à', 'á', 'â', 'ã', 'å', 'ا', 'أ', 'ء', 'ع', 'ى', '\u064E', 'အ', 'އ', 'ޢ', '\u07A6', 'α', 'ά', 'ā', 'ą', 'ă', 'а', 'ả', 'ẳ', 'ẩ', 'ạ', 'ấ', 'ầ', 'ậ', 'ẫ', 'ắ', 'ằ', 'ặ', 'ẵ', 'ª':
		return "a", true
	case 'ä', 'æ':
		return "ae", true
	case 'ç', 'č', 'ć', 'ц', 'ћ':
		return "c", true
	case 'è', 'é', 'ê', 'ë', 'ئ', '\u0650', 'ဧ', 'ě', '\u07AC', 'ε', 'έ', 'ē', 'ę', 'е', 'э', 'ẹ', 'ẽ', 'ẻ', 'ế', 'ề', 'ệ', 'ễ', 'ể':
		return "e", true
	case 'ì', 'í', 'î', 'ï', 'إ', 'ဣ', '\u07A8', 'η', 'ι', 'ί', 'ή', 'ϊ', 'ΐ', 'ī', 'і', 'и', 'ı', 'ị', 'ĩ', 'ỉ', 'Ỉ':
		return "i", true
	case 'ð', 'د', 'ဍ', 'ဒ', 'ď', 'ޑ', 'ޟ', 'δ', 'д', 'đ', '∂':
		return "d", true
	case 'ñ', 'ن', 'န', 'ň', 'ނ', 'ν', 'ņ', 'ń', 'н':
		return "n", true
	// Note: 'ỏ'/'Ỏ' are absent in speakingurl@7.0.0 when exactV7Quirks == true.
	case 'ò', 'ó', 'ô', 'õ', 'ő', 'ø', '\u07AE', 'ο', 'ω', 'ό', 'ώ', 'о', 'ọ', 'Ọ', 'ố', 'ồ', 'ổ', 'ộ', 'ỗ', 'ơ', 'ớ', 'ờ', 'ợ', 'ỡ', 'Ở', 'ở', '˚', 'º':
		return "o", true
	case 'ö', 'œ':
		return "oe", true
	case 'ù', 'ú', 'û', 'ű', 'ؤ', '\u064F', 'ဉ', 'ů', '\u07AA', 'ū', 'у', 'ủ', 'ụ', 'ũ', 'ư', 'ứ', 'ừ', 'ự', 'ữ', 'ử':
		return "u", true
	case 'ü':
		return "ue", true
	case 'ý', 'ÿ', 'ي', 'ယ', '\u103C', 'ޔ', 'υ', 'ύ', 'ΰ', 'ϋ', 'ы', 'ỷ', 'Ỷ', 'ỳ', 'ỵ', 'ỹ':
		return "y", true
	case 'þ', 'ث', 'ذ', 'သ', 'ތ', 'ޛ', 'θ':
		return "th", true
	case 'ẞ':
		return "SS", true
	case 'آ', '\u07A7':
		return "aa", true
	case 'ب', 'ဗ', 'ބ', 'б':
		return "b", true
	case 'ت', 'ط', 'ဋ', 'တ', 'ť', 'ޓ', 'ޠ', 'τ', 'ț', 'ţ', 'т':
		return "t", true
	case 'ج', 'ޖ', 'й', 'ј', 'Ј':
		return "j", true
	case 'ح', 'ه', 'ة', 'ဟ', '\u103E', 'ހ', 'х':
		return "h", true
	case 'خ', 'ခ', 'ޚ':
		return "kh", true
	case 'ر', 'ř', 'ރ', 'ρ', 'р', 'ŕ':
		return "r", true
	case 'ز', 'ظ', 'ဇ', 'ž', 'ޒ', 'ޜ', 'ޡ', 'ζ', 'ź', 'ż', 'з':
		return "z", true
	case 'س', 'ص', 'စ', 'š', 'ސ', 'ޞ', 'σ', 'ς', 'ś', 'ș', 'с', 'ş':
		return "s", true
	case 'ش', 'ށ', 'ޝ', 'ш', 'щ':
		return "sh", true
	case 'ض', 'ދ':
		return "dh", true
	case 'غ', 'ޣ':
		return "gh", true
	case 'ف', 'ފ', 'φ', 'ф', 'ƒ':
		return "f", true
	case 'ق', 'ޤ':
		return "q", true
	case 'ك', 'က', 'ކ', 'κ', 'ķ', 'Ķ', 'к':
		return "k", true
	case 'ل', 'လ', 'ލ', 'λ', 'ļ', 'ł', 'л', 'ľ', 'ĺ':
		return "l", true
	case 'م', 'မ', 'މ', 'μ', 'м':
		return "m", true
	case 'و', 'ဝ', '\u103D', 'ޥ':
		return "w", true
	case 'ﻻ', 'ဠ':
		return "la", true
	case 'ﻷ', 'ﻵ':
		return "laa", true
	case 'ﻹ':
		return "lai", true
	case '\u064B':
		return "an", true
	case '\u064D':
		return "en", true
	case '\u064C':
		return "on", true
	case '\u0652', '\u1039', '\u1037', '\u1038', '\u07B0', 'ъ', 'ь', 'Ъ', 'Ь':
		return "", true
	case '٠', '၀':
		return "0", true
	case '١', '၁':
		return "1", true
	case '٢', '၂':
		return "2", true
	case '٣', '၃':
		return "3", true
	case '٤', '၄':
		return "4", true
	case '٥', '၅':
		return "5", true
	case '٦', '၆':
		return "6", true
	case '٧', '၇':
		return "7", true
	case '٨', '၈':
		return "8", true
	case '٩', '၉':
		return "9", true
	case 'ဂ', 'ގ', 'γ', 'ģ', 'ґ', 'г', 'ğ':
		return "g", true
	case 'ဃ':
		return "ga", true
	case 'င':
		return "ng", true
	case 'ဆ':
		return "sa", true
	case 'ည':
		return "ny", true
	case 'ဌ', 'ထ':
		return "ta", true
	case 'ဎ', 'ဓ':
		return "da", true
	case 'ဏ':
		return "na", true
	case 'ပ', 'ޕ', 'π', 'п':
		return "p", true
	case 'ဖ':
		return "pa", true
	case 'ဘ':
		return "ba", true
	case 'ရ', '\u103B', 'я':
		return "ya", true
	case '၏':
		return "-e", true
	case 'ဤ':
		return "-i", true
	case 'ဦ':
		return "-u", true
	case 'ဩ', 'ဪ':
		return "aw", true
	case 'Ř', 'Ρ', 'Р', 'Ŕ':
		return "R", true
	case 'Š', 'Σ', 'Ś', 'Ș', 'С', 'Ş':
		return "S", true
	case 'Ť', 'Τ', 'Ț', 'Ţ', 'Т':
		return "T", true
	case 'Ž', 'Ζ', 'Ź', 'Ż', 'З':
		return "Z", true
	case 'ޅ':
		return "lh", true
	case 'ވ', 'β', 'в':
		return "v", true
	case 'ޏ':
		return "gn", true
	case 'ޗ', 'ч':
		return "ch", true
	case 'ޘ':
		return "tt", true
	case 'ޙ':
		return "hh", true
	case '\u07A9':
		return "ee", true
	case '\u07AB':
		return "oo", true
	case '\u07AD':
		return "ey", true
	case '\u07AF':
		return "oa", true
	case 'ξ':
		return "ks", true
	case 'χ':
		return "x", true
	case 'ψ':
		return "ps", true
	case 'Β', 'Б':
		return "B", true
	case 'Γ', 'Ģ', 'Ґ', 'Г', 'Ğ':
		return "G", true
	case 'Κ', 'К':
		return "K", true
	case 'Λ', 'Ļ', 'Ł', 'Л', 'Ľ', 'Ĺ':
		return "L", true
	case 'Μ', 'М':
		return "M", true
	case 'Ξ':
		return "KS", true
	case 'Π', 'П':
		return "P", true
	case 'Φ', 'Ф':
		return "F", true
	case 'Χ':
		return "X", true
	case 'Ψ':
		return "PS", true
	case 'Ω':
		return "W", true
	case 'Ќ':
		return "Kj", true
	case 'ќ':
		return "kj", true
	case 'Љ':
		return "Lj", true
	case 'љ':
		return "lj", true
	case 'Њ':
		return "Nj", true
	case 'њ':
		return "nj", true
	case 'Є':
		return "Ye", true
	case 'Ї':
		return "Yi", true
	case 'є':
		return "ye", true
	case 'ї':
		return "yi", true
	case 'ё':
		return "yo", true
	case 'ж':
		return "zh", true
	case 'ю':
		return "yu", true
	case 'В':
		return "V", true
	case 'Ё':
		return "Yo", true
	case 'Ж':
		return "Zh", true
	case 'Й':
		return "J", true
	case 'Х':
		return "H", true
	case 'Ч':
		return "Ch", true
	case 'Ш', 'Щ':
		return "Sh", true
	case 'Ю':
		return "Yu", true
	case 'Я':
		return "Ya", true
	case 'ђ':
		return "dj", true
	case 'џ':
		return "dz", true
	case 'Ђ':
		return "Dj", true
	case 'Џ':
		return "Dz", true
	// speakingurl@7.0.0 typo: 'Ử' -> 'ư' turns into separator on sanitization.
	case 'Ử':
		return "ư", true
	// Symbols
	case '“', '”':
		return "\"", true
	case '‘', '’':
		return "'", true
	case '™':
		return "(TM)", true
	case '©':
		return "(C)", true
	case 'Œ':
		return "OE", true
	case '®':
		return "(R)", true
	case '†':
		return "+", true
	case '℠':
		return "(SM)", true
	case '…':
		return "...", true
	case '•':
		return "*", true
	case '၊':
		return ",", true
	case '။':
		return ".", true
	// Currencies — ALWAYS active even when symbols: false.
	case '$':
		return "USD", true
	case '€':
		return "EUR", true
	case '₢':
		return "BRN", true
	case '₣':
		return "FRF", true
	case '£':
		return "GBP", true
	case '₤':
		return "ITL", true
	case '₦':
		return "NGN", true
	case '₧':
		return "ESP", true
	case '₩':
		return "KRW", true
	case '₪':
		return "ILS", true
	case '₫':
		return "VND", true
	case '₭':
		return "LAK", true
	case '₮':
		return "MNT", true
	case '₯':
		return "GRD", true
	case '₱':
		return "ARS", true
	case '₲':
		return "PYG", true
	case '₳':
		return "ARA", true
	case '₴':
		return "UAH", true
	case '₵':
		return "GHS", true
	case '¢':
		return "cent", true
	case '¥', '元':
		return "CNY", true
	case '円':
		return "YEN", true
	case '﷼':
		return "IRR", true
	case '₠':
		return "EWE", true
	case '฿':
		return "THB", true
	case '₨', '₹':
		return "INR", true
	case '₰':
		return "PF", true
	default:
		return "", false
	}
}

// SpeakingURL runs the exact speakingurl@7.0.0 algorithm matching rust/app/src/units/util/models/slug.rs.
func SpeakingURL(input string, opts SpeakingURLOptions) string {
	sep := opts.Separator
	trimmed := strings.TrimFunc(input, utilrs.IsJSWhitespace)
	chars := []rune(trimmed)
	var raw []rune
	var diatricString strings.Builder
	lastWasSymbol := false
	lastWasDiatric := false

	for i, ch := range chars {
		var piece strings.Builder
		if mapped, ok := charMap(ch, opts.ExactV7Quirks); ok {
			if i+1 < len(chars) && isLookAheadChar(chars[i+1]) {
				diatricString.WriteRune(ch)
			} else if lastWasDiatric {
				piece.WriteString(diatricMap(diatricString.String()))
				piece.WriteString(mapped)
				diatricString.Reset()
			} else {
				if lastWasSymbol && hasASCIIAlnum(mapped) {
					piece.WriteByte(' ')
				}
				piece.WriteString(mapped)
			}
			lastWasSymbol = false
			lastWasDiatric = false
		} else if isSingleDiatricChar(ch) {
			diatricString.WriteRune(ch)
			if i+1 == len(chars) {
				piece.WriteString(diatricMap(diatricString.String()))
			}
			lastWasDiatric = true
		} else if opts.EnglishSymbols {
			if sym, ok := symbolMapEN(ch); ok {
				prevAlnum := len(raw) > 0 && isASCIIAlnum(raw[len(raw)-1])
				if lastWasSymbol || prevAlnum {
					piece.WriteRune(sep)
				}
				piece.WriteString(sym)
				if i+1 < len(chars) && isASCIIAlnum(chars[i+1]) {
					piece.WriteRune(sep)
				}
				lastWasSymbol = true
			} else {
				if lastWasDiatric {
					piece.WriteString(diatricMap(diatricString.String()))
					piece.WriteRune(ch)
					diatricString.Reset()
					lastWasDiatric = false
				} else {
					if lastWasSymbol && isASCIIAlnum(ch) {
						piece.WriteByte(' ')
					}
					piece.WriteRune(ch)
				}
				lastWasSymbol = false
			}
		} else {
			if lastWasDiatric {
				piece.WriteString(diatricMap(diatricString.String()))
				piece.WriteRune(ch)
				diatricString.Reset()
				lastWasDiatric = false
			} else {
				if lastWasSymbol && isASCIIAlnum(ch) {
					piece.WriteByte(' ')
				}
				piece.WriteRune(ch)
			}
			lastWasSymbol = false
		}

		for _, pc := range piece.String() {
			if isASCIIAlnum(pc) || pc == '_' || pc == '-' || pc == sep || utilrs.IsJSWhitespace(pc) {
				raw = append(raw, pc)
			} else {
				raw = append(raw, sep)
			}
		}
	}

	var collapsed []rune
	prevSep := true
	for _, c := range raw {
		if c == sep || utilrs.IsJSWhitespace(c) {
			if !prevSep {
				collapsed = append(collapsed, sep)
				prevSep = true
			}
		} else {
			collapsed = append(collapsed, c)
			prevSep = false
		}
	}
	if len(collapsed) > 0 && collapsed[len(collapsed)-1] == sep {
		collapsed = collapsed[:len(collapsed)-1]
	}

	if opts.Truncate != nil && *opts.Truncate > 1 {
		limit := *opts.Truncate
		if len(collapsed) > limit {
			lucky := collapsed[limit] == sep
			collapsed = collapsed[:limit]
			if !lucky {
				lastSep := -1
				for i := len(collapsed) - 1; i >= 0; i-- {
					if collapsed[i] == sep {
						lastSep = i
						break
					}
				}
				if lastSep >= 0 {
					collapsed = collapsed[:lastSep]
				} else if opts.ExactV7Quirks {
					collapsed = collapsed[:len(collapsed)-1]
				}
			}
		}
	}

	var out strings.Builder
	out.Grow(len(collapsed))
	for _, c := range collapsed {
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		out.WriteRune(c)
	}
	return out.String()
}
