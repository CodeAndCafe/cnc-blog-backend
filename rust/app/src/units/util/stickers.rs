//! Static shared-link chat sticker catalog (Capybara Chill pack) and in-memory
//! server-side anti-spam rate limiter.

use std::collections::{HashMap, VecDeque};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use serde::Serialize;

/// Default public CDN / SeaweedFS bucket prefix when `S3_PUBLIC_URL` is unset.
pub const DEFAULT_STICKER_BASE_URL: &str = "https://s3.codeandcafe.com/cnc-blog";

/// Canonical pack ID for the built-in Capybara Chill sticker pack.
pub const CAPYBARA_PACK_ID: &str = "capybara";

/// Canonical pack display name.
pub const CAPYBARA_PACK_NAME: &str = "Capybara Chill";

/// Default icon sticker ID for the Capybara Chill pack.
pub const CAPYBARA_PACK_ICON_ID: &str = "hi";

/// Canonical pack ID for the Internet Cat Meme sticker pack.
pub const CAT_MEME_PACK_ID: &str = "cat_meme";

/// Canonical pack display name for Cat Meme pack.
pub const CAT_MEME_PACK_NAME: &str = "Mèo Meme";

/// Default icon sticker ID for the Cat Meme pack.
pub const CAT_MEME_PACK_ICON_ID: &str = "huh";

/// Canonical pack ID for the Siberian Husky sticker pack.
pub const HUSKY_PACK_ID: &str = "husky";

/// Canonical pack display name for Husky pack.
pub const HUSKY_PACK_NAME: &str = "Husky Ngáo";

/// Default icon sticker ID for the Husky pack.
pub const HUSKY_PACK_ICON_ID: &str = "derp";

/// Intrinsic sticker image dimensions (square 512x512 WebP).
pub const STICKER_IMAGE_WIDTH: u32 = 512;
pub const STICKER_IMAGE_HEIGHT: u32 = 512;

/// Minimum interval between two consecutive stickers sent by the same user in the same conversation.
pub const STICKER_COOLDOWN: Duration = Duration::from_millis(400);

/// Sliding window for burst rate limiting per `(user_id, conversation_id)`.
pub const STICKER_BURST_WINDOW: Duration = Duration::from_secs(10);

/// Maximum stickers permitted within `STICKER_BURST_WINDOW`.
pub const STICKER_BURST_MAX: usize = 8;

/// Threshold above which stale keys are lazily swept from the in-memory rate-limiter map.
const RATE_LIMITER_SWEEP_THRESHOLD: usize = 512;

/// Static definition of one sticker in a built-in pack.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StickerSpec {
    pub pack_id: &'static str,
    pub id: &'static str,
    pub label_vi: &'static str,
    pub label_en: &'static str,
    pub label_ja: &'static str,
    pub keywords: &'static [&'static str],
    pub width: u32,
    pub height: u32,
}

/// Static definition of a built-in sticker pack.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct StickerPackSpec {
    pub id: &'static str,
    pub name: &'static str,
    pub icon_sticker_id: &'static str,
    pub stickers: &'static [StickerSpec],
}

/// Localized sticker label returned in catalog and message DTOs.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct StickerLabelDto {
    pub vi: &'static str,
    pub en: &'static str,
    pub ja: &'static str,
}

/// Single sticker item inside `GET /api/chat/stickers`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct StickerCatalogItemDto {
    pub id: &'static str,
    pub pack_id: &'static str,
    pub url: String,
    pub label: StickerLabelDto,
    pub keywords: &'static [&'static str],
    pub width: u32,
    pub height: u32,
}

/// Sticker pack entry inside `GET /api/chat/stickers`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct StickerPackDto {
    pub id: &'static str,
    pub name: &'static str,
    pub icon_url: String,
    pub stickers: Vec<StickerCatalogItemDto>,
}

/// Top-level response body for `GET /api/chat/stickers`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct StickerCatalogResponse {
    pub packs: Vec<StickerPackDto>,
}

/// Hydrated sticker payload embedded on `ChatMessageViewJson` (`REST` + `SSE`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ChatStickerDto {
    pub pack_id: &'static str,
    pub id: &'static str,
    pub url: String,
    pub label: StickerLabelDto,
    pub width: u32,
    pub height: u32,
}

/// Exact 12 Capybara Chill stickers matching the shared SeaweedFS S3 assets 1:1.
pub const CAPYBARA_STICKERS: &[StickerSpec] = &[
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "hi",
        label_vi: "Xin chào",
        label_en: "Hi!",
        label_ja: "やあ！",
        keywords: &["hi", "hello", "chao", "xin chao", "wave"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "love",
        label_vi: "Yêu thương",
        label_en: "Love",
        label_ja: "大好き",
        keywords: &["love", "heart", "yeu", "tim", "thuong"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "haha",
        label_vi: "Cười xỉu",
        label_en: "Haha",
        label_ja: "ははは",
        keywords: &["haha", "lol", "cuoi", "vui", "laugh"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "coffee",
        label_vi: "Cà phê code",
        label_en: "Coffee & Code",
        label_ja: "コーヒータイム",
        keywords: &["coffee", "cafe", "code", "work", "ca phe"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "ok",
        label_vi: "Ok luôn",
        label_en: "OK!",
        label_ja: "オッケー",
        keywords: &["ok", "good", "thumbs up", "duoc", "chuan"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "cry",
        label_vi: "Huhu",
        label_en: "Cry",
        label_ja: "えんえん",
        keywords: &["cry", "sad", "huhu", "khoc", "buon"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "shocked",
        label_vi: "Hả?!",
        label_en: "Shocked",
        label_ja: "ええっ！？",
        keywords: &["shock", "wow", "ha", "bat ngo", "surprised"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "sleepy",
        label_vi: "Buồn ngủ",
        label_en: "Sleepy",
        label_ja: "ねむい",
        keywords: &["sleep", "zzz", "ngu", "buon ngu", "tired"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "angry",
        label_vi: "Dỗi rồi",
        label_en: "Pouty",
        label_ja: "ぷんぷん",
        keywords: &["angry", "mad", "doi", "gian", "grumpy"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "chill",
        label_vi: "Thư giãn",
        label_en: "Chill",
        label_ja: "まったり",
        keywords: &["chill", "relax", "yuzu", "thu gian", "onsen"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "party",
        label_vi: "Quẩy lên",
        label_en: "Party!",
        label_ja: "やったー！",
        keywords: &["party", "yay", "celebrate", "chuc mung", "quay"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "shy",
        label_vi: "Ngại quá",
        label_en: "Shy",
        label_ja: "てれる",
        keywords: &["shy", "blush", "ngai", "xau ho", "cute"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "thumbs_down",
        label_vi: "Không ổn",
        label_en: "Nope",
        label_ja: "ムリ",
        keywords: &["no", "nope", "khong", "khong on", "reject", "thumbs down"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "thinking",
        label_vi: "Để xem...",
        label_en: "Hmm...",
        label_ja: "うーん",
        keywords: &["think", "hmm", "de xem", "suy nghi", "wonder"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "cool",
        label_vi: "Quá đỉnh",
        label_en: "Cool",
        label_ja: "イケてる",
        keywords: &["cool", "sunglasses", "dinh", "ngau", "pro", "swag"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "hungry",
        label_vi: "Đói quá",
        label_en: "Hungry",
        label_ja: "お腹すいた",
        keywords: &["hungry", "eat", "food", "doi", "an", "com"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "sorry",
        label_vi: "Xin lỗi nha",
        label_en: "Sorry",
        label_ja: "ごめんね",
        keywords: &["sorry", "apologize", "xin loi", "forgive", "bow"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "working",
        label_vi: "Chạy deadline",
        label_en: "Grinding",
        label_ja: "残業中",
        keywords: &["work", "deadline", "code", "busy", "laptop", "panic"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "money",
        label_vi: "Lương về!",
        label_en: "Payday!",
        label_ja: "給料日！",
        keywords: &["money", "rich", "payday", "luong", "tien", "cash"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAPYBARA_PACK_ID,
        id: "mindblown",
        label_vi: "Ủa alo?!",
        label_en: "Mind Blown",
        label_ja: "頭パンク",
        keywords: &["mindblown", "wow", "ua alo", "soc", "explode", "brain"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
];

/// Exact 12 Internet Cat Meme stickers matching shared SeaweedFS S3 assets 1:1.
pub const CAT_MEME_STICKERS: &[StickerSpec] = &[
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "huh",
        label_vi: "Hả??",
        label_en: "Huh?!",
        label_ja: "はぁ？",
        keywords: &["huh", "cat", "meo", "ha", "confused", "meme"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "crying_thumbs_up",
        label_vi: "Ổn mà...",
        label_en: "I'm Fine",
        label_ja: "大丈夫...",
        keywords: &["cry", "fine", "on ma", "khoc", "thumbs up", "sad", "meo"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "smug",
        label_vi: "Chắc chưa?",
        label_en: "Smug",
        label_ja: "ドヤ顔",
        keywords: &["smug", "chac chua", "salad", "cat", "meme", "smirk"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "side_eye",
        label_vi: "Nhìn gì?",
        label_en: "Side Eye",
        label_ja: "ジト目",
        keywords: &["side eye", "sus", "nhin gi", "lieu", "judge", "meo"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "scream",
        label_vi: "Á á á!",
        label_en: "AAAA!",
        label_ja: "ぎゃー！",
        keywords: &["scream", "panic", "het", "so", "aaa", "cat", "meme"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "pop_cat",
        label_vi: "Măm măm",
        label_en: "Pop!",
        label_ja: "パクッ",
        keywords: &["pop", "popcat", "mam mam", "eat", "mouth", "meo"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "polite",
        label_vi: "Dạ vâng",
        label_en: "Polite",
        label_ja: "かしこまり",
        keywords: &["polite", "da vang", "awkward", "smile", "beluga", "meo"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "ban_hammer",
        label_vi: "Gõ đầu!",
        label_en: "Bonk!",
        label_ja: "ボンク！",
        keywords: &["bonk", "hammer", "go dau", "ban", "angry", "meo"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "vibing",
        label_vi: "Quẩy nhạc",
        label_en: "Vibing",
        label_ja: "ノリノリ",
        keywords: &[
            "vibe",
            "vibing",
            "music",
            "nhac",
            "chill",
            "headphone",
            "meo",
        ],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "loading",
        label_vi: "Đang load...",
        label_en: "Loading...",
        label_ja: "処理中...",
        keywords: &["loading", "lag", "blank", "brain", "dang load", "meo"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "rich",
        label_vi: "Đại gia",
        label_en: "Rich Cat",
        label_ja: "お金持ち",
        keywords: &["rich", "cash", "dai gia", "tien", "boss", "cool", "meo"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: CAT_MEME_PACK_ID,
        id: "dead_inside",
        label_vi: "Hết cứu",
        label_en: "Done",
        label_ja: "もう無理",
        keywords: &["dead", "tired", "het cuu", "met", "done", "ghost", "meo"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
];

/// Exact 12 Siberian Husky stickers matching shared SeaweedFS S3 assets 1:1.
pub const HUSKY_STICKERS: &[StickerSpec] = &[
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "derp",
        label_vi: "Ngáo ngơ",
        label_en: "Derp",
        label_ja: "アホ顔",
        keywords: &["derp", "husky", "ngao", "dog", "silly", "tongue"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "awoo",
        label_vi: "Gâu ù ù!",
        label_en: "Awoo!",
        label_ja: "アオーン！",
        keywords: &["awoo", "howl", "gau", "sing", "husky", "dog"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "judge",
        label_vi: "Chê nha",
        label_en: "Judging",
        label_ja: "ジト目",
        keywords: &["judge", "che", "deadpan", "bruh", "husky", "dog"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "happy",
        label_vi: "Mừng quá!",
        label_en: "Yay!",
        label_ja: "うれしい！",
        keywords: &["happy", "yay", "mung", "vui", "excited", "husky"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "shock",
        label_vi: "Cái gì cơ?!",
        label_en: "Whaaat?!",
        label_ja: "マジで！？",
        keywords: &["shock", "what", "cai gi co", "wow", "surprised", "husky"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "dramatic",
        label_vi: "Ôi trời ơi!",
        label_en: "Dramatic",
        label_ja: "オーマイガー",
        keywords: &["dramatic", "faint", "oi troi oi", "drama", "omg", "husky"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "beg",
        label_vi: "Cho miếng đi",
        label_en: "Please!",
        label_ja: "ちょうだい",
        keywords: &[
            "beg",
            "please",
            "xin",
            "cho mieng di",
            "puppy eyes",
            "husky",
        ],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "sleep",
        label_vi: "Khò khò",
        label_en: "Zzz...",
        label_ja: "ぐーぐー",
        keywords: &["sleep", "zzz", "kho kho", "ngu", "nap", "husky"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "rage",
        label_vi: "Cọc rồi nha",
        label_en: "Spicy!",
        label_ja: "おこ！",
        keywords: &["rage", "angry", "coc", "gian", "mad", "husky"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "love",
        label_vi: "Yêu lắm",
        label_en: "Love u!",
        label_ja: "だいすき",
        keywords: &["love", "heart", "yeu", "tim", "hug", "husky"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "zoomies",
        label_vi: "Chạy lẹ!",
        label_en: "Zoomies!",
        label_ja: "爆走！",
        keywords: &["zoomies", "run", "chay le", "fast", "speed", "husky"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
    StickerSpec {
        pack_id: HUSKY_PACK_ID,
        id: "ok_boss",
        label_vi: "Rõ thưa sếp",
        label_en: "Roger!",
        label_ja: "了解！",
        keywords: &["ok", "roger", "salute", "ro thua sep", "yes", "husky"],
        width: STICKER_IMAGE_WIDTH,
        height: STICKER_IMAGE_HEIGHT,
    },
];

/// All static sticker packs served by the backend.
pub const STICKER_PACKS: &[StickerPackSpec] = &[
    StickerPackSpec {
        id: CAPYBARA_PACK_ID,
        name: CAPYBARA_PACK_NAME,
        icon_sticker_id: CAPYBARA_PACK_ICON_ID,
        stickers: CAPYBARA_STICKERS,
    },
    StickerPackSpec {
        id: CAT_MEME_PACK_ID,
        name: CAT_MEME_PACK_NAME,
        icon_sticker_id: CAT_MEME_PACK_ICON_ID,
        stickers: CAT_MEME_STICKERS,
    },
    StickerPackSpec {
        id: HUSKY_PACK_ID,
        name: HUSKY_PACK_NAME,
        icon_sticker_id: HUSKY_PACK_ICON_ID,
        stickers: HUSKY_STICKERS,
    },
];

/// Resolve the canonical sticker CDN base URL (no trailing `/`), falling back to
/// `DEFAULT_STICKER_BASE_URL` when `s3_public_url` is unset or blank.
pub fn resolve_sticker_base_url(s3_public_url: Option<&str>) -> String {
    s3_public_url
        .map(|raw| raw.trim().trim_end_matches('/'))
        .filter(|trimmed| !trimmed.is_empty())
        .map(str::to_string)
        .unwrap_or_else(|| DEFAULT_STICKER_BASE_URL.to_string())
}

/// Build the canonical shared WebP URL for a sticker (`{base}/stickers/{pack_id}/{sticker_id}.webp`).
pub fn sticker_asset_url(base_url: &str, pack_id: &str, sticker_id: &str) -> String {
    let trimmed_base = base_url.trim().trim_end_matches('/');
    let effective_base = if trimmed_base.is_empty() {
        DEFAULT_STICKER_BASE_URL
    } else {
        trimmed_base
    };
    format!("{effective_base}/stickers/{pack_id}/{sticker_id}.webp")
}

/// Strictly look up `(pack_id, sticker_id)` in the static catalog (exact match).
pub fn find_sticker(pack_id: &str, sticker_id: &str) -> Option<&'static StickerSpec> {
    let pack = STICKER_PACKS.iter().find(|p| p.id == pack_id)?;
    pack.stickers.iter().find(|s| s.id == sticker_id)
}

impl StickerSpec {
    /// Convert this static catalog spec into a hydrated `ChatStickerDto` for message responses & SSE.
    pub fn to_chat_sticker_dto(self, base_url: &str) -> ChatStickerDto {
        ChatStickerDto {
            pack_id: self.pack_id,
            id: self.id,
            url: sticker_asset_url(base_url, self.pack_id, self.id),
            label: StickerLabelDto {
                vi: self.label_vi,
                en: self.label_en,
                ja: self.label_ja,
            },
            width: self.width,
            height: self.height,
        }
    }

    /// Convert this static catalog spec into a full catalog item DTO (including search `keywords`).
    pub fn to_catalog_item_dto(self, base_url: &str) -> StickerCatalogItemDto {
        StickerCatalogItemDto {
            id: self.id,
            pack_id: self.pack_id,
            url: sticker_asset_url(base_url, self.pack_id, self.id),
            label: StickerLabelDto {
                vi: self.label_vi,
                en: self.label_en,
                ja: self.label_ja,
            },
            keywords: self.keywords,
            width: self.width,
            height: self.height,
        }
    }
}

/// Hydrate a `ChatStickerDto` purely from `(pack_id, sticker_id)` and the shared base URL.
/// Returns `None` if either ID is absent or unrecognized.
pub fn hydrate_chat_sticker(
    pack_id: Option<&str>,
    sticker_id: Option<&str>,
    base_url: &str,
) -> Option<ChatStickerDto> {
    let (pack, id) = (pack_id?, sticker_id?);
    find_sticker(pack, id).map(|spec| spec.to_chat_sticker_dto(base_url))
}

/// Build the full `GET /api/chat/stickers` catalog response using `base_url`.
pub fn build_sticker_catalog_response(base_url: &str) -> StickerCatalogResponse {
    let packs = STICKER_PACKS
        .iter()
        .map(|pack| StickerPackDto {
            id: pack.id,
            name: pack.name,
            icon_url: sticker_asset_url(base_url, pack.id, pack.icon_sticker_id),
            stickers: pack
                .stickers
                .iter()
                .map(|spec| spec.to_catalog_item_dto(base_url))
                .collect(),
        })
        .collect();
    StickerCatalogResponse { packs }
}

/// Round a positive remaining duration up to whole milliseconds (at least 1 ms when non-zero).
fn duration_ceil_ms(duration: Duration) -> u64 {
    let whole_ms = duration.as_millis();
    let has_sub_ms = !duration.subsec_nanos().is_multiple_of(1_000_000);
    let rounded = if has_sub_ms {
        whole_ms.saturating_add(1)
    } else {
        whole_ms
    };
    u64::try_from(rounded).unwrap_or(u64::MAX).max(1)
}

type StickerRateLimitBuckets = HashMap<(String, String), VecDeque<Instant>>;

/// Thread-safe, in-memory per-`(user_id, conversation_id)` sticker anti-spam rate limiter.
///
/// Enforces:
/// - Minimum interval between consecutive stickers: **400 ms**
/// - Sliding burst limit: max **8 stickers per 10 seconds**
///
/// Expired entries are pruned lazily on each check.
#[derive(Debug, Clone, Default)]
pub struct StickerRateLimiter {
    buckets: Arc<Mutex<StickerRateLimitBuckets>>,
}

impl StickerRateLimiter {
    /// Create a fresh empty sticker rate limiter.
    pub fn new() -> Self {
        Self {
            buckets: Arc::new(Mutex::new(HashMap::new())),
        }
    }

    /// Check rate limits for `(user_id, conversation_id)` at `Instant::now()`.
    ///
    /// Returns `Ok(())` and records the send timestamp if permitted, or `Err(retry_after_ms)`
    /// without recording if cooldown or burst limits are exceeded.
    pub fn check_and_record(&self, user_id: &str, conversation_id: &str) -> Result<(), u64> {
        self.check_and_record_at(user_id, conversation_id, Instant::now())
    }

    /// Deterministic variant taking an explicit `now: Instant` for exact unit testing.
    pub fn check_and_record_at(
        &self,
        user_id: &str,
        conversation_id: &str,
        now: Instant,
    ) -> Result<(), u64> {
        let mut map = self
            .buckets
            .lock()
            .unwrap_or_else(|poisoned| poisoned.into_inner());

        // Lazily prune completely expired buckets when the map grows large.
        if map.len() > RATE_LIMITER_SWEEP_THRESHOLD {
            map.retain(|_, queue| {
                while let Some(&front) = queue.front() {
                    if now.saturating_duration_since(front) >= STICKER_BURST_WINDOW {
                        queue.pop_front();
                    } else {
                        break;
                    }
                }
                !queue.is_empty()
            });
        }

        let key = (user_id.to_string(), conversation_id.to_string());
        if let Some(queue) = map.get_mut(&key) {
            while let Some(&front) = queue.front() {
                if now.saturating_duration_since(front) >= STICKER_BURST_WINDOW {
                    queue.pop_front();
                } else {
                    break;
                }
            }

            let mut retry_wait: Option<Duration> = None;

            // 1. Minimum interval (400 ms) since last sticker.
            if let Some(&last) = queue.back() {
                let elapsed = now.saturating_duration_since(last);
                if elapsed < STICKER_COOLDOWN {
                    let wait = STICKER_COOLDOWN.saturating_sub(elapsed);
                    retry_wait = Some(retry_wait.map_or(wait, |prev| prev.max(wait)));
                }
            }

            // 2. Sliding burst cap (max 8 stickers per 10 seconds).
            if queue.len() >= STICKER_BURST_MAX
                && let Some(&oldest) = queue.front()
            {
                let elapsed_oldest = now.saturating_duration_since(oldest);
                if elapsed_oldest < STICKER_BURST_WINDOW {
                    let wait = STICKER_BURST_WINDOW.saturating_sub(elapsed_oldest);
                    retry_wait = Some(retry_wait.map_or(wait, |prev| prev.max(wait)));
                }
            }

            if let Some(wait) = retry_wait {
                return Err(duration_ceil_ms(wait));
            }

            queue.push_back(now);
            return Ok(());
        }

        let mut queue = VecDeque::with_capacity(STICKER_BURST_MAX);
        queue.push_back(now);
        map.insert(key, queue);
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn capybara_catalog_contains_exact_12_stickers_and_canonical_urls() {
        let base = resolve_sticker_base_url(None);
        assert_eq!(base, DEFAULT_STICKER_BASE_URL);
        assert_eq!(
            resolve_sticker_base_url(Some("  https://cdn.example.com/cnc-blog///  ")),
            "https://cdn.example.com/cnc-blog"
        );
        assert_eq!(
            resolve_sticker_base_url(Some("   ")),
            DEFAULT_STICKER_BASE_URL
        );

        let catalog = build_sticker_catalog_response(&base);
        assert_eq!(catalog.packs.len(), 3);

        let expected_packs: [(&str, &str, &str, &[&str]); 3] = [
            (
                "capybara",
                "Capybara Chill",
                "hi",
                &[
                    "hi",
                    "love",
                    "haha",
                    "coffee",
                    "ok",
                    "cry",
                    "shocked",
                    "sleepy",
                    "angry",
                    "chill",
                    "party",
                    "shy",
                    "thumbs_down",
                    "thinking",
                    "cool",
                    "hungry",
                    "sorry",
                    "working",
                    "money",
                    "mindblown",
                ],
            ),
            (
                "cat_meme",
                "Mèo Meme",
                "huh",
                &[
                    "huh",
                    "crying_thumbs_up",
                    "smug",
                    "side_eye",
                    "scream",
                    "pop_cat",
                    "polite",
                    "ban_hammer",
                    "vibing",
                    "loading",
                    "rich",
                    "dead_inside",
                ],
            ),
            (
                "husky",
                "Husky Ngáo",
                "derp",
                &[
                    "derp", "awoo", "judge", "happy", "shock", "dramatic", "beg", "sleep", "rage",
                    "love", "zoomies", "ok_boss",
                ],
            ),
        ];

        for (pack, (exp_id, exp_name, exp_icon, exp_ids)) in
            catalog.packs.iter().zip(expected_packs.iter())
        {
            assert_eq!(pack.id, *exp_id);
            assert_eq!(pack.name, *exp_name);
            assert_eq!(
                pack.icon_url,
                format!("https://s3.codeandcafe.com/cnc-blog/stickers/{exp_id}/{exp_icon}.webp")
            );
            assert_eq!(pack.stickers.len(), exp_ids.len());

            for (sticker, expected_id) in pack.stickers.iter().zip(exp_ids.iter()) {
                assert_eq!(sticker.id, *expected_id);
                assert_eq!(sticker.pack_id, *exp_id);
                assert_eq!(
                    sticker.url,
                    format!(
                        "https://s3.codeandcafe.com/cnc-blog/stickers/{exp_id}/{expected_id}.webp"
                    )
                );
                assert_eq!(sticker.width, 512);
                assert_eq!(sticker.height, 512);
                assert!(!sticker.label.vi.is_empty());
                assert!(!sticker.label.en.is_empty());
                assert!(!sticker.label.ja.is_empty());
                assert!(
                    !sticker.label.vi.contains('—') && !sticker.label.vi.contains('–'),
                    "Vietnamese label must not contain em/en dashes: {}",
                    sticker.label.vi
                );
                assert!(!sticker.keywords.is_empty());
            }
        }

        // Verify JSON casing matches frontend & mobile contract.
        let json_val = serde_json::to_value(&catalog).expect("serialize catalog");
        assert_eq!(json_val["packs"][0]["id"], "capybara");
        assert_eq!(json_val["packs"][1]["id"], "cat_meme");
        assert_eq!(json_val["packs"][2]["id"], "husky");
        assert_eq!(
            json_val["packs"][0]["iconUrl"],
            "https://s3.codeandcafe.com/cnc-blog/stickers/capybara/hi.webp"
        );
        assert_eq!(json_val["packs"][0]["stickers"][0]["packId"], "capybara");
        assert_eq!(
            json_val["packs"][0]["stickers"][0]["label"]["vi"],
            "Xin chào"
        );
        assert_eq!(json_val["packs"][0]["stickers"][0]["width"], 512);
        assert_eq!(json_val["packs"][0]["stickers"][0]["height"], 512);
    }

    #[test]
    fn find_and_hydrate_sticker_rejects_unknown_pack_or_id() {
        assert!(find_sticker("capybara", "coffee").is_some());
        assert!(find_sticker("capybara", "working").is_some());
        assert!(find_sticker("cat_meme", "huh").is_some());
        assert!(find_sticker("husky", "derp").is_some());
        assert!(find_sticker("capybara", "unknown").is_none());
        assert!(find_sticker("other-pack", "hi").is_none());
        assert!(find_sticker("CAPYBARA", "hi").is_none());
        assert!(find_sticker("capybara", "HI").is_none());

        let hydrated = hydrate_chat_sticker(
            Some("capybara"),
            Some("chill"),
            "https://s3.custom.test/bucket/",
        )
        .expect("expected valid sticker");
        assert_eq!(hydrated.pack_id, "capybara");
        assert_eq!(hydrated.id, "chill");
        assert_eq!(
            hydrated.url,
            "https://s3.custom.test/bucket/stickers/capybara/chill.webp"
        );
        assert_eq!(hydrated.label.vi, "Thư giãn");
        assert_eq!(hydrated.label.en, "Chill");
        assert_eq!(hydrated.label.ja, "まったり");
        assert_eq!(hydrated.width, 512);
        assert_eq!(hydrated.height, 512);

        assert!(hydrate_chat_sticker(Some("capybara"), None, DEFAULT_STICKER_BASE_URL).is_none());
        assert!(hydrate_chat_sticker(None, Some("hi"), DEFAULT_STICKER_BASE_URL).is_none());
        assert!(
            hydrate_chat_sticker(Some("capybara"), Some("nope"), DEFAULT_STICKER_BASE_URL)
                .is_none()
        );
    }

    #[test]
    fn rate_limiter_enforces_400ms_cooldown_and_8_per_10s_burst_with_exact_retry_after_ms() {
        let limiter = StickerRateLimiter::new();
        let t0 = Instant::now();

        // 1st sticker at t = 0 ms -> allowed.
        assert_eq!(limiter.check_and_record_at("u1", "c1", t0), Ok(()));

        // Attempt at t = 100 ms -> blocked by 400 ms cooldown (retryAfterMs = 300).
        assert_eq!(
            limiter.check_and_record_at("u1", "c1", t0 + Duration::from_millis(100)),
            Err(300)
        );

        // Attempt at t = 399 ms -> still blocked (retryAfterMs = 1).
        assert_eq!(
            limiter.check_and_record_at("u1", "c1", t0 + Duration::from_millis(399)),
            Err(1)
        );

        // 2nd through 8th stickers spaced 400 ms apart (t = 400, 800, ..., 2800 ms) -> all allowed.
        for idx in 1..STICKER_BURST_MAX {
            let ts = t0 + Duration::from_millis(400 * idx as u64);
            assert_eq!(
                limiter.check_and_record_at("u1", "c1", ts),
                Ok(()),
                "expected sticker #{} at {} ms to be allowed",
                idx + 1,
                400 * idx
            );
        }

        // 9th attempt at t = 3000 ms violates BOTH cooldown (200 ms) and burst (7000 ms).
        // Must return the larger wait (7000 ms) so the client does not retry too early!
        assert_eq!(
            limiter.check_and_record_at("u1", "c1", t0 + Duration::from_millis(3_000)),
            Err(7_000)
        );

        // 9th attempt at t = 3500 ms passes 400 ms cooldown, still blocked by 8 / 10s burst (10000 - 3500 = 6500 ms).
        assert_eq!(
            limiter.check_and_record_at("u1", "c1", t0 + Duration::from_millis(3_500)),
            Err(6_500)
        );

        // Different conversation for same user and different user in same conversation stay independent.
        assert_eq!(
            limiter.check_and_record_at("u1", "c2", t0 + Duration::from_millis(3_500)),
            Ok(())
        );
        assert_eq!(
            limiter.check_and_record_at("u2", "c1", t0 + Duration::from_millis(3_500)),
            Ok(())
        );

        // At t = 9999 ms still blocked by 1 ms.
        assert_eq!(
            limiter.check_and_record_at("u1", "c1", t0 + Duration::from_millis(9_999)),
            Err(1)
        );

        // At t = 10000 ms the 1st sticker (t = 0) expires -> 9th sticker allowed!
        assert_eq!(
            limiter.check_and_record_at("u1", "c1", t0 + Duration::from_millis(10_000)),
            Ok(())
        );

        // At t = 10399 ms both 400 ms cooldown and 2nd sticker (t = 400 ms) expiry have 1 ms left.
        assert_eq!(
            limiter.check_and_record_at("u1", "c1", t0 + Duration::from_millis(10_399)),
            Err(1)
        );

        // Next attempt at t = 10400 ms -> 2nd sticker (t = 400) expired and 400 ms cooldown passed -> allowed!
        assert_eq!(
            limiter.check_and_record_at("u1", "c1", t0 + Duration::from_millis(10_400)),
            Ok(())
        );
    }
}
