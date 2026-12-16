//! PostgreSQL `cvs` table model, schema validation, XSS defense-in-depth sanitization,
//! and parameterized JSONB persistence helpers for the "Make Your Account Your CV" (`/<username>`) feature.

use std::collections::HashSet;

use axum::http::StatusCode;
use chrono::{DateTime, Utc};
use deadpool_postgres::GenericClient;
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value, json};
use tokio_postgres::types::Json;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;
use super::format_js_iso;
use super::user::UserDoc;

/// Maximum number of creative blocks allowed per user CV.
pub const MAX_CV_BLOCKS: usize = 50;

/// Maximum number of social links allowed per user CV.
pub const MAX_SOCIAL_LINKS: usize = 20;

/// Maximum number of public CV index entries returned (XML sitemap specification limit).
pub const MAX_PUBLIC_CV_INDEX_ENTRIES: usize = 50_000;

/// Route slugs reserved by the frontend and backend that cannot resolve as public CV usernames.
pub const RESERVED_USERNAMES: &[&str] = &[
    "login",
    "create-account",
    "forgot-password",
    "about",
    "app",
    "new-post",
    "edit-post",
    "posts",
    "blogs",
    "cv-studio",
    "interviews",
    "messenger",
    "profile",
    "settings",
    "api",
    "auth",
    "brand",
    "icons",
    "images",
    "health",
    "me",
    "_next",
    "favicon.ico",
    "robots.txt",
    "sitemap.xml",
    "manifest.webmanifest",
    "manifest.json",
    "icon.png",
    "apple-icon.png",
    "opengraph-image",
    "twitter-image",
    "runtime-env.js",
];

const VALID_LAYOUTS: &[&str] = &["editorial", "split", "bento", "minimal", "apple"];
const VALID_COVER_STYLES: &[&str] = &["editorial", "aurora", "grid", "minimal", "apple_mesh"];
/// Valid CV theme presets (`"sync"` inherits the live website preset, or one of the 14 synchronized presets).
pub const VALID_CV_THEME_PRESETS: &[&str] = &[
    "sync",
    "apple-glass",
    "espresso-roast",
    "cyber-indigo",
    "matcha-zen",
    "nordic-aurora",
    "rose-noir",
    "catppuccin",
    "tokyo-night",
    "dracula",
    "gruvbox",
    "solarized",
    "kanagawa",
    "monokai-pro",
    "geist-mono",
];
/// Valid CV accent color modes (`"preset"` uses the active theme accent; `"custom"` overrides with `accentColor`).
pub const VALID_ACCENT_MODES: &[&str] = &["preset", "custom"];
/// Valid visitor light/dark polarity settings for public CV rendering.
pub const VALID_VISITOR_POLARITIES: &[&str] = &["auto", "light", "dark"];
const VALID_SPANS: &[&str] = &["full", "half"];
const VALID_STYLE_VARIANTS: &[&str] = &["default", "card", "bordered", "accent", "minimal"];
const VALID_BLOCK_TYPES: &[&str] = &[
    "rich_canvas",
    "experience",
    "projects",
    "skills",
    "education",
    "metrics",
    "gallery",
    "callout",
    "links",
    "custom_cards",
    "apple_bento",
    "impact_spotlight",
    "tech_stack",
    "quote_manifesto",
    "credentials_bar",
];

fn default_true() -> bool {
    true
}

fn default_layout() -> String {
    "editorial".to_string()
}

fn default_accent_color() -> String {
    "#6941c6".to_string()
}

fn default_cover_style() -> String {
    "aurora".to_string()
}

fn default_theme_preset() -> String {
    "sync".to_string()
}

fn default_accent_mode() -> String {
    "preset".to_string()
}

fn default_visitor_polarity() -> String {
    "auto".to_string()
}

fn default_span() -> String {
    "full".to_string()
}

fn default_style_variant() -> String {
    "card".to_string()
}

fn default_block_type() -> String {
    "rich_canvas".to_string()
}

fn default_empty_object() -> Value {
    Value::Object(Map::new())
}

/// Returns `true` if `raw` matches a reserved route segment (ASCII case-insensitive).
pub fn is_reserved_username(raw: &str) -> bool {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return true;
    }
    RESERVED_USERNAMES
        .iter()
        .any(|reserved| reserved.eq_ignore_ascii_case(trimmed))
}

/// Visual theme configuration for a user's public CV page.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CvTheme {
    #[serde(default = "default_layout")]
    pub layout: String,
    #[serde(default = "default_accent_color")]
    pub accent_color: String,
    #[serde(default = "default_cover_style")]
    pub cover_style: String,
    #[serde(default)]
    pub cover_image_url: String,
    #[serde(default = "default_true")]
    pub show_posts: bool,
    #[serde(default)]
    pub compact_mode: bool,
    #[serde(default = "default_theme_preset")]
    pub theme_preset: String,
    #[serde(default = "default_accent_mode")]
    pub accent_mode: String,
    #[serde(default = "default_visitor_polarity")]
    pub visitor_polarity: String,
}

impl Default for CvTheme {
    fn default() -> Self {
        Self {
            layout: default_layout(),
            accent_color: default_accent_color(),
            cover_style: default_cover_style(),
            cover_image_url: String::new(),
            show_posts: true,
            compact_mode: false,
            theme_preset: default_theme_preset(),
            accent_mode: default_accent_mode(),
            visitor_polarity: default_visitor_polarity(),
        }
    }
}

/// Social profile link displayed on the CV hero header.
#[derive(Debug, Clone, PartialEq, Eq, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CvSocialLink {
    #[serde(default)]
    pub id: String,
    #[serde(default)]
    pub platform: String,
    #[serde(default)]
    pub label: String,
    #[serde(default)]
    pub url: String,
}

/// Individual modular block inside the CV creative canvas.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CvBlock {
    #[serde(default)]
    pub id: String,
    #[serde(rename = "type", default = "default_block_type")]
    pub block_type: String,
    #[serde(default)]
    pub title: String,
    #[serde(default)]
    pub subtitle: String,
    #[serde(default = "default_true")]
    pub visible: bool,
    #[serde(default = "default_span")]
    pub span: String,
    #[serde(default = "default_style_variant")]
    pub style_variant: String,
    #[serde(default = "default_empty_object")]
    pub data: Value,
}

/// Complete customizable CV profile stored in PostgreSQL `cvs.profile` (`JSONB`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CvProfile {
    #[serde(default = "default_true")]
    pub is_published: bool,
    #[serde(default)]
    pub full_name: String,
    #[serde(default)]
    pub headline: String,
    #[serde(default)]
    pub tagline: String,
    #[serde(default)]
    pub bio: String,
    #[serde(default)]
    pub location: String,
    #[serde(default)]
    pub availability: String,
    #[serde(default)]
    pub avatar_url: String,
    #[serde(default)]
    pub public_email: String,
    #[serde(default)]
    pub phone: String,
    #[serde(default)]
    pub website: String,
    #[serde(default)]
    pub resume_pdf_url: String,
    #[serde(default)]
    pub theme: CvTheme,
    #[serde(default)]
    pub social_links: Vec<CvSocialLink>,
    #[serde(default)]
    pub blocks: Vec<CvBlock>,
}

/// Public-safe user metadata bundled with CV responses.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PublicUserSummary {
    pub id: Uuid,
    pub username: String,
    pub full_name: String,
    pub avatar_image_url: String,
    pub created_at: String,
}

impl PublicUserSummary {
    pub fn from_user(user: &UserDoc) -> Self {
        Self {
            id: user.id,
            username: user.username.clone(),
            full_name: user.full_name.clone(),
            avatar_image_url: user.avatar_image_url.clone().unwrap_or_default(),
            created_at: format_js_iso(user.created_at),
        }
    }
}

/// Lightweight public CV discovery entry returned by `GET /api/cv` for sitemap generation.
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PublicCvIndexEntry {
    pub username: String,
    pub updated_at: String,
}

/// API envelope returned by `GET /api/me/cv` and `GET /api/cv/{username}`.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CvEnvelopeResponse {
    pub user: PublicUserSummary,
    pub cv: CvProfile,
    pub posts: Vec<Value>,
    pub is_customized: bool,
    pub is_owner: bool,
    pub updated_at: String,
}

/// Synthesize a clean starter CV derived from `UserDoc` so `/<username>` works out of the box.
pub fn default_cv_for_user(user: &UserDoc) -> CvProfile {
    let display_name = if user.full_name.trim().is_empty() {
        user.username.clone()
    } else {
        user.full_name.clone()
    };

    CvProfile {
        is_published: true,
        full_name: display_name.clone(),
        headline: "Builder, Writer & Creator on CNC Blog".to_string(),
        tagline: format!("Personal interactive CV & digital garden of @{}", user.username),
        bio: format!(
            "Xin chào! Mình là {display_name}. Trang cá nhân này được khởi tạo tự động từ tài khoản CNC Blog — hãy mở CV Studio để tự do sáng chế bố cục, dự án, kỹ năng và nội dung theo phong cách riêng của bạn."
        ),
        location: String::new(),
        availability: "Open to connect".to_string(),
        avatar_url: user.avatar_image_url.clone().unwrap_or_default(),
        public_email: String::new(),
        phone: String::new(),
        website: String::new(),
        resume_pdf_url: String::new(),
        theme: CvTheme::default(),
        social_links: Vec::new(),
        blocks: vec![
            CvBlock {
                id: "starter-intro".to_string(),
                block_type: "rich_canvas".to_string(),
                title: "Giới thiệu & Tuyên ngôn".to_string(),
                subtitle: "Khối sáng chế tự do — bạn có thể viết câu chuyện, case study hoặc thêm hình ảnh".to_string(),
                visible: true,
                span: "full".to_string(),
                style_variant: "card".to_string(),
                data: json!({
                    "html": format!(
                        "<p>Chào mừng bạn đến với trang CV cá nhân của <strong>{}</strong>.</p><p>Tại đây mình chia sẻ hành trình nghề nghiệp, các dự án tâm huyết, kỹ năng chuyên môn và bài viết kỹ thuật trên CNC Blog.</p>",
                        escape_basic_html(&display_name)
                    )
                }),
            },
            CvBlock {
                id: "starter-skills".to_string(),
                block_type: "skills".to_string(),
                title: "Kỹ năng nổi bật".to_string(),
                subtitle: "Công nghệ & lĩnh vực chuyên môn".to_string(),
                visible: true,
                span: "full".to_string(),
                style_variant: "bordered".to_string(),
                data: json!({
                    "displayMode": "tags",
                    "groups": [
                        {
                            "id": "sg-1",
                            "category": "Core Stack",
                            "items": [
                                { "name": "TypeScript", "level": 90 },
                                { "name": "Rust", "level": 85 },
                                { "name": "System Design", "level": 80 }
                            ]
                        }
                    ]
                }),
            },
        ],
    }
}

fn escape_basic_html(s: &str) -> String {
    s.replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&quot;")
}

fn truncate_chars(s: &str, max_chars: usize) -> String {
    s.trim().chars().take(max_chars).collect()
}

fn normalize_choice(value: &str, allowed: &[&str], fallback: &str) -> String {
    let lower = value.trim().to_ascii_lowercase();
    if allowed.iter().any(|&item| item == lower) {
        lower
    } else {
        fallback.to_string()
    }
}

fn normalize_hex_color(value: &str) -> String {
    let trimmed = value.trim();
    if trimmed.len() == 7
        && trimmed.starts_with('#')
        && trimmed.bytes().skip(1).all(|b| b.is_ascii_hexdigit())
    {
        trimmed.to_ascii_lowercase()
    } else {
        default_accent_color()
    }
}

const MAX_SANITIZE_PASSES: usize = 8;

const DANGEROUS_CONTAINER_TAGS: &[&str] =
    &["script", "iframe", "object", "svg", "style", "form", "math"];

const DANGEROUS_VOID_TAGS: &[&str] = &["embed", "meta", "link", "base"];

const DANGEROUS_SCHEMES: &[&str] = &[
    "javascript:",
    "vbscript:",
    "data:text/html",
    "data:image/svg+xml",
];

/// Strict safe-scheme URL sanitizer: accepts only `http://`, `https://`, `mailto:`, `tel:`,
/// or root-relative `/` paths (excluding protocol-relative `//` and `/\`), rejecting control
/// characters and dangerous schemes (`data:*`, `javascript:`, `vbscript:`, etc.).
pub fn sanitize_url(raw: &str) -> String {
    let trimmed = truncate_chars(raw, 2048);
    if trimmed.is_empty() || trimmed.chars().any(char::is_control) {
        return String::new();
    }
    let lower = trimmed.to_ascii_lowercase();
    let allowed = lower.starts_with("http://")
        || lower.starts_with("https://")
        || lower.starts_with("mailto:")
        || lower.starts_with("tel:")
        || (trimmed.starts_with('/') && !trimmed.starts_with("//") && !trimmed.starts_with("/\\"));
    if allowed { trimmed } else { String::new() }
}

/// Strip dangerous tags, inline `on*=` event handlers, dangerous URL attributes, and obfuscated
/// URI schemes in a bounded fixed-point loop (up to 8 passes) using UTF-8-safe ASCII byte scanning.
pub fn sanitize_text_or_html(input: &str, max_chars: usize) -> String {
    let mut s: String = input.chars().take(max_chars).collect();

    for _ in 0..MAX_SANITIZE_PASSES {
        let prev = s.clone();
        for tag in DANGEROUS_CONTAINER_TAGS {
            s = strip_html_tag_blocks(&s, tag, true);
        }
        for tag in DANGEROUS_VOID_TAGS {
            s = strip_html_tag_blocks(&s, tag, false);
        }
        s = strip_inline_event_handlers(&s);
        for scheme in DANGEROUS_SCHEMES {
            s = strip_obfuscated_scheme(&s, scheme);
        }
        if s == prev {
            break;
        }
    }

    s
}

fn find_ascii_ci(haystack: &[u8], needle: &[u8]) -> Option<usize> {
    if needle.is_empty() || needle.len() > haystack.len() {
        return None;
    }
    haystack
        .windows(needle.len())
        .position(|w| w.eq_ignore_ascii_case(needle))
}

fn is_tag_name_boundary(b: u8) -> bool {
    b.is_ascii_whitespace() || matches!(b, b'>' | b'/')
}

fn strip_html_tag_blocks(input: &str, tag: &str, is_container: bool) -> String {
    let open_pat = format!("<{tag}");
    let close_pat = format!("</{tag}");
    let open_bytes = open_pat.as_bytes();
    let close_bytes = close_pat.as_bytes();
    if !open_bytes.is_ascii() {
        return input.to_string();
    }

    // 1. Strip `<tag...>` (and through `</tag[ws]*>` for container tags).
    let bytes = input.as_bytes();
    let mut stripped = String::with_capacity(input.len());
    let mut cursor = 0;

    while cursor < bytes.len() {
        let Some(rel_start) = find_ascii_ci(&bytes[cursor..], open_bytes) else {
            stripped.push_str(&input[cursor..]);
            break;
        };
        let start = cursor + rel_start;
        let after_name = start + open_bytes.len();
        if after_name < bytes.len() && !is_tag_name_boundary(bytes[after_name]) {
            stripped.push_str(&input[cursor..after_name]);
            cursor = after_name;
            continue;
        }

        stripped.push_str(&input[cursor..start]);

        let mut found_close_end: Option<usize> = None;
        if is_container {
            let mut search_from = after_name;
            while let Some(rel_close) = find_ascii_ci(&bytes[search_from..], close_bytes) {
                let close_start = search_from + rel_close;
                let mut idx = close_start + close_bytes.len();
                while idx < bytes.len() && bytes[idx].is_ascii_whitespace() {
                    idx += 1;
                }
                if idx < bytes.len() && bytes[idx] == b'>' {
                    found_close_end = Some(idx + 1);
                    break;
                }
                search_from = close_start + close_bytes.len();
            }
        }

        if let Some(end) = found_close_end {
            cursor = end;
        } else if let Some(rel_gt) = bytes[after_name..].iter().position(|&b| b == b'>') {
            cursor = after_name + rel_gt + 1;
        } else {
            cursor = bytes.len();
        }
    }

    // 2. Strip any stray closing tags (`</tag>` or `</tag   >`).
    let sbytes = stripped.as_bytes();
    let mut out = String::with_capacity(stripped.len());
    let mut pos = 0;
    while pos < sbytes.len() {
        let Some(rel_close) = find_ascii_ci(&sbytes[pos..], close_bytes) else {
            out.push_str(&stripped[pos..]);
            break;
        };
        let close_start = pos + rel_close;
        let mut idx = close_start + close_bytes.len();
        while idx < sbytes.len() && sbytes[idx].is_ascii_whitespace() {
            idx += 1;
        }
        if idx < sbytes.len() && sbytes[idx] == b'>' {
            out.push_str(&stripped[pos..close_start]);
            pos = idx + 1;
        } else {
            let next = close_start + close_bytes.len();
            out.push_str(&stripped[pos..next]);
            pos = next;
        }
    }

    out
}

fn find_tag_end(bytes: &[u8], lt_pos: usize) -> usize {
    let mut i = lt_pos + 1;
    let mut quote: Option<u8> = None;
    while i < bytes.len() {
        let b = bytes[i];
        match quote {
            Some(q) => {
                if b == q {
                    quote = None;
                }
            }
            None => {
                if b == b'"' || b == b'\'' {
                    quote = Some(b);
                } else if b == b'>' {
                    return i + 1;
                }
            }
        }
        i += 1;
    }
    bytes.len()
}

fn is_html_url_attr(attr_name: &[u8]) -> bool {
    attr_name.eq_ignore_ascii_case(b"href")
        || attr_name.eq_ignore_ascii_case(b"src")
        || attr_name.eq_ignore_ascii_case(b"xlink:href")
        || attr_name.eq_ignore_ascii_case(b"action")
        || attr_name.eq_ignore_ascii_case(b"formaction")
        || attr_name.eq_ignore_ascii_case(b"poster")
        || attr_name.eq_ignore_ascii_case(b"background")
}

fn decode_basic_html_entities(raw: &str) -> String {
    let bytes = raw.as_bytes();
    let mut out = String::with_capacity(raw.len());
    let mut i = 0;

    while i < bytes.len() {
        if bytes[i] == b'&'
            && let Some(rest) = raw.get(i..)
        {
            if rest.len() >= 7 && rest.as_bytes()[..7].eq_ignore_ascii_case(b"&colon;") {
                out.push(':');
                i += 7;
                continue;
            }
            if rest.len() >= 5 && rest.as_bytes()[..5].eq_ignore_ascii_case(b"&tab;") {
                out.push('\t');
                i += 5;
                continue;
            }
            if rest.len() >= 9 && rest.as_bytes()[..9].eq_ignore_ascii_case(b"&newline;") {
                out.push('\n');
                i += 9;
                continue;
            }
            if rest.len() >= 5 && rest.as_bytes()[..5].eq_ignore_ascii_case(b"&amp;") {
                out.push('&');
                i += 5;
                continue;
            }
            if let Some(num_rest) = rest.strip_prefix("&#") {
                let (is_hex, digits_slice) = if let Some(h) = num_rest
                    .strip_prefix('x')
                    .or_else(|| num_rest.strip_prefix('X'))
                {
                    (true, h)
                } else {
                    (false, num_rest)
                };
                let digit_count = digits_slice
                    .bytes()
                    .take(8)
                    .take_while(|b| {
                        if is_hex {
                            b.is_ascii_hexdigit()
                        } else {
                            b.is_ascii_digit()
                        }
                    })
                    .count();
                if digit_count > 0
                    && let Some(digits) = digits_slice.get(..digit_count)
                    && let Ok(code) = u32::from_str_radix(digits, if is_hex { 16 } else { 10 })
                    && let Some(ch) = char::from_u32(code)
                {
                    out.push(ch);
                    let mut advance = 2 + usize::from(is_hex) + digit_count;
                    if bytes.get(i + advance) == Some(&b';') {
                        advance += 1;
                    }
                    i += advance;
                    continue;
                }
            }
        }

        if let Some(ch) = raw.get(i..).and_then(|s| s.chars().next()) {
            out.push(ch);
            i += ch.len_utf8();
        } else {
            break;
        }
    }

    out
}

fn is_dangerous_html_url_value(raw_val: &str) -> bool {
    let unquoted = if (raw_val.starts_with('"') && raw_val.ends_with('"') && raw_val.len() >= 2)
        || (raw_val.starts_with('\'') && raw_val.ends_with('\'') && raw_val.len() >= 2)
    {
        &raw_val[1..raw_val.len() - 1]
    } else {
        raw_val
    };
    let decoded = decode_basic_html_entities(unquoted);
    let compact: String = decoded
        .chars()
        .filter(|c| !c.is_whitespace() && !c.is_control())
        .map(|c| c.to_ascii_lowercase())
        .collect();
    compact.starts_with("javascript:")
        || compact.starts_with("vbscript:")
        || compact.starts_with("data:")
}

fn strip_event_handlers_in_tag(tag: &str) -> String {
    let bytes = tag.as_bytes();
    if bytes.len() < 3 || bytes[0] != b'<' || bytes[1] == b'/' || bytes[1] == b'!' {
        return tag.to_string();
    }

    let has_closing_gt = bytes.last() == Some(&b'>');
    let body_end = if has_closing_gt {
        bytes.len() - 1
    } else {
        bytes.len()
    };

    let mut i = 1;
    while i < body_end && !bytes[i].is_ascii_whitespace() && bytes[i] != b'/' {
        i += 1;
    }
    let mut out = String::with_capacity(tag.len());
    out.push_str(&tag[..i]);

    while i < body_end {
        let sep_start = i;
        while i < body_end && (bytes[i].is_ascii_whitespace() || bytes[i] == b'/') {
            i += 1;
        }
        let sep_end = i;
        if i >= body_end {
            out.push_str(&tag[sep_start..sep_end]);
            break;
        }

        let name_start = i;
        while i < body_end
            && !bytes[i].is_ascii_whitespace()
            && !matches!(bytes[i], b'=' | b'/' | b'"' | b'\'')
        {
            i += 1;
        }
        let name_end = i;
        if name_start == name_end {
            // bytes[i] is an ASCII punctuation byte (`=`, `"`, or `'`), so `..=i` is a valid UTF-8 boundary.
            out.push_str(&tag[sep_start..=i]);
            i += 1;
            continue;
        }

        let mut look = i;
        while look < body_end && bytes[look].is_ascii_whitespace() {
            look += 1;
        }

        let has_eq = look < body_end && bytes[look] == b'=';
        let mut val_start = name_end;
        let attr_end = if has_eq {
            let mut val_idx = look + 1;
            while val_idx < body_end && bytes[val_idx].is_ascii_whitespace() {
                val_idx += 1;
            }
            val_start = val_idx;
            if val_idx < body_end && (bytes[val_idx] == b'"' || bytes[val_idx] == b'\'') {
                let q = bytes[val_idx];
                val_idx += 1;
                while val_idx < body_end && bytes[val_idx] != q {
                    val_idx += 1;
                }
                if val_idx < body_end {
                    val_idx += 1;
                }
            } else {
                while val_idx < body_end && !bytes[val_idx].is_ascii_whitespace() {
                    val_idx += 1;
                }
            }
            val_idx
        } else {
            name_end
        };

        let attr_name = &bytes[name_start..name_end];
        let val_slice = tag.get(val_start..attr_end).unwrap_or("");
        let is_event_handler =
            has_eq && attr_name.len() >= 3 && attr_name[..2].eq_ignore_ascii_case(b"on");
        let is_bad_url_attr =
            has_eq && is_html_url_attr(attr_name) && is_dangerous_html_url_value(val_slice);
        let is_srcdoc = attr_name.eq_ignore_ascii_case(b"srcdoc");

        if !is_event_handler && !is_bad_url_attr && !is_srcdoc {
            if sep_start == sep_end && !out.ends_with(|c: char| c.is_ascii_whitespace() || c == '<')
            {
                out.push(' ');
            }
            out.push_str(&tag[sep_start..attr_end]);
        }
        i = attr_end;
    }

    if has_closing_gt {
        out.push('>');
    }
    out
}

fn strip_inline_event_handlers(input: &str) -> String {
    let bytes = input.as_bytes();
    let mut out = String::with_capacity(input.len());
    let mut cursor = 0;

    while cursor < bytes.len() {
        let Some(rel_lt) = bytes[cursor..].iter().position(|&b| b == b'<') else {
            out.push_str(&input[cursor..]);
            break;
        };
        let lt_pos = cursor + rel_lt;
        out.push_str(&input[cursor..lt_pos]);

        let tag_end = find_tag_end(bytes, lt_pos);
        out.push_str(&strip_event_handlers_in_tag(&input[lt_pos..tag_end]));
        cursor = tag_end;
    }

    out
}

fn match_obfuscated_scheme_at(bytes: &[u8], start: usize, scheme: &[u8]) -> Option<usize> {
    if scheme.is_empty() || !bytes.get(start)?.eq_ignore_ascii_case(&scheme[0]) {
        return None;
    }

    let mut pos = start + 1;
    for &expected in &scheme[1..] {
        while pos < bytes.len()
            && (bytes[pos].is_ascii_whitespace() || bytes[pos].is_ascii_control())
        {
            pos += 1;
        }
        if expected == b':' {
            let rem = &bytes[pos..];
            if rem.len() >= 7 && rem[..7].eq_ignore_ascii_case(b"&colon;") {
                pos += 7;
                continue;
            }
            if rem.len() >= 5 && rem[..5].eq_ignore_ascii_case(b"&#58;") {
                pos += 5;
                continue;
            }
            if rem.len() >= 6 && rem[..6].eq_ignore_ascii_case(b"&#x3a;") {
                pos += 6;
                continue;
            }
        }
        if !bytes.get(pos)?.eq_ignore_ascii_case(&expected) {
            return None;
        }
        pos += 1;
    }

    Some(pos)
}

fn strip_obfuscated_scheme(input: &str, scheme: &str) -> String {
    let scheme_bytes = scheme.as_bytes();
    if scheme_bytes.is_empty() || !scheme_bytes.is_ascii() {
        return input.to_string();
    }
    let bytes = input.as_bytes();
    let mut out = String::with_capacity(input.len());
    let mut cursor = 0;
    let mut i = 0;

    while i < bytes.len() {
        if let Some(end) = match_obfuscated_scheme_at(bytes, i, scheme_bytes) {
            out.push_str(&input[cursor..i]);
            i = end;
            cursor = end;
        } else {
            i += 1;
        }
    }
    out.push_str(&input[cursor..]);
    out
}

fn sanitize_json_value(val: Value, depth: usize) -> Value {
    if depth > 10 {
        return Value::Null;
    }
    match val {
        Value::String(s) => Value::String(sanitize_text_or_html(&s, 200_000)),
        Value::Array(items) => Value::Array(
            items
                .into_iter()
                .take(100)
                .map(|item| sanitize_json_value(item, depth + 1))
                .collect(),
        ),
        Value::Object(map) => {
            let mut clean = Map::with_capacity(map.len().min(64));
            for (k, v) in map.into_iter().take(64) {
                let clean_key = truncate_chars(&k, 64);
                let lower_key = clean_key.to_ascii_lowercase();
                let is_url_key = lower_key.ends_with("url")
                    || lower_key == "link"
                    || lower_key.ends_with("href");
                let clean_val = if is_url_key {
                    match v {
                        Value::String(s) => Value::String(sanitize_url(&s)),
                        other => sanitize_json_value(other, depth + 1),
                    }
                } else {
                    sanitize_json_value(v, depth + 1)
                };
                clean.insert(clean_key, clean_val);
            }
            Value::Object(clean)
        }
        other => other,
    }
}

/// Validate and sanitize an incoming `CvProfile` payload prior to PostgreSQL persistence.
pub fn sanitize_and_validate_cv(
    mut input: CvProfile,
    fallback_user: &UserDoc,
) -> Result<CvProfile, AppError> {
    if input.blocks.len() > MAX_CV_BLOCKS {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("CV cannot exceed {MAX_CV_BLOCKS} blocks"),
        ));
    }

    if input.social_links.len() > MAX_SOCIAL_LINKS {
        input.social_links.truncate(MAX_SOCIAL_LINKS);
    }

    input.full_name = truncate_chars(&input.full_name, 120);
    if input.full_name.is_empty() {
        input.full_name = if fallback_user.full_name.trim().is_empty() {
            fallback_user.username.clone()
        } else {
            fallback_user.full_name.clone()
        };
    }
    input.headline = truncate_chars(&input.headline, 200);
    input.tagline = truncate_chars(&input.tagline, 280);
    input.bio = sanitize_text_or_html(&input.bio, 4000).trim().to_string();
    input.location = truncate_chars(&input.location, 120);
    input.availability = truncate_chars(&input.availability, 120);
    input.avatar_url = sanitize_url(&input.avatar_url);
    input.public_email = truncate_chars(&input.public_email, 160);
    input.phone = truncate_chars(&input.phone, 60);
    input.website = sanitize_url(&input.website);
    input.resume_pdf_url = sanitize_url(&input.resume_pdf_url);

    input.theme.layout = normalize_choice(&input.theme.layout, VALID_LAYOUTS, "editorial");
    input.theme.accent_color = normalize_hex_color(&input.theme.accent_color);
    input.theme.cover_style =
        normalize_choice(&input.theme.cover_style, VALID_COVER_STYLES, "aurora");
    input.theme.cover_image_url = sanitize_url(&input.theme.cover_image_url);
    input.theme.theme_preset =
        normalize_choice(&input.theme.theme_preset, VALID_CV_THEME_PRESETS, "sync");
    input.theme.accent_mode =
        normalize_choice(&input.theme.accent_mode, VALID_ACCENT_MODES, "preset");
    input.theme.visitor_polarity = normalize_choice(
        &input.theme.visitor_polarity,
        VALID_VISITOR_POLARITIES,
        "auto",
    );

    for (idx, link) in input.social_links.iter_mut().enumerate() {
        if link.id.trim().is_empty() {
            link.id = format!("social-{}", idx + 1);
        } else {
            link.id = truncate_chars(&link.id, 64);
        }
        link.platform = truncate_chars(&link.platform, 40);
        link.label = truncate_chars(&link.label, 80);
        link.url = sanitize_url(&link.url);
    }
    input
        .social_links
        .retain(|link| !link.url.is_empty() || !link.label.is_empty());

    for (idx, block) in input.blocks.iter_mut().enumerate() {
        if block.id.trim().is_empty() {
            block.id = format!("block-{}", idx + 1);
        } else {
            block.id = truncate_chars(&block.id, 64);
        }
        block.block_type = normalize_choice(&block.block_type, VALID_BLOCK_TYPES, "rich_canvas");
        block.title = truncate_chars(&block.title, 160);
        block.subtitle = truncate_chars(&block.subtitle, 280);
        block.span = normalize_choice(&block.span, VALID_SPANS, "full");
        block.style_variant = normalize_choice(&block.style_variant, VALID_STYLE_VARIANTS, "card");
        block.data = sanitize_json_value(block.data.clone(), 0);
        if !block.data.is_object() {
            block.data = default_empty_object();
        }
    }

    Ok(input)
}

/// Filter and map raw `(username, is_published, updated_at)` candidates into public sitemap-safe
/// [`PublicCvIndexEntry`] items, excluding unpublished CVs, blank/whitespace usernames, reserved
/// route segments (ASCII case-insensitive), and duplicate trimmed usernames, capped at `max_entries`.
pub fn filter_public_cv_index_entries<I>(
    candidates: I,
    max_entries: usize,
) -> Vec<PublicCvIndexEntry>
where
    I: IntoIterator<Item = (String, bool, DateTime<Utc>)>,
{
    let mut out = Vec::new();
    let mut seen = HashSet::new();
    for (raw_username, is_published, updated_at) in candidates {
        if out.len() >= max_entries {
            break;
        }
        if !is_published {
            continue;
        }
        let trimmed = raw_username.trim();
        if trimmed.is_empty() || is_reserved_username(trimmed) {
            continue;
        }
        let username = trimmed.to_string();
        if !seen.insert(username.clone()) {
            continue;
        }
        out.push(PublicCvIndexEntry {
            username,
            updated_at: format_js_iso(updated_at),
        });
    }
    out
}

/// List active users whose CV is published (`COALESCE(c.is_published, TRUE) = TRUE`),
/// excluding blank and reserved usernames, ordered by `COALESCE(c.updated_at, u.updated_at, u.created_at) DESC`
/// and capped at [`MAX_PUBLIC_CV_INDEX_ENTRIES`] (`50_000`).
///
/// Selects only `username` and `updated_at` — never emails, phones, or private fields.
pub async fn list_published_cv_index(pool: &PgPool) -> Result<Vec<PublicCvIndexEntry>, AppError> {
    let client = pool.get().await?;
    let reserved: Vec<String> = RESERVED_USERNAMES
        .iter()
        .map(|slug| slug.to_ascii_lowercase())
        .collect();
    let limit = i64::try_from(MAX_PUBLIC_CV_INDEX_ENTRIES).unwrap_or(50_000);
    let rows = client
        .query(
            "SELECT BTRIM(u.username) AS username, \
                    COALESCE(c.updated_at, u.updated_at, u.created_at) AS updated_at \
             FROM users u \
             LEFT JOIN cvs c ON c.user_id = u.id \
             WHERE BTRIM(u.username) <> '' \
               AND COALESCE(c.is_published, TRUE) = TRUE \
               AND LOWER(BTRIM(u.username)) <> ALL($1) \
             ORDER BY COALESCE(c.updated_at, u.updated_at, u.created_at) DESC, \
                      LOWER(BTRIM(u.username)) ASC \
             LIMIT $2",
            &[&reserved, &limit],
        )
        .await?;

    let mut candidates = Vec::with_capacity(rows.len());
    for row in rows {
        let username: String = row.try_get("username")?;
        let updated_at: DateTime<Utc> = row.try_get("updated_at")?;
        candidates.push((username, true, updated_at));
    }

    Ok(filter_public_cv_index_entries(
        candidates,
        MAX_PUBLIC_CV_INDEX_ENTRIES,
    ))
}

/// Load a user's customized CV from PostgreSQL `cvs`, falling back to `default_cv_for_user`.
/// Returns `(cv_profile, is_customized, updated_at_iso)`.
pub async fn load_cv_for_user(
    pool: &PgPool,
    user: &UserDoc,
) -> Result<(CvProfile, bool, String), AppError> {
    let client = pool.get().await?;
    let row = client
        .query_opt(
            "SELECT profile, updated_at FROM cvs WHERE user_id = $1",
            &[&user.id],
        )
        .await?;

    if let Some(row) = row {
        let raw_profile: Json<Value> = row.try_get("profile")?;
        let updated_at: DateTime<Utc> = row.try_get("updated_at").unwrap_or(user.updated_at);
        let profile = serde_json::from_value::<CvProfile>(raw_profile.0)
            .unwrap_or_else(|_| default_cv_for_user(user));
        Ok((profile, true, format_js_iso(updated_at)))
    } else {
        Ok((
            default_cv_for_user(user),
            false,
            format_js_iso(user.updated_at),
        ))
    }
}

/// Upsert a user's sanitized `CvProfile` into PostgreSQL `cvs` using an existing pooled client
/// or transaction and return the stored `updated_at`.
pub async fn upsert_cv_for_user_client(
    client: &impl GenericClient,
    user: &UserDoc,
    profile: &CvProfile,
) -> Result<DateTime<Utc>, AppError> {
    let profile_val = serde_json::to_value(profile)
        .map_err(|e| AppError::Internal(format!("failed to serialize CV profile: {e}")))?;
    let profile_json = Json(profile_val);
    let username_lower = user.username.to_ascii_lowercase();

    let row = client
        .query_one(
            "INSERT INTO cvs ( \
                user_id, username, username_lower, is_published, profile, created_at, updated_at \
             ) VALUES ($1, $2, $3, $4, $5, NOW(), NOW()) \
             ON CONFLICT (user_id) DO UPDATE SET \
                 username = EXCLUDED.username, \
                 username_lower = EXCLUDED.username_lower, \
                 is_published = EXCLUDED.is_published, \
                 profile = EXCLUDED.profile, \
                 updated_at = NOW() \
             RETURNING updated_at",
            &[
                &user.id,
                &user.username,
                &username_lower,
                &profile.is_published,
                &profile_json,
            ],
        )
        .await?;

    let updated_at: DateTime<Utc> = row.try_get("updated_at")?;
    Ok(updated_at)
}

/// Upsert a user's sanitized `CvProfile` into PostgreSQL `cvs` and return the stored `updated_at`.
#[allow(dead_code)]
pub async fn upsert_cv_for_user(
    pool: &PgPool,
    user: &UserDoc,
    profile: &CvProfile,
) -> Result<DateTime<Utc>, AppError> {
    let client = pool.get().await?;
    upsert_cv_for_user_client(&client, user, profile).await
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_user() -> UserDoc {
        let ts = DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        UserDoc {
            id: Uuid::from_u128(42),
            username: "alex.rivera".to_string(),
            email: "alex.rivera@example.com".to_string(),
            password: None,
            full_name: "Alex Rivera".to_string(),
            date_of_birth: None,
            avatar_image_url: Some("https://example.com/avatars/alex.png".into()),
            auth_provider: Some("local".to_string()),
            auth_provider_id: None,
            is_sso_user: false,
            last_seen_at: None,
            created_at: ts,
            updated_at: ts,
            version: 0,
        }
    }

    #[test]
    fn reserved_username_detection_is_case_insensitive() {
        assert!(is_reserved_username("login"));
        assert!(is_reserved_username("CV-STUDIO"));
        assert!(is_reserved_username("Me"));
        assert!(is_reserved_username("   "));
        for slug in [
            "manifest.webmanifest",
            "MANIFEST.WEBMANIFEST",
            "manifest.json",
            "Manifest.Json",
            "icon.png",
            "ICON.PNG",
            "apple-icon.png",
            "Apple-Icon.Png",
            "opengraph-image",
            "OPENGRAPH-IMAGE",
            "twitter-image",
            "Twitter-Image",
            "messenger",
            "  MESSENGER  ",
            "runtime-env.js",
            "RUNTIME-ENV.JS",
            "brand",
            "BRAND",
            "icons",
            "Icons",
        ] {
            assert!(
                is_reserved_username(slug),
                "expected reserved slug {slug:?} to be rejected"
            );
        }
        assert!(!is_reserved_username("alex.rivera"));
        assert!(!is_reserved_username("jane.doe"));
        assert!(!is_reserved_username("maya.chen"));
    }

    #[test]
    fn public_cv_index_entry_serializes_with_camel_case_keys() {
        let entry = PublicCvIndexEntry {
            username: "alex.rivera".to_string(),
            updated_at: "2025-12-02T16:59:26.000Z".to_string(),
        };
        let encoded = serde_json::to_value(&entry).ok();
        assert_eq!(
            encoded,
            Some(json!({
                "username": "alex.rivera",
                "updatedAt": "2025-12-02T16:59:26.000Z"
            }))
        );
    }

    #[test]
    fn filter_public_cv_index_entries_excludes_unpublished_reserved_blank_duplicates_and_caps() {
        assert_eq!(MAX_PUBLIC_CV_INDEX_ENTRIES, 50_000);
        let ts1 =
            DateTime::from_timestamp_millis(1_764_694_766_000).unwrap_or(DateTime::UNIX_EPOCH);
        let ts2 =
            DateTime::from_timestamp_millis(1_764_694_800_123).unwrap_or(DateTime::UNIX_EPOCH);
        let ts3 =
            DateTime::from_timestamp_millis(1_764_694_900_000).unwrap_or(DateTime::UNIX_EPOCH);

        let candidates = vec![
            ("alex.rivera".to_string(), true, ts3),
            ("private.user".to_string(), false, ts3),
            ("   ".to_string(), true, ts3),
            ("".to_string(), true, ts3),
            ("manifest.webmanifest".to_string(), true, ts3),
            ("OPENGRAPH-IMAGE".to_string(), true, ts3),
            ("Messenger".to_string(), true, ts3),
            ("  runtime-env.js  ".to_string(), true, ts3),
            ("apple-icon.png".to_string(), true, ts3),
            ("brand".to_string(), true, ts3),
            ("ICONS".to_string(), true, ts3),
            ("  alex.rivera  ".to_string(), true, ts1),
            ("  maya.chen  ".to_string(), true, ts2),
            ("sam.taylor".to_string(), true, ts1),
        ];

        let filtered = filter_public_cv_index_entries(candidates.clone(), 10);
        assert_eq!(
            filtered,
            vec![
                PublicCvIndexEntry {
                    username: "alex.rivera".to_string(),
                    updated_at: "2025-12-02T17:01:40.000Z".to_string(),
                },
                PublicCvIndexEntry {
                    username: "maya.chen".to_string(),
                    updated_at: "2025-12-02T17:00:00.123Z".to_string(),
                },
                PublicCvIndexEntry {
                    username: "sam.taylor".to_string(),
                    updated_at: "2025-12-02T16:59:26.000Z".to_string(),
                },
            ]
        );

        let capped = filter_public_cv_index_entries(candidates, 2);
        assert_eq!(capped.len(), 2);
        assert_eq!(capped[0].username, "alex.rivera");
        assert_eq!(capped[1].username, "maya.chen");
    }

    #[test]
    fn sanitize_and_validate_strips_xss_and_enforces_limits() {
        let user = sample_user();
        let mut cv = default_cv_for_user(&user);
        cv.theme.layout = "INVALID".to_string();
        cv.theme.accent_color = "red".to_string();
        cv.website = "javascript:alert(1)".to_string();
        cv.blocks.push(CvBlock {
            id: "xss-test".to_string(),
            block_type: "rich_canvas".to_string(),
            title: "Custom".to_string(),
            subtitle: String::new(),
            visible: true,
            span: "half".to_string(),
            style_variant: "accent".to_string(),
            data: json!({
                "html": "<p>Hello</p><script>alert('xss')</script><a href=\"javascript:evil()\">click</a>",
                "linkUrl": "javascript:alert(2)"
            }),
        });

        let cleaned = sanitize_and_validate_cv(cv, &user).ok();
        assert!(cleaned.is_some());
        if let Some(clean) = cleaned {
            assert_eq!(clean.theme.layout, "editorial");
            assert_eq!(clean.theme.accent_color, "#6941c6");
            assert_eq!(clean.website, "");
            if let Some(last) = clean.blocks.last() {
                let html = last
                    .data
                    .get("html")
                    .and_then(Value::as_str)
                    .unwrap_or_default();
                assert!(!html.to_ascii_lowercase().contains("<script"));
                assert!(!html.to_ascii_lowercase().contains("javascript:"));
                assert_eq!(last.data.get("linkUrl").and_then(Value::as_str), Some(""));
            }
        }

        // Enforce MAX_CV_BLOCKS limit
        let mut too_many = default_cv_for_user(&user);
        too_many.blocks = (0..=MAX_CV_BLOCKS)
            .map(|i| CvBlock {
                id: format!("b-{i}"),
                block_type: "rich_canvas".to_string(),
                title: "Block".to_string(),
                subtitle: String::new(),
                visible: true,
                span: "full".to_string(),
                style_variant: "card".to_string(),
                data: json!({ "html": "<p>ok</p>" }),
            })
            .collect();
        assert!(sanitize_and_validate_cv(too_many, &user).is_err());
    }

    #[test]
    fn json_round_trip_preserves_cv_profile_and_blocks() {
        let user = sample_user();
        let mut cv = default_cv_for_user(&user);
        cv.theme.layout = "bento".to_string();
        cv.theme.accent_color = "#026aa2".to_string();

        let serialized = serde_json::to_value(&cv).ok();
        assert!(serialized.is_some());
        if let Some(json_val) = serialized {
            let decoded = serde_json::from_value::<CvProfile>(json_val).ok();
            assert!(decoded.is_some());
            if let Some(decoded) = decoded {
                assert_eq!(decoded, cv);
                assert_eq!(decoded.theme.layout, "bento");
                assert_eq!(decoded.theme.accent_color, "#026aa2");
                assert_eq!(decoded.blocks.len(), 2);
            }
        }
    }

    #[test]
    fn sanitize_url_enforces_strict_safe_scheme_allowlist() {
        assert_eq!(
            sanitize_url("https://example.com/cv?tab=1"),
            "https://example.com/cv?tab=1"
        );
        assert_eq!(
            sanitize_url("HTTP://localhost:3001/images/1.png"),
            "HTTP://localhost:3001/images/1.png"
        );
        assert_eq!(
            sanitize_url("mailto:hi@example.com"),
            "mailto:hi@example.com"
        );
        assert_eq!(sanitize_url("tel:+84901234567"), "tel:+84901234567");
        assert_eq!(sanitize_url("/images/avatar.png"), "/images/avatar.png");

        // Reject protocol-relative, data:, javascript:, vbscript:, control chars, and unknown schemes.
        assert_eq!(sanitize_url("//evil.example/xss"), "");
        assert_eq!(sanitize_url("/\\evil.example/xss"), "");
        assert_eq!(sanitize_url("data:image/svg+xml,<svg onload=alert(1)>"), "");
        assert_eq!(sanitize_url("data:text/html,<script>alert(1)</script>"), "");
        assert_eq!(sanitize_url("javascript:alert(1)"), "");
        assert_eq!(sanitize_url("java\tscript:alert(1)"), "");
        assert_eq!(sanitize_url("vbscript:msgbox(1)"), "");
        assert_eq!(sanitize_url("ftp://files.example.com/a.pdf"), "");
        assert_eq!(sanitize_url("https://example.com/\nheader"), "");
    }

    #[test]
    fn sanitize_text_or_html_neutralizes_xss_bypass_vectors_and_preserves_unicode() {
        // Explicit audit vectors from #91:
        let img_onerror = sanitize_text_or_html("<img src=x onerror=alert(1)>", 10_000);
        assert!(!img_onerror.to_ascii_lowercase().contains("onerror="));
        assert!(img_onerror.contains("<img src=x>"));

        let svg_slash = sanitize_text_or_html("<svg/onload=alert(1)>", 10_000);
        assert!(!svg_slash.to_ascii_lowercase().contains("<svg"));
        assert!(!svg_slash.to_ascii_lowercase().contains("onload="));

        let nested_iframe_script = sanitize_text_or_html(
            "<scr<iframe></iframe>ipt>alert(1)</scr<iframe></iframe>ipt>",
            10_000,
        );
        assert!(
            !nested_iframe_script
                .to_ascii_lowercase()
                .contains("<script")
        );
        assert!(
            !nested_iframe_script
                .to_ascii_lowercase()
                .contains("alert(1)")
        );

        let data_svg = sanitize_text_or_html(
            "<a href=\"data:image/svg+xml,<svg onload=alert(1)>\">click</a>",
            10_000,
        );
        assert!(!data_svg.to_ascii_lowercase().contains("data:image/svg+xml"));
        assert!(!data_svg.to_ascii_lowercase().contains("<svg"));
        assert!(!data_svg.to_ascii_lowercase().contains("onload="));

        // Multi-byte UTF-8 (Vietnamese + Turkish İ + emoji) with <style>, <svg>, <math>, <form>,
        // <meta>, <link>, <base>, obfuscated schemes, closing-tag whitespace, and inline on*= handlers.
        let payload = concat!(
            "<p title=\"Tiếng Việt İ 🚀\" class=\"lead\" onerror=\"alert(1)\">Xin chào İ! Focus on=something</p>",
            "<style>body { display: none; }</STYLE >",
            "<svg onload=\"evil()\"><circle r=\"5\"/></svg>",
            "<math><mtext>formula</mtext></math>",
            "<form action=\"/submit\"><input/></form>",
            "<meta http-equiv=\"refresh\" content=\"0;url=javascript:alert(1)\">",
            "<link rel=\"stylesheet\" href=\"https://evil.example/a.css\">",
            "<base href=\"https://evil.example/\">",
            "<script>alert(2)</script   >",
            "<img src=\"https://example.com/a.png\" ONCLICK='steal()' onmouseover=bad() alt=\"Ảnh\">",
            "<img/onload=alert(3)>",
            "<a href=\"j&#x61;vascript:alert(4)\" data-action=\"/submit\">go</a>",
            "JaVa\t\nScRiPt :alert(5) javascript&colon;alert(6)"
        );
        let clean = sanitize_text_or_html(payload, 10_000);
        let lower = clean.to_ascii_lowercase();

        assert!(clean.contains("Xin chào İ! Focus on=something"));
        assert!(clean.contains("title=\"Tiếng Việt İ 🚀\""));
        assert!(clean.contains("alt=\"Ảnh\""));
        assert!(clean.contains("data-action=\"/submit\""));
        for forbidden in [
            "<script",
            "</script",
            "<style",
            "<svg",
            "<math",
            "<form",
            "<meta",
            "<link",
            "<base",
            "onerror=",
            "onclick=",
            "onmouseover=",
            "onload=",
            "javascript:",
            "javascript&colon;",
        ] {
            assert!(
                !lower.contains(forbidden),
                "expected '{forbidden}' stripped from: {clean}"
            );
        }
    }

    #[test]
    fn apple_layout_and_apple_mesh_cover_style_are_preserved() {
        let user = sample_user();
        let mut cv = default_cv_for_user(&user);
        cv.theme.layout = "  APPLE  ".to_string();
        cv.theme.cover_style = " Apple_Mesh ".to_string();
        cv.theme.accent_color = "#0071E3".to_string();

        let cleaned = sanitize_and_validate_cv(cv, &user).ok();
        assert!(cleaned.is_some());
        if let Some(clean) = cleaned {
            assert_eq!(clean.theme.layout, "apple");
            assert_eq!(clean.theme.cover_style, "apple_mesh");
            assert_eq!(clean.theme.accent_color, "#0071e3");

            let serialized = serde_json::to_value(&clean).ok();
            assert!(serialized.is_some());
            if let Some(val) = serialized {
                assert_eq!(val["theme"]["layout"], json!("apple"));
                assert_eq!(val["theme"]["coverStyle"], json!("apple_mesh"));
            }
        }

        // Backward compatibility: all legacy layouts and cover styles remain valid.
        for layout in ["editorial", "split", "bento", "minimal", "apple"] {
            let mut legacy = default_cv_for_user(&user);
            legacy.theme.layout = layout.to_string();
            let result = sanitize_and_validate_cv(legacy, &user).ok();
            assert_eq!(
                result.map(|c| c.theme.layout),
                Some(layout.to_string()),
                "layout '{layout}' should be preserved"
            );
        }
        for cover in ["editorial", "aurora", "grid", "minimal", "apple_mesh"] {
            let mut legacy = default_cv_for_user(&user);
            legacy.theme.cover_style = cover.to_string();
            let result = sanitize_and_validate_cv(legacy, &user).ok();
            assert_eq!(
                result.map(|c| c.theme.cover_style),
                Some(cover.to_string()),
                "coverStyle '{cover}' should be preserved"
            );
        }
    }

    #[test]
    fn apple_modular_blocks_are_accepted_and_sanitized() {
        let user = sample_user();
        let mut cv = default_cv_for_user(&user);
        cv.theme.layout = "apple".to_string();
        cv.theme.cover_style = "apple_mesh".to_string();
        cv.blocks = vec![
            CvBlock {
                id: "b-apple-bento".to_string(),
                block_type: "apple_bento".to_string(),
                title: "Keynote Highlights".to_string(),
                subtitle: "Core strengths at a glance".to_string(),
                visible: true,
                span: "full".to_string(),
                style_variant: "card".to_string(),
                data: json!({
                    "items": [
                        {
                            "id": "ab-1",
                            "eyebrow": "Architecture",
                            "title": "Low-Latency Systems",
                            "metric": "99.98%",
                            "description": "Sub-10ms APIs<script>alert('bento')</script> with zero downtime",
                            "size": "wide",
                            "tone": "accent",
                            "icon": "cpu",
                            "badge": "Core",
                            "url": "https://example.com/systems",
                            "link": "javascript:alert(1)",
                            "href": "/architecture"
                        }
                    ]
                }),
            },
            CvBlock {
                id: "b-impact-spotlight".to_string(),
                block_type: "impact_spotlight".to_string(),
                title: "Flagship Case Studies".to_string(),
                subtitle: "Challenge to measurable outcome".to_string(),
                visible: true,
                span: "full".to_string(),
                style_variant: "card".to_string(),
                data: json!({
                    "items": [
                        {
                            "id": "is-1",
                            "eyebrow": "Platform Migration",
                            "title": "Realtime Edge Pipeline",
                            "subtitle": "Global ingestion fabric",
                            "role": "Staff Engineer",
                            "period": "2024 - Present",
                            "challenge": "Legacy bottlenecks<script>evil()</script> at peak load",
                            "architecture": "Rust + PostgreSQL streaming workers",
                            "outcome": "Reduced p95 latency by 72% across regions",
                            "metrics": [
                                { "value": "72%", "label": "Lower p95" },
                                { "value": "4x", "label": "Throughput" }
                            ],
                            "techStack": ["Rust", "TypeScript", "PostgreSQL"],
                            "liveUrl": "https://demo.example.com/pipeline",
                            "repoUrl": "javascript:alert('repo')",
                            "imageUrl": "https://cdn.example.com/case-study.png"
                        },
                        {
                            "id": "is-2",
                            "eyebrow": "Security",
                            "title": "Zero-Trust Gateway",
                            "subtitle": "Token verification layer",
                            "role": "Lead Engineer",
                            "period": "2023 - 2024",
                            "challenge": "Strict edge validation",
                            "architecture": "Stateless signed token filter",
                            "outcome": "Zero unauthorized requests",
                            "metrics": [
                                { "value": "0", "label": "Incidents" }
                            ],
                            "techStack": ["Rust", "TLS"],
                            "liveUrl": "data:text/html,<script>alert(1)</script>",
                            "repoUrl": "https://github.com/example-org/gateway",
                            "imageUrl": "/images/gateway.png"
                        }
                    ]
                }),
            },
            CvBlock {
                id: "b-tech-stack".to_string(),
                block_type: "tech_stack".to_string(),
                title: "Tech Specs Ecosystem".to_string(),
                subtitle: "Daily engineering toolkit".to_string(),
                visible: true,
                span: "full".to_string(),
                style_variant: "bordered".to_string(),
                data: json!({
                    "columns": 3,
                    "groups": [
                        {
                            "id": "ts-1",
                            "category": "Systems & Backend",
                            "summary": "High-throughput services<img src=x onerror=alert(1)>",
                            "items": [
                                { "name": "Rust", "tier": "core", "note": "Production APIs" },
                                { "name": "PostgreSQL", "tier": "proficient", "note": "javascript:void(0) JSONB indexing" }
                            ]
                        }
                    ]
                }),
            },
            CvBlock {
                id: "b-quote-manifesto".to_string(),
                block_type: "quote_manifesto".to_string(),
                title: "Engineering Philosophy".to_string(),
                subtitle: String::new(),
                visible: true,
                span: "full".to_string(),
                style_variant: "minimal".to_string(),
                data: json!({
                    "eyebrow": "Principle",
                    "quote": "Simplicity is the ultimate sophistication.<script>steal()</script>",
                    "author": "Alex Rivera",
                    "role": "Principal Engineer",
                    "align": "center"
                }),
            },
            CvBlock {
                id: "b-credentials-bar".to_string(),
                block_type: "credentials_bar".to_string(),
                title: "Education, Languages & Awards".to_string(),
                subtitle: "Verified credentials".to_string(),
                visible: true,
                span: "full".to_string(),
                style_variant: "card".to_string(),
                data: json!({
                    "items": [
                        {
                            "id": "cb-1",
                            "kind": "education",
                            "title": "B.S. Computer Science",
                            "organization": "Example Institute of Technology",
                            "period": "2016 - 2020",
                            "detail": "Distributed systems honors<svg/onload=alert(1)>",
                            "url": "https://certs.example.com/degree/42"
                        },
                        {
                            "id": "cb-2",
                            "kind": "language",
                            "title": "English",
                            "organization": "Professional Working",
                            "period": "Fluent",
                            "detail": "Technical writing & architecture reviews",
                            "proficiency": 5,
                            "href": "javascript:alert('cred')"
                        }
                    ]
                }),
            },
        ];

        let cleaned = sanitize_and_validate_cv(cv, &user).ok();
        assert!(cleaned.is_some());
        let Some(clean) = cleaned else {
            return;
        };

        let expected_types = [
            "apple_bento",
            "impact_spotlight",
            "tech_stack",
            "quote_manifesto",
            "credentials_bar",
        ];
        assert_eq!(clean.blocks.len(), expected_types.len());
        for (block, expected_type) in clean.blocks.iter().zip(expected_types) {
            assert_eq!(
                block.block_type, expected_type,
                "block type '{expected_type}' must be preserved, not rewritten to rich_canvas"
            );
        }

        // 1. apple_bento: text preserved & sanitized, safe URLs kept, javascript: cleared
        let bento_item = &clean.blocks[0].data["items"][0];
        let bento_desc = bento_item["description"].as_str().unwrap_or_default();
        assert!(bento_desc.contains("Sub-10ms APIs"));
        assert!(bento_desc.contains("with zero downtime"));
        assert!(!bento_desc.to_ascii_lowercase().contains("<script"));
        assert_eq!(
            bento_item["url"].as_str(),
            Some("https://example.com/systems")
        );
        assert_eq!(bento_item["link"].as_str(), Some(""));
        assert_eq!(bento_item["href"].as_str(), Some("/architecture"));

        // 2. impact_spotlight: nested metrics/techStack preserved, safe URLs kept, unsafe cleared
        let spot_1 = &clean.blocks[1].data["items"][0];
        let challenge = spot_1["challenge"].as_str().unwrap_or_default();
        assert!(challenge.contains("Legacy bottlenecks"));
        assert!(!challenge.to_ascii_lowercase().contains("<script"));
        assert_eq!(spot_1["metrics"][0]["value"].as_str(), Some("72%"));
        assert_eq!(spot_1["metrics"][1]["label"].as_str(), Some("Throughput"));
        assert_eq!(
            spot_1["techStack"],
            json!(["Rust", "TypeScript", "PostgreSQL"])
        );
        assert_eq!(
            spot_1["liveUrl"].as_str(),
            Some("https://demo.example.com/pipeline")
        );
        assert_eq!(spot_1["repoUrl"].as_str(), Some(""));
        assert_eq!(
            spot_1["imageUrl"].as_str(),
            Some("https://cdn.example.com/case-study.png")
        );

        let spot_2 = &clean.blocks[1].data["items"][1];
        assert_eq!(spot_2["liveUrl"].as_str(), Some(""));
        assert_eq!(
            spot_2["repoUrl"].as_str(),
            Some("https://github.com/example-org/gateway")
        );
        assert_eq!(spot_2["imageUrl"].as_str(), Some("/images/gateway.png"));

        // 3. tech_stack: columns numeric preserved, nested groups/items sanitized
        assert_eq!(clean.blocks[2].data["columns"], json!(3));
        let ts_group = &clean.blocks[2].data["groups"][0];
        let ts_summary = ts_group["summary"].as_str().unwrap_or_default();
        assert!(ts_summary.contains("High-throughput services"));
        assert!(!ts_summary.to_ascii_lowercase().contains("onerror="));
        assert_eq!(ts_group["items"][0]["name"].as_str(), Some("Rust"));
        assert_eq!(ts_group["items"][0]["tier"].as_str(), Some("core"));
        let ts_note = ts_group["items"][1]["note"].as_str().unwrap_or_default();
        assert!(ts_note.contains("JSONB indexing"));
        assert!(!ts_note.to_ascii_lowercase().contains("javascript:"));

        // 4. quote_manifesto: quote text preserved & <script> stripped
        let quote = clean.blocks[3].data["quote"].as_str().unwrap_or_default();
        assert_eq!(quote, "Simplicity is the ultimate sophistication.");
        assert_eq!(clean.blocks[3].data["align"].as_str(), Some("center"));

        // 5. credentials_bar: nested items, numeric proficiency, safe url preserved, unsafe stripped
        let cred_1 = &clean.blocks[4].data["items"][0];
        let cred_detail = cred_1["detail"].as_str().unwrap_or_default();
        assert!(cred_detail.contains("Distributed systems honors"));
        assert!(!cred_detail.to_ascii_lowercase().contains("<svg"));
        assert!(!cred_detail.to_ascii_lowercase().contains("onload="));
        assert_eq!(
            cred_1["url"].as_str(),
            Some("https://certs.example.com/degree/42")
        );

        let cred_2 = &clean.blocks[4].data["items"][1];
        assert_eq!(cred_2["proficiency"], json!(5));
        assert_eq!(cred_2["href"].as_str(), Some(""));
    }

    #[test]
    fn synchronized_theme_presets_accent_modes_and_polarities_round_trip() {
        let user = sample_user();

        let expected_presets = [
            "sync",
            "apple-glass",
            "espresso-roast",
            "cyber-indigo",
            "matcha-zen",
            "nordic-aurora",
            "rose-noir",
            "catppuccin",
            "tokyo-night",
            "dracula",
            "gruvbox",
            "solarized",
            "kanagawa",
            "monokai-pro",
            "geist-mono",
        ];
        assert_eq!(VALID_CV_THEME_PRESETS, &expected_presets);
        assert_eq!(VALID_CV_THEME_PRESETS.len(), 15);
        assert_eq!(VALID_ACCENT_MODES, &["preset", "custom"]);
        assert_eq!(VALID_VISITOR_POLARITIES, &["auto", "light", "dark"]);

        for preset in expected_presets {
            let mut cv = default_cv_for_user(&user);
            cv.theme.theme_preset = format!("  {}  ", preset.to_ascii_uppercase());
            cv.theme.accent_mode = "preset".to_string();
            cv.theme.accent_color = String::new();
            cv.theme.visitor_polarity = "auto".to_string();

            let cleaned = sanitize_and_validate_cv(cv, &user).ok();
            assert!(cleaned.is_some(), "preset '{preset}' should validate");
            let Some(clean) = cleaned else {
                continue;
            };
            assert_eq!(
                clean.theme.theme_preset, preset,
                "preset '{preset}' must normalize and persist cleanly"
            );
            assert_eq!(clean.theme.accent_mode, "preset");
            assert_eq!(clean.theme.accent_color, "#6941c6");
            assert_eq!(clean.theme.visitor_polarity, "auto");

            let serialized = serde_json::to_value(&clean).ok();
            assert!(serialized.is_some());
            if let Some(val) = serialized {
                assert_eq!(val["theme"]["themePreset"], json!(preset));
                assert_eq!(val["theme"]["accentMode"], json!("preset"));
                assert_eq!(val["theme"]["visitorPolarity"], json!("auto"));

                let decoded = serde_json::from_value::<CvProfile>(val).ok();
                assert_eq!(decoded, Some(clean));
            }
        }

        for mode in ["preset", "custom"] {
            for polarity in ["auto", "light", "dark"] {
                let mut cv = default_cv_for_user(&user);
                cv.theme.theme_preset = "tokyo-night".to_string();
                cv.theme.accent_mode = format!(" {} ", mode.to_ascii_uppercase());
                cv.theme.visitor_polarity = format!(" {} ", polarity.to_ascii_uppercase());
                cv.theme.accent_color = "#7AA2F7".to_string();

                let cleaned = sanitize_and_validate_cv(cv, &user).ok();
                assert!(cleaned.is_some());
                if let Some(clean) = cleaned {
                    assert_eq!(clean.theme.theme_preset, "tokyo-night");
                    assert_eq!(clean.theme.accent_mode, mode);
                    assert_eq!(clean.theme.visitor_polarity, polarity);
                    assert_eq!(clean.theme.accent_color, "#7aa2f7");
                }
            }
        }
    }

    #[test]
    fn unknown_or_injected_theme_sync_fields_fall_back_safely() {
        let user = sample_user();

        let bad_presets = [
            "",
            "   ",
            "unknown-theme",
            "monokai",
            "apple_glass",
            "<script>alert(1)</script>",
            "dracula; color: red",
            "../geist-mono",
        ];
        for bad in bad_presets {
            let mut cv = default_cv_for_user(&user);
            cv.theme.theme_preset = bad.to_string();
            cv.theme.accent_mode = "javascript:alert(1)".to_string();
            cv.theme.visitor_polarity = "sepia\" onclick=\"evil()".to_string();
            cv.theme.accent_color = "url(javascript:alert(1))".to_string();

            let cleaned = sanitize_and_validate_cv(cv, &user).ok();
            assert!(cleaned.is_some());
            if let Some(clean) = cleaned {
                assert_eq!(
                    clean.theme.theme_preset, "sync",
                    "invalid preset '{bad}' must fall back to 'sync'"
                );
                assert_eq!(clean.theme.accent_mode, "preset");
                assert_eq!(clean.theme.visitor_polarity, "auto");
                assert_eq!(clean.theme.accent_color, "#6941c6");
            }
        }
    }

    #[test]
    fn legacy_cv_theme_json_deserializes_with_backward_compatible_defaults() {
        // Legacy CvTheme JSONB object stored before themePreset / accentMode / visitorPolarity existed.
        let legacy_theme_json = json!({
            "layout": "apple",
            "accentColor": "#0071e3",
            "coverStyle": "apple_mesh",
            "coverImageUrl": "https://cdn.example.com/cover.png",
            "showPosts": false,
            "compactMode": true
        });

        let decoded_theme = serde_json::from_value::<CvTheme>(legacy_theme_json).ok();
        assert_eq!(
            decoded_theme,
            Some(CvTheme {
                layout: "apple".to_string(),
                accent_color: "#0071e3".to_string(),
                cover_style: "apple_mesh".to_string(),
                cover_image_url: "https://cdn.example.com/cover.png".to_string(),
                show_posts: false,
                compact_mode: true,
                theme_preset: "sync".to_string(),
                accent_mode: "preset".to_string(),
                visitor_polarity: "auto".to_string(),
            })
        );

        // Full legacy CvProfile JSONB row deserialization + default CvTheme check.
        let legacy_profile_json = json!({
            "isPublished": true,
            "fullName": "Alex Rivera",
            "headline": "Staff Engineer",
            "theme": {
                "layout": "bento",
                "accentColor": "#c11574",
                "coverStyle": "aurora",
                "coverImageUrl": "",
                "showPosts": true,
                "compactMode": false
            },
            "socialLinks": [],
            "blocks": []
        });

        let decoded_profile = serde_json::from_value::<CvProfile>(legacy_profile_json).ok();
        assert!(decoded_profile.is_some());
        if let Some(profile) = decoded_profile {
            assert_eq!(profile.theme.layout, "bento");
            assert_eq!(profile.theme.accent_color, "#c11574");
            assert_eq!(profile.theme.theme_preset, "sync");
            assert_eq!(profile.theme.accent_mode, "preset");
            assert_eq!(profile.theme.visitor_polarity, "auto");
        }

        let default_theme = CvTheme::default();
        assert_eq!(default_theme.theme_preset, "sync");
        assert_eq!(default_theme.accent_mode, "preset");
        assert_eq!(default_theme.visitor_polarity, "auto");
    }
}
