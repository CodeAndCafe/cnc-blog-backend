//! Exact `speakingurl@7.0.0` + `mongoose-slug-generator@1.0.4` slug generator for `Post` and `Blog`.
//!
//! Preserves exact runtime behavior in `cnc-blog-backend`:
//! - `Post` (`Post.js:35-40`): `separator: '-'`, `lang: false`, `symbols: false`, `truncate: 120`
//! - `Blog` (`Blog.js:25` Hook #2 after `Post.js`): `separator: '-'`, `lang: "en"`, `symbols: true`, `truncate: 120`

use util_rs::port::is_js_whitespace;

#[derive(Debug, Clone, Copy)]
pub struct SpeakingUrlOptions {
    pub separator: char,
    pub english_symbols: bool,
    pub truncate: Option<usize>,
    pub exact_v7_quirks: bool,
}

impl SpeakingUrlOptions {
    /// Effective options for `Post` (`src/app/models/Post.js:35-40`).
    pub const fn post() -> Self {
        Self {
            separator: '-',
            english_symbols: false,
            truncate: Some(120),
            exact_v7_quirks: true,
        }
    }

    /// Effective options for `Blog` (`src/app/models/Blog.js:25`, Hook #2 overwrites Hook #1).
    pub const fn blog() -> Self {
        Self {
            separator: '-',
            english_symbols: true,
            truncate: Some(120),
            exact_v7_quirks: true,
        }
    }
}

/// Multi-field join matching `mongoose-slug-generator@1.0.4` (`values.join(" ")`, `None` -> `""`).
pub fn generate_slug_from_fields(fields: &[Option<&str>], opts: SpeakingUrlOptions) -> String {
    let mut joined = String::new();
    for (idx, field) in fields.iter().enumerate() {
        if idx > 0 {
            joined.push(' ');
        }
        if let Some(s) = field {
            joined.push_str(s);
        }
    }
    speaking_url(&joined, opts)
}

/// Generate a `Post.slug` from `title` (`lang: false, symbols: false, truncate: 120`).
pub fn generate_post_slug(title: &str) -> String {
    generate_slug_from_fields(&[Some(title)], SpeakingUrlOptions::post())
}

/// Generate a `Blog.slug` from `[name, description]` (`lang: "en", symbols: true, truncate: 120`).
pub fn generate_blog_slug(name: &str, description: Option<&str>) -> String {
    generate_slug_from_fields(&[Some(name), description], SpeakingUrlOptions::blog())
}

#[inline]
fn is_ascii_alnum(c: char) -> bool {
    c.is_ascii_alphanumeric()
}

fn symbol_map_en(c: char) -> Option<&'static str> {
    match c {
        '∆' => Some("delta"),
        '∞' => Some("infinity"),
        '♥' => Some("love"),
        '&' => Some("and"),
        '|' => Some("or"),
        '<' => Some("less than"),
        '>' => Some("greater than"),
        '∑' => Some("sum"),
        '¤' => Some("currency"),
        _ => None,
    }
}

#[inline]
fn is_look_ahead_char(c: char) -> bool {
    matches!(c, '\u{103A}' | '\u{07B0}')
}

#[inline]
fn is_single_diatric_char(c: char) -> bool {
    matches!(
        c,
        '\u{102C}'
            | '\u{102B}'
            | '\u{1031}'
            | '\u{1032}'
            | '\u{102D}'
            | '\u{102E}'
            | '\u{102F}'
            | '\u{1030}'
            | '\u{103A}'
            | '\u{1036}'
    )
}

fn diatric_map(seq: &str) -> Option<&'static str> {
    match seq {
        // Burmese & Dhivehi (`speakingurl@7.0.0/lib/speakingurl.js:739-797`)
        "\u{102C}" | "\u{102B}" => Some("a"),
        "\u{1031}" | "\u{1032}" | "\u{101A}\u{103A}" => Some("e"),
        "\u{102D}" | "\u{102E}" | "\u{100A}\u{103A}" => Some("i"),
        "\u{102D}\u{102F}" => Some("o"),
        "\u{102F}" | "\u{1030}" => Some("u"),
        "\u{1031}\u{102B}\u{1004}\u{103A}" | "\u{1031}\u{102C}\u{1004}\u{103A}" => Some("aung"),
        "\u{1031}\u{102C}"
        | "\u{1031}\u{102C}\u{103A}"
        | "\u{1031}\u{102B}"
        | "\u{1031}\u{102B}\u{103A}" => Some("aw"),
        "\u{103A}" => Some("\u{103A}"),
        "\u{1000}\u{103A}" => Some("et"),
        "\u{102D}\u{102F}\u{1000}\u{103A}" => Some("aik"),
        "\u{1031}\u{102C}\u{1000}\u{103A}" => Some("auk"),
        "\u{1004}\u{103A}" | "\u{1009}\u{103A}" => Some("in"),
        "\u{102D}\u{102F}\u{1004}\u{103A}" => Some("aing"),
        "\u{1005}\u{103A}" | "\u{1031}\u{1010}\u{103A}" => Some("it"),
        "\u{1010}\u{103A}" | "\u{1015}\u{103A}" => Some("at"),
        "\u{102D}\u{1010}\u{103A}" | "\u{102D}\u{1015}\u{103A}" => Some("eik"),
        "\u{102F}\u{1010}\u{103A}"
        | "\u{102D}\u{102F}\u{1012}\u{103A}"
        | "\u{102F}\u{1015}\u{103A}" => Some("ok"),
        "\u{103D}\u{1010}\u{103A}" | "\u{103D}\u{1015}\u{103A}" => Some("ut"),
        "\u{1012}\u{103A}" => Some("d"),
        "\u{102F}\u{1012}\u{103A}" => Some("ait"),
        "\u{1014}\u{103A}" | "\u{102C}\u{1014}\u{103A}" | "\u{1019}\u{103A}" | "\u{1036}" => {
            Some("an")
        }
        "\u{102D}\u{1014}\u{103A}" | "\u{102D}\u{1019}\u{103A}" | "\u{102D}\u{1036}" => Some("ein"),
        "\u{102F}\u{1014}\u{103A}" | "\u{102F}\u{1019}\u{103A}" | "\u{102F}\u{1036}" => Some("on"),
        "\u{103D}\u{1014}\u{103A}" | "\u{103D}\u{1019}\u{103A}" => Some("un"),
        "\u{1014}\u{103A}\u{102F}\u{1015}\u{103A}" => Some("nub"),
        "\u{102D}\u{102F}\u{101C}\u{103A}" => Some("ol"),
        "\u{07A6}\u{0787}\u{07B0}" | "\u{07A6}\u{0781}\u{07B0}" => Some("ah"),
        _ => None,
    }
}

/// Complete 604 single-character `charMap` from `speakingurl@7.0.0/lib/speakingurl.js:41-720`
/// (Latin, Arabic, Burmese, Czech, Dhivehi, Greek, Latvian, Macedonian, Polish, Ukrainian,
/// Romanian, Russian/Cyrillic, Serbian, Slovak, Turkish, Vietnamese, symbols, and currencies).
fn char_map(c: char, exact_v7_quirks: bool) -> Option<&'static str> {
    if !exact_v7_quirks {
        match c {
            'ỏ' => return Some("o"),
            'Ỏ' => return Some("O"),
            'Ử' => return Some("U"),
            _ => {}
        }
    }
    match c {
        'À' | 'Á' | 'Â' | 'Ã' | 'Å' | 'Α' | 'Ά' | 'Ā' | 'Ą' | 'Ă' | 'А' | 'Ả' | 'Ẳ' | 'Ẩ' | 'Ạ'
        | 'Ấ' | 'Ầ' | 'Ậ' | 'Ẫ' | 'Ắ' | 'Ằ' | 'Ặ' | 'Ẵ' => Some("A"),
        'Ä' => Some("Ae"),
        'Æ' => Some("AE"),
        'Ç' | 'Č' | 'Ć' | 'Ц' | 'Ћ' => Some("C"),
        'È' | 'É' | 'Ê' | 'Ë' | 'Ě' | 'Ε' | 'Έ' | 'Ē' | 'Ę' | 'Е' | 'Э' | 'Ẹ' | 'Ẽ' | 'Ẻ' | 'Ế'
        | 'Ề' | 'Ệ' | 'Ễ' | 'Ể' => Some("E"),
        'Ì' | 'Í' | 'Î' | 'Ï' | 'Η' | 'Ι' | 'Ί' | 'Ή' | 'Ϊ' | 'Ī' | 'І' | 'И' | 'İ' | 'Ị' | 'Ĩ' => {
            Some("I")
        }
        'Ð' | 'Ď' | 'Δ' | 'Д' | 'Đ' => Some("D"),
        'Ñ' | 'Ň' | 'Ν' | 'Ņ' | 'Ń' | 'Н' => Some("N"),
        'Ò' | 'Ó' | 'Ô' | 'Õ' | 'Ő' | 'Ø' | 'Ο' | 'Ό' | 'Ώ' | 'О' | 'Ố' | 'Ồ' | 'Ổ' | 'Ộ' | 'Ỗ'
        | 'Ơ' | 'Ớ' | 'Ờ' | 'Ợ' | 'Ỡ' => Some("O"),
        'Ö' => Some("Oe"),
        'Ù' | 'Ú' | 'Û' | 'Ű' | 'Ů' | 'Ū' | 'У' | 'Ủ' | 'Ụ' | 'Ũ' | 'Ư' | 'Ứ' | 'Ừ' | 'Ự' | 'Ữ' => {
            Some("U")
        }
        'Ü' => Some("Ue"),
        'Ý' | 'Υ' | 'Ύ' | 'Ϋ' | 'Ы' | 'Ỳ' | 'Ỵ' | 'Ỹ' => Some("Y"),
        'Þ' | 'Θ' => Some("TH"),
        'ß' => Some("ss"),
        'à' | 'á' | 'â' | 'ã' | 'å' | 'ا' | 'أ' | 'ء' | 'ع' | 'ى' | '\u{064E}' | 'အ' | 'އ'
        | 'ޢ' | '\u{07A6}' | 'α' | 'ά' | 'ā' | 'ą' | 'ă' | 'а' | 'ả' | 'ẳ' | 'ẩ' | 'ạ' | 'ấ'
        | 'ầ' | 'ậ' | 'ẫ' | 'ắ' | 'ằ' | 'ặ' | 'ẵ' | 'ª' => Some("a"),
        'ä' | 'æ' => Some("ae"),
        'ç' | 'č' | 'ć' | 'ц' | 'ћ' => Some("c"),
        'è' | 'é' | 'ê' | 'ë' | 'ئ' | '\u{0650}' | 'ဧ' | 'ě' | '\u{07AC}' | 'ε' | 'έ' | 'ē'
        | 'ę' | 'е' | 'э' | 'ẹ' | 'ẽ' | 'ẻ' | 'ế' | 'ề' | 'ệ' | 'ễ' | 'ể' => {
            Some("e")
        }
        'ì' | 'í' | 'î' | 'ï' | 'إ' | 'ဣ' | '\u{07A8}' | 'η' | 'ι' | 'ί' | 'ή' | 'ϊ' | 'ΐ'
        | 'ī' | 'і' | 'и' | 'ı' | 'ị' | 'ĩ' | 'ỉ' | 'Ỉ' => Some("i"),
        'ð' | 'د' | 'ဍ' | 'ဒ' | 'ď' | 'ޑ' | 'ޟ' | 'δ' | 'д' | 'đ' | '∂' => Some("d"),
        'ñ' | 'ن' | 'န' | 'ň' | 'ނ' | 'ν' | 'ņ' | 'ń' | 'н' => Some("n"),
        // Note: `ỏ`/`Ỏ` are absent in speakingurl@7.0.0 when `exact_v7_quirks == true`.
        'ò' | 'ó' | 'ô' | 'õ' | 'ő' | 'ø' | '\u{07AE}' | 'ο' | 'ω' | 'ό' | 'ώ' | 'о' | 'ọ'
        | 'Ọ' | 'ố' | 'ồ' | 'ổ' | 'ộ' | 'ỗ' | 'ơ' | 'ớ' | 'ờ' | 'ợ' | 'ỡ' | 'Ở' | 'ở' | '˚'
        | 'º' => Some("o"),
        'ö' | 'œ' => Some("oe"),
        'ù' | 'ú' | 'û' | 'ű' | 'ؤ' | '\u{064F}' | 'ဉ' | 'ů' | '\u{07AA}' | 'ū' | 'у' | 'ủ'
        | 'ụ' | 'ũ' | 'ư' | 'ứ' | 'ừ' | 'ự' | 'ữ' | 'ử' => Some("u"),
        'ü' => Some("ue"),
        'ý' | 'ÿ' | 'ي' | 'ယ' | '\u{103C}' | 'ޔ' | 'υ' | 'ύ' | 'ΰ' | 'ϋ' | 'ы' | 'ỷ' | 'Ỷ'
        | 'ỳ' | 'ỵ' | 'ỹ' => Some("y"),
        'þ' | 'ث' | 'ذ' | 'သ' | 'ތ' | 'ޛ' | 'θ' => Some("th"),
        'ẞ' => Some("SS"),
        'آ' | '\u{07A7}' => Some("aa"),
        'ب' | 'ဗ' | 'ބ' | 'б' => Some("b"),
        'ت' | 'ط' | 'ဋ' | 'တ' | 'ť' | 'ޓ' | 'ޠ' | 'τ' | 'ț' | 'ţ' | 'т' => Some("t"),
        'ج' | 'ޖ' | 'й' | 'ј' | 'Ј' => Some("j"),
        'ح' | 'ه' | 'ة' | 'ဟ' | '\u{103E}' | 'ހ' | 'х' => Some("h"),
        'خ' | 'ခ' | 'ޚ' => Some("kh"),
        'ر' | 'ř' | 'ރ' | 'ρ' | 'р' | 'ŕ' => Some("r"),
        'ز' | 'ظ' | 'ဇ' | 'ž' | 'ޒ' | 'ޜ' | 'ޡ' | 'ζ' | 'ź' | 'ż' | 'з' => Some("z"),
        'س' | 'ص' | 'စ' | 'š' | 'ސ' | 'ޞ' | 'σ' | 'ς' | 'ś' | 'ș' | 'с' | 'ş' => {
            Some("s")
        }
        'ش' | 'ށ' | 'ޝ' | 'ш' | 'щ' => Some("sh"),
        'ض' | 'ދ' => Some("dh"),
        'غ' | 'ޣ' => Some("gh"),
        'ف' | 'ފ' | 'φ' | 'ф' | 'ƒ' => Some("f"),
        'ق' | 'ޤ' => Some("q"),
        'ك' | 'က' | 'ކ' | 'κ' | 'ķ' | 'Ķ' | 'к' => Some("k"),
        'ل' | 'လ' | 'ލ' | 'λ' | 'ļ' | 'ł' | 'л' | 'ľ' | 'ĺ' => Some("l"),
        'م' | 'မ' | 'މ' | 'μ' | 'м' => Some("m"),
        'و' | 'ဝ' | '\u{103D}' | 'ޥ' => Some("w"),
        'ﻻ' | 'ဠ' => Some("la"),
        'ﻷ' | 'ﻵ' => Some("laa"),
        'ﻹ' => Some("lai"),
        '\u{064B}' => Some("an"),
        '\u{064D}' => Some("en"),
        '\u{064C}' => Some("on"),
        '\u{0652}' | '\u{1039}' | '\u{1037}' | '\u{1038}' | '\u{07B0}' | 'ъ' | 'ь' | 'Ъ' | 'Ь' => {
            Some("")
        }
        '٠' | '၀' => Some("0"),
        '١' | '၁' => Some("1"),
        '٢' | '၂' => Some("2"),
        '٣' | '၃' => Some("3"),
        '٤' | '၄' => Some("4"),
        '٥' | '၅' => Some("5"),
        '٦' | '၆' => Some("6"),
        '٧' | '၇' => Some("7"),
        '٨' | '၈' => Some("8"),
        '٩' | '၉' => Some("9"),
        'ဂ' | 'ގ' | 'γ' | 'ģ' | 'ґ' | 'г' | 'ğ' => Some("g"),
        'ဃ' => Some("ga"),
        'င' => Some("ng"),
        'ဆ' => Some("sa"),
        'ည' => Some("ny"),
        'ဌ' | 'ထ' => Some("ta"),
        'ဎ' | 'ဓ' => Some("da"),
        'ဏ' => Some("na"),
        'ပ' | 'ޕ' | 'π' | 'п' => Some("p"),
        'ဖ' => Some("pa"),
        'ဘ' => Some("ba"),
        'ရ' | '\u{103B}' | 'я' => Some("ya"),
        '၏' => Some("-e"),
        'ဤ' => Some("-i"),
        'ဦ' => Some("-u"),
        'ဩ' | 'ဪ' => Some("aw"),
        'Ř' | 'Ρ' | 'Р' | 'Ŕ' => Some("R"),
        'Š' | 'Σ' | 'Ś' | 'Ș' | 'С' | 'Ş' => Some("S"),
        'Ť' | 'Τ' | 'Ț' | 'Ţ' | 'Т' => Some("T"),
        'Ž' | 'Ζ' | 'Ź' | 'Ż' | 'З' => Some("Z"),
        'ޅ' => Some("lh"),
        'ވ' | 'β' | 'в' => Some("v"),
        'ޏ' => Some("gn"),
        'ޗ' | 'ч' => Some("ch"),
        'ޘ' => Some("tt"),
        'ޙ' => Some("hh"),
        '\u{07A9}' => Some("ee"),
        '\u{07AB}' => Some("oo"),
        '\u{07AD}' => Some("ey"),
        '\u{07AF}' => Some("oa"),
        'ξ' => Some("ks"),
        'χ' => Some("x"),
        'ψ' => Some("ps"),
        'Β' | 'Б' => Some("B"),
        'Γ' | 'Ģ' | 'Ґ' | 'Г' | 'Ğ' => Some("G"),
        'Κ' | 'К' => Some("K"),
        'Λ' | 'Ļ' | 'Ł' | 'Л' | 'Ľ' | 'Ĺ' => Some("L"),
        'Μ' | 'М' => Some("M"),
        'Ξ' => Some("KS"),
        'Π' | 'П' => Some("P"),
        'Φ' | 'Ф' => Some("F"),
        'Χ' => Some("X"),
        'Ψ' => Some("PS"),
        'Ω' => Some("W"),
        'Ќ' => Some("Kj"),
        'ќ' => Some("kj"),
        'Љ' => Some("Lj"),
        'љ' => Some("lj"),
        'Њ' => Some("Nj"),
        'њ' => Some("nj"),
        'Є' => Some("Ye"),
        'Ї' => Some("Yi"),
        'є' => Some("ye"),
        'ї' => Some("yi"),
        'ё' => Some("yo"),
        'ж' => Some("zh"),
        'ю' => Some("yu"),
        'В' => Some("V"),
        'Ё' => Some("Yo"),
        'Ж' => Some("Zh"),
        'Й' => Some("J"),
        'Х' => Some("H"),
        'Ч' => Some("Ch"),
        'Ш' | 'Щ' => Some("Sh"),
        'Ю' => Some("Yu"),
        'Я' => Some("Ya"),
        'ђ' => Some("dj"),
        'џ' => Some("dz"),
        'Ђ' => Some("Dj"),
        'Џ' => Some("Dz"),
        // Note: speakingurl@7.0.0 typo `'Ử': 'ư'` turns into separator on sanitization.
        'Ử' => Some("ư"),
        // Symbols (`speakingurl.js:668-687`)
        '“' | '”' => Some("\""),
        '‘' | '’' => Some("'"),
        '™' => Some("(TM)"),
        '©' => Some("(C)"),
        'Œ' => Some("OE"),
        '®' => Some("(R)"),
        '†' => Some("+"),
        '℠' => Some("(SM)"),
        '…' => Some("..."),
        '•' => Some("*"),
        '၊' => Some(","),
        '။' => Some("."),
        // Currencies (`speakingurl.js:690-718`) — ALWAYS active even when `symbols: false`!
        '$' => Some("USD"),
        '€' => Some("EUR"),
        '₢' => Some("BRN"),
        '₣' => Some("FRF"),
        '£' => Some("GBP"),
        '₤' => Some("ITL"),
        '₦' => Some("NGN"),
        '₧' => Some("ESP"),
        '₩' => Some("KRW"),
        '₪' => Some("ILS"),
        '₫' => Some("VND"),
        '₭' => Some("LAK"),
        '₮' => Some("MNT"),
        '₯' => Some("GRD"),
        '₱' => Some("ARS"),
        '₲' => Some("PYG"),
        '₳' => Some("ARA"),
        '₴' => Some("UAH"),
        '₵' => Some("GHS"),
        '¢' => Some("cent"),
        '¥' | '元' => Some("CNY"),
        '円' => Some("YEN"),
        '﷼' => Some("IRR"),
        '₠' => Some("EWE"),
        '฿' => Some("THB"),
        '₨' | '₹' => Some("INR"),
        '₰' => Some("PF"),
        _ => None,
    }
}

/// Core `speakingurl@7.0.0` algorithm matching `node_modules/speakingurl/lib/speakingurl.js`.
pub fn speaking_url(input: &str, opts: SpeakingUrlOptions) -> String {
    let sep = opts.separator;
    let trimmed = input.trim_matches(is_js_whitespace);
    let chars: Vec<char> = trimmed.chars().collect();
    let mut raw = String::with_capacity(trimmed.len());
    let mut diatric_string = String::new();
    let mut last_was_symbol = false;
    let mut last_was_diatric = false;

    for (i, &ch) in chars.iter().enumerate() {
        let mut piece = String::new();
        if let Some(mapped) = char_map(ch, opts.exact_v7_quirks) {
            if chars.get(i + 1).copied().is_some_and(is_look_ahead_char) {
                diatric_string.push(ch);
            } else if last_was_diatric {
                piece.push_str(diatric_map(&diatric_string).unwrap_or("undefined"));
                piece.push_str(mapped);
                diatric_string.clear();
            } else {
                if last_was_symbol && mapped.chars().any(is_ascii_alnum) {
                    piece.push(' ');
                }
                piece.push_str(mapped);
            }
            last_was_symbol = false;
            last_was_diatric = false;
        } else if is_single_diatric_char(ch) {
            diatric_string.push(ch);
            if i + 1 == chars.len() {
                piece.push_str(diatric_map(&diatric_string).unwrap_or("undefined"));
            }
            last_was_diatric = true;
        } else if opts.english_symbols
            && let Some(sym) = symbol_map_en(ch)
        {
            let prev_alnum = raw.chars().last().is_some_and(is_ascii_alnum);
            if last_was_symbol || prev_alnum {
                piece.push(sep);
            }
            piece.push_str(sym);
            if chars.get(i + 1).copied().is_some_and(is_ascii_alnum) {
                piece.push(sep);
            }
            last_was_symbol = true;
        } else {
            if last_was_diatric {
                piece.push_str(diatric_map(&diatric_string).unwrap_or("undefined"));
                piece.push(ch);
                diatric_string.clear();
                last_was_diatric = false;
            } else {
                if last_was_symbol && is_ascii_alnum(ch) {
                    piece.push(' ');
                }
                piece.push(ch);
            }
            last_was_symbol = false;
        }

        for pc in piece.chars() {
            if pc.is_ascii_alphanumeric()
                || pc == '_'
                || pc == '-'
                || pc == sep
                || is_js_whitespace(pc)
            {
                raw.push(pc);
            } else {
                raw.push(sep);
            }
        }
    }

    let mut collapsed = String::with_capacity(raw.len());
    let mut prev_sep = true;
    for c in raw.chars() {
        if c == sep || is_js_whitespace(c) {
            if !prev_sep {
                collapsed.push(sep);
                prev_sep = true;
            }
        } else {
            collapsed.push(c);
            prev_sep = false;
        }
    }
    if collapsed.ends_with(sep) {
        collapsed.pop();
    }

    if let Some(limit) = opts.truncate.filter(|&n| n > 1)
        && collapsed.len() > limit
    {
        let lucky = collapsed.as_bytes()[limit] == sep as u8;
        collapsed.truncate(limit);
        if !lucky {
            if let Some(last_sep) = collapsed.rfind(sep) {
                collapsed.truncate(last_sep);
            } else if opts.exact_v7_quirks {
                collapsed.pop();
            }
        }
    }

    collapsed.make_ascii_lowercase();
    collapsed
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn post_slugs_match_recorded_vietnamese_and_unicode_cases() {
        assert_eq!(
            generate_post_slug("Học Lập Trình Rust Cơ Bản"),
            "hoc-lap-trinh-rust-co-ban"
        );
        assert_eq!(
            generate_post_slug("Bài Viết Đọc Ghi MongoDB"),
            "bai-viet-doc-ghi-mongodb"
        );
        assert_eq!(
            generate_post_slug("Café & Rust 🚀 — 100% Fast!"),
            "cafe-rust-100-fast"
        );
        assert_eq!(generate_post_slug("hello_world_test"), "hello_world_test");
        assert_eq!(
            generate_post_slug("Rust & Node.js: 100$ / 500₫"),
            "rust-node-js-100usd-500vnd"
        );
        assert_eq!(generate_post_slug("Câu hỏi về Ửng hộ"), "cau-h-i-ve-ng-ho");
        assert_eq!(generate_post_slug("Ä Ö Ü ß"), "ae-oe-ue-ss");
    }

    #[test]
    fn post_slugs_match_speakingurl_v7_across_all_international_scripts() {
        assert_eq!(generate_post_slug("Привет мир"), "privet-mir");
        assert_eq!(generate_post_slug("Polski żółć łódź"), "polski-zolc-lodz");
        assert_eq!(generate_post_slug("Český článek"), "cesky-clanek");
        assert_eq!(
            generate_post_slug("Slovenský článok ľĺŕ"),
            "slovensky-clanok-llr"
        );
        assert_eq!(
            generate_post_slug("Ελληνικά Ωmega βήτα"),
            "ellinika-wmega-vita"
        );
        assert_eq!(generate_post_slug("Latviešu āēģīķļņū"), "latviesu-aegiklnu");
        assert_eq!(
            generate_post_slug("Македонски ЌЉЊ ќљњ"),
            "makedonski-kjljnj-kjljnj"
        );
        assert_eq!(
            generate_post_slug("Українська ЄІЇҐ єіїґ"),
            "ukrayinska-yeiyig-yeiyig"
        );
        assert_eq!(
            generate_post_slug("Српски ђјћџ ЂЈЋЏ"),
            "srpski-djjcdz-djjcdz"
        );
        assert_eq!(
            generate_post_slug("مرحبا بالعالم ٢٠٢٦"),
            "mrhba-balaalm-2026"
        );
        assert_eq!(generate_post_slug("ދިވެހި"), "dhivehi");
        assert_eq!(generate_post_slug("မြန်မာ ၁၂၃"), "myanma-123");
    }

    #[test]
    fn blog_slugs_apply_hook2_english_symbols_and_multi_field_join() {
        assert_eq!(
            generate_blog_slug("New Rust Blog", Some("Migrating Express to Axum")),
            "new-rust-blog-migrating-express-to-axum"
        );
        assert_eq!(
            generate_blog_slug("Rust & Go", Some("100$ guide")),
            "rust-and-go-100usd-guide"
        );
        assert_eq!(generate_blog_slug("Rust", None), "rust");
        assert_eq!(
            generate_blog_slug("Symbols", Some("♥ ∞ ™ © ®")),
            "symbols-love-infinity-tm-c-r"
        );
    }

    #[test]
    fn speakingurl_truncation_matches_v7_word_boundary_and_119_quirk() {
        let no_sep = "a".repeat(130);
        assert_eq!(generate_post_slug(&no_sep).len(), 119);

        let words = "word ".repeat(30);
        let slug = generate_post_slug(words.trim());
        assert_eq!(slug.len(), 119);
        assert!(!slug.ends_with('-'));

        let long_tail = format!("abc-def-ghi-{}", "z".repeat(115));
        assert_eq!(generate_post_slug(&long_tail), "abc-def-ghi");
    }
}
