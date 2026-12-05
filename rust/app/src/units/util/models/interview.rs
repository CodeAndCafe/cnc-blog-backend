//! PostgreSQL `interviews` table model, validation/XSS sanitization, anonymous privacy masking,
//! and parameterized SQL repository helpers for the members-only Interview Experience hub.

use axum::http::StatusCode;
use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use tokio_postgres::Row;
use tokio_postgres::types::Json;
use util_rs::port::format_slug_str;
use uuid::Uuid;

use super::super::db::PgPool;
use super::super::error::AppError;
use super::cv::{sanitize_text_or_html, sanitize_url};
use super::format_js_iso;

const MAX_QUESTIONS: usize = 30;
const MAX_TAGS: usize = 12;

const VALID_DIFFICULTIES: &[&str] = &["Easy", "Medium", "Hard"];
const VALID_OUTCOMES: &[&str] = &["Offer", "Passed", "Pending", "Rejected"];
const VALID_LEVELS: &[&str] = &[
    "Intern",
    "Fresher",
    "Junior",
    "Mid-Level",
    "Senior",
    "Staff / Lead",
    "Manager",
];

const SELECT_COLUMNS: &str = "id, user_id, author_username, author_full_name, \
    author_avatar_url, is_anonymous, company, role, level, location, interview_date, \
    difficulty, outcome, rounds_summary, questions, content, tips, salary_range, tags, \
    slug, helpful_user_ids, deleted, created_at, updated_at";

/// Single Q&A entry shared inside an interview experience post.
#[derive(Debug, Clone, PartialEq, Eq, Default, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct InterviewQuestionItem {
    #[serde(default)]
    pub question: String,
    #[serde(default)]
    pub answer_hint: String,
}

/// Author metadata exposed to authenticated viewers (masked when `is_anonymous == true`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct InterviewAuthorView {
    pub username: String,
    pub full_name: String,
    pub avatar_url: String,
    pub is_anonymous: bool,
}

/// Persistent row inside the PostgreSQL `interviews` table.
#[derive(Debug, Clone)]
pub struct InterviewDoc {
    pub id: Uuid,
    pub user_id: Option<Uuid>,
    pub author_username: String,
    pub author_full_name: String,
    pub author_avatar_url: String,
    pub is_anonymous: bool,
    pub company: String,
    pub role: String,
    pub level: String,
    pub location: String,
    pub interview_date: String,
    pub difficulty: String,
    pub outcome: String,
    pub rounds_summary: String,
    pub questions: Vec<InterviewQuestionItem>,
    pub content: String,
    pub tips: String,
    pub salary_range: String,
    pub tags: Vec<String>,
    pub slug: String,
    pub helpful_user_ids: Vec<Uuid>,
    pub deleted: bool,
    pub created_at: DateTime<Utc>,
    pub updated_at: DateTime<Utc>,
}

/// Public-to-members JSON view of an interview experience.
#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct InterviewViewJson {
    pub id: Uuid,
    pub author: InterviewAuthorView,
    pub company: String,
    pub role: String,
    pub level: String,
    pub location: String,
    pub interview_date: String,
    pub difficulty: String,
    pub outcome: String,
    pub rounds_summary: String,
    pub questions: Vec<InterviewQuestionItem>,
    pub content: String,
    pub tips: String,
    pub salary_range: String,
    pub tags: Vec<String>,
    pub slug: String,
    pub helpful_count: usize,
    pub has_marked_helpful: bool,
    pub is_owner: bool,
    pub created_at: String,
    pub updated_at: String,
}

/// Incoming JSON payload for creating or updating an interview experience.
#[derive(Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct CreateInterviewInput {
    #[serde(default)]
    pub company: String,
    #[serde(default)]
    pub role: String,
    #[serde(default)]
    pub level: String,
    #[serde(default)]
    pub location: String,
    #[serde(default)]
    pub interview_date: String,
    #[serde(default)]
    pub difficulty: String,
    #[serde(default)]
    pub outcome: String,
    #[serde(default)]
    pub rounds_summary: String,
    #[serde(default)]
    pub questions: Vec<InterviewQuestionItem>,
    #[serde(default)]
    pub content: String,
    #[serde(default)]
    pub tips: String,
    #[serde(default)]
    pub salary_range: String,
    #[serde(default)]
    pub tags: Vec<String>,
    #[serde(default)]
    pub is_anonymous: bool,
}

/// Sanitized & validated payload ready for PostgreSQL `INSERT` / `UPDATE`.
#[derive(Debug, Clone)]
pub struct ValidatedInterviewInput {
    pub company: String,
    pub role: String,
    pub level: String,
    pub location: String,
    pub interview_date: String,
    pub difficulty: String,
    pub outcome: String,
    pub rounds_summary: String,
    pub questions: Vec<InterviewQuestionItem>,
    pub content: String,
    pub tips: String,
    pub salary_range: String,
    pub tags: Vec<String>,
    pub is_anonymous: bool,
}

fn truncate_trimmed(raw: &str, max_chars: usize) -> String {
    raw.trim().chars().take(max_chars).collect()
}

fn normalize_canonical(raw: &str, allowed: &[&str], fallback: &str) -> String {
    let trimmed = raw.trim();
    allowed
        .iter()
        .find(|&&item| item.eq_ignore_ascii_case(trimmed))
        .copied()
        .unwrap_or(fallback)
        .to_string()
}

/// Validate required fields, normalize enums, and sanitize rich HTML / text fields against XSS.
pub fn validate_and_sanitize_input(
    input: CreateInterviewInput,
) -> Result<ValidatedInterviewInput, AppError> {
    let company = truncate_trimmed(&input.company, 140);
    let role = truncate_trimmed(&input.role, 160);
    let content = sanitize_text_or_html(&input.content, 100_000)
        .trim()
        .to_string();

    if company.is_empty() || role.is_empty() || content.is_empty() {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "Company, role, and experience content are mandatory!".to_string(),
        ));
    }

    let level = normalize_canonical(&input.level, VALID_LEVELS, "Mid-Level");
    let difficulty = normalize_canonical(&input.difficulty, VALID_DIFFICULTIES, "Medium");
    let outcome = normalize_canonical(&input.outcome, VALID_OUTCOMES, "Offer");
    let location = truncate_trimmed(&input.location, 120);
    let interview_date = truncate_trimmed(&input.interview_date, 40);
    let rounds_summary = sanitize_text_or_html(&input.rounds_summary, 2_000)
        .trim()
        .to_string();
    let tips = sanitize_text_or_html(&input.tips, 6_000).trim().to_string();
    let salary_range = truncate_trimmed(&input.salary_range, 100);

    let mut questions = Vec::with_capacity(input.questions.len().min(MAX_QUESTIONS));
    for q in input.questions.into_iter().take(MAX_QUESTIONS) {
        let question = sanitize_text_or_html(&q.question, 1_000).trim().to_string();
        let answer_hint = sanitize_text_or_html(&q.answer_hint, 3_000)
            .trim()
            .to_string();
        if !question.is_empty() {
            questions.push(InterviewQuestionItem {
                question,
                answer_hint,
            });
        }
    }

    let mut tags: Vec<String> = Vec::with_capacity(input.tags.len().min(MAX_TAGS));
    for raw_tag in input.tags {
        let tag = truncate_trimmed(&raw_tag, 40);
        if !tag.is_empty() && !tags.iter().any(|t| t.eq_ignore_ascii_case(&tag)) {
            tags.push(tag);
            if tags.len() >= MAX_TAGS {
                break;
            }
        }
    }

    Ok(ValidatedInterviewInput {
        company,
        role,
        level,
        location,
        interview_date,
        difficulty,
        outcome,
        rounds_summary,
        questions,
        content,
        tips,
        salary_range,
        tags,
        is_anonymous: input.is_anonymous,
    })
}

impl InterviewDoc {
    /// Decode a PostgreSQL `interviews` row into an `InterviewDoc`.
    pub fn from_row(row: &Row) -> Self {
        let questions_json = row
            .try_get::<_, Json<Vec<InterviewQuestionItem>>>("questions")
            .map(|j| j.0)
            .unwrap_or_default();

        Self {
            id: row.try_get("id").unwrap_or_else(|_| Uuid::nil()),
            user_id: row.try_get("user_id").ok().flatten(),
            author_username: row.try_get("author_username").unwrap_or_default(),
            author_full_name: row.try_get("author_full_name").unwrap_or_default(),
            author_avatar_url: row.try_get("author_avatar_url").unwrap_or_default(),
            is_anonymous: row.try_get("is_anonymous").unwrap_or(false),
            company: row.try_get("company").unwrap_or_default(),
            role: row.try_get("role").unwrap_or_default(),
            level: row
                .try_get("level")
                .unwrap_or_else(|_| "Mid-Level".to_string()),
            location: row.try_get("location").unwrap_or_default(),
            interview_date: row.try_get("interview_date").unwrap_or_default(),
            difficulty: row
                .try_get("difficulty")
                .unwrap_or_else(|_| "Medium".to_string()),
            outcome: row
                .try_get("outcome")
                .unwrap_or_else(|_| "Offer".to_string()),
            rounds_summary: row.try_get("rounds_summary").unwrap_or_default(),
            questions: questions_json,
            content: row.try_get("content").unwrap_or_default(),
            tips: row.try_get("tips").unwrap_or_default(),
            salary_range: row.try_get("salary_range").unwrap_or_default(),
            tags: row.try_get("tags").unwrap_or_default(),
            slug: row.try_get("slug").unwrap_or_default(),
            helpful_user_ids: row.try_get("helpful_user_ids").unwrap_or_default(),
            deleted: row.try_get("deleted").unwrap_or(false),
            created_at: row.try_get("created_at").unwrap_or_else(|_| Utc::now()),
            updated_at: row.try_get("updated_at").unwrap_or_else(|_| Utc::now()),
        }
    }

    /// Build a viewer-aware JSON DTO, strictly masking anonymous author identity.
    pub fn to_view_json(&self, viewer_user_id: Uuid) -> InterviewViewJson {
        let is_owner = self.user_id == Some(viewer_user_id);
        let has_marked_helpful = self.helpful_user_ids.contains(&viewer_user_id);
        let author = if self.is_anonymous {
            InterviewAuthorView {
                username: String::new(),
                full_name: "Thành viên ẩn danh".to_string(),
                avatar_url: String::new(),
                is_anonymous: true,
            }
        } else {
            let display_name = if self.author_full_name.trim().is_empty() {
                self.author_username.clone()
            } else {
                self.author_full_name.clone()
            };
            InterviewAuthorView {
                username: self.author_username.clone(),
                full_name: display_name,
                avatar_url: sanitize_url(&self.author_avatar_url),
                is_anonymous: false,
            }
        };

        InterviewViewJson {
            id: self.id,
            author,
            company: self.company.clone(),
            role: self.role.clone(),
            level: self.level.clone(),
            location: self.location.clone(),
            interview_date: self.interview_date.clone(),
            difficulty: self.difficulty.clone(),
            outcome: self.outcome.clone(),
            rounds_summary: self.rounds_summary.clone(),
            questions: self.questions.clone(),
            content: self.content.clone(),
            tips: self.tips.clone(),
            salary_range: self.salary_range.clone(),
            tags: self.tags.clone(),
            slug: self.slug.clone(),
            helpful_count: self.helpful_user_ids.len(),
            has_marked_helpful,
            is_owner,
            created_at: format_js_iso(self.created_at),
            updated_at: format_js_iso(self.updated_at),
        }
    }

    /// Fetch all active (non-deleted) interview experiences ordered newest first.
    pub async fn list_active(pool: &PgPool) -> Result<Vec<Self>, AppError> {
        let client = pool.get().await?;
        let sql = format!(
            "SELECT {SELECT_COLUMNS} FROM interviews \
             WHERE deleted = FALSE \
             ORDER BY created_at DESC, id DESC"
        );
        let rows = client.query(&sql, &[]).await?;
        Ok(rows.iter().map(Self::from_row).collect())
    }

    /// Find an active interview experience by UUID `id`, exact `slug`, or normalized slug.
    pub async fn find_active_by_id_or_slug(
        pool: &PgPool,
        raw: &str,
    ) -> Result<Option<Self>, AppError> {
        let trimmed = raw.trim();
        if trimmed.is_empty() {
            return Ok(None);
        }
        let parsed_uuid: Option<Uuid> = Uuid::parse_str(trimmed).ok();
        let formatted_slug = format_slug_str(trimmed);

        let client = pool.get().await?;
        let sql = format!(
            "SELECT {SELECT_COLUMNS} FROM interviews \
             WHERE deleted = FALSE \
               AND (($1::UUID IS NOT NULL AND id = $1) OR slug = $2 OR slug = $3) \
             LIMIT 1"
        );
        let row = client
            .query_opt(&sql, &[&parsed_uuid, &trimmed, &formatted_slug])
            .await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Insert a new interview experience into PostgreSQL.
    pub async fn insert(&self, pool: &PgPool) -> Result<(), AppError> {
        let client = pool.get().await?;
        let questions_json = Json(&self.questions);
        client
            .execute(
                "INSERT INTO interviews ( \
                    id, user_id, author_username, author_full_name, author_avatar_url, \
                    is_anonymous, company, role, level, location, interview_date, difficulty, outcome, \
                    rounds_summary, questions, content, tips, salary_range, tags, slug, helpful_user_ids, \
                    deleted, created_at, updated_at \
                 ) VALUES ( \
                    $1, $2, $3, $4, $5, \
                    $6, $7, $8, $9, $10, $11, $12, $13, \
                    $14, $15, $16, $17, $18, $19, $20, $21, \
                    $22, $23, $24 \
                 )",
                &[
                    &self.id,
                    &self.user_id,
                    &self.author_username,
                    &self.author_full_name,
                    &self.author_avatar_url,
                    &self.is_anonymous,
                    &self.company,
                    &self.role,
                    &self.level,
                    &self.location,
                    &self.interview_date,
                    &self.difficulty,
                    &self.outcome,
                    &self.rounds_summary,
                    &questions_json,
                    &self.content,
                    &self.tips,
                    &self.salary_range,
                    &self.tags,
                    &self.slug,
                    &self.helpful_user_ids,
                    &self.deleted,
                    &self.created_at,
                    &self.updated_at,
                ],
            )
            .await?;
        Ok(())
    }

    /// Update an active interview experience by UUID `id` and return the updated record.
    pub async fn update_by_id(
        pool: &PgPool,
        id: Uuid,
        valid: &ValidatedInterviewInput,
    ) -> Result<Option<Self>, AppError> {
        let client = pool.get().await?;
        let questions_json = Json(&valid.questions);
        let sql = format!(
            "UPDATE interviews SET \
                is_anonymous = $2, company = $3, role = $4, level = $5, location = $6, \
                interview_date = $7, difficulty = $8, outcome = $9, rounds_summary = $10, \
                questions = $11, content = $12, tips = $13, salary_range = $14, tags = $15, \
                updated_at = NOW() \
             WHERE id = $1 AND deleted = FALSE \
             RETURNING {SELECT_COLUMNS}"
        );
        let row = client
            .query_opt(
                &sql,
                &[
                    &id,
                    &valid.is_anonymous,
                    &valid.company,
                    &valid.role,
                    &valid.level,
                    &valid.location,
                    &valid.interview_date,
                    &valid.difficulty,
                    &valid.outcome,
                    &valid.rounds_summary,
                    &questions_json,
                    &valid.content,
                    &valid.tips,
                    &valid.salary_range,
                    &valid.tags,
                ],
            )
            .await?;
        Ok(row.as_ref().map(Self::from_row))
    }

    /// Soft-delete an active interview experience by UUID `id`.
    pub async fn soft_delete_by_id(pool: &PgPool, id: Uuid) -> Result<u64, AppError> {
        let client = pool.get().await?;
        let affected = client
            .execute(
                "UPDATE interviews SET deleted = TRUE, updated_at = NOW() \
                 WHERE id = $1 AND deleted = FALSE",
                &[&id],
            )
            .await?;
        Ok(affected)
    }

    /// Atomically toggle `user_id` inside `helpful_user_ids` and return `(helpful_count, has_marked_helpful)`.
    pub async fn toggle_helpful(
        pool: &PgPool,
        id: Uuid,
        user_id: Uuid,
    ) -> Result<Option<(usize, bool)>, AppError> {
        let client = pool.get().await?;
        let row = client
            .query_opt(
                "UPDATE interviews SET \
                    helpful_user_ids = CASE \
                        WHEN $2 = ANY(helpful_user_ids) THEN array_remove(helpful_user_ids, $2) \
                        ELSE array_append(helpful_user_ids, $2) \
                    END \
                 WHERE id = $1 AND deleted = FALSE \
                 RETURNING helpful_user_ids",
                &[&id, &user_id],
            )
            .await?;
        let Some(row) = row else {
            return Ok(None);
        };
        let ids: Vec<Uuid> = row.try_get(0).unwrap_or_default();
        let has_marked = ids.contains(&user_id);
        Ok(Some((ids.len(), has_marked)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn sample_doc(is_anonymous: bool) -> InterviewDoc {
        let now = Utc::now();
        InterviewDoc {
            id: Uuid::from_u128(999),
            user_id: Some(Uuid::from_u128(7)),
            author_username: "hieulm".to_string(),
            author_full_name: "Hiếu Lương Minh".to_string(),
            author_avatar_url: "https://example.com/avatar.png".to_string(),
            is_anonymous,
            company: "CNC Studio".to_string(),
            role: "Rust Engineer".to_string(),
            level: "Senior".to_string(),
            location: "Hà Nội".to_string(),
            interview_date: "2026-12".to_string(),
            difficulty: "Hard".to_string(),
            outcome: "Offer".to_string(),
            rounds_summary: "3 rounds".to_string(),
            questions: vec![InterviewQuestionItem {
                question: "Explain lifetimes".to_string(),
                answer_hint: "Borrow checker regions".to_string(),
            }],
            content: "<p>Great process</p>".to_string(),
            tips: "Practice async Rust".to_string(),
            salary_range: "50M+".to_string(),
            tags: vec!["Rust".to_string()],
            slug: "cnc-studio-rust-engineer-a1b2c3d4".to_string(),
            helpful_user_ids: vec![Uuid::from_u128(1), Uuid::from_u128(7)],
            deleted: false,
            created_at: now,
            updated_at: now,
        }
    }

    #[test]
    fn anonymous_interview_masks_author_while_preserving_ownership() {
        let anon_doc = sample_doc(true);
        let owner_view = anon_doc.to_view_json(Uuid::from_u128(7));
        assert!(owner_view.is_owner);
        assert!(owner_view.has_marked_helpful);
        assert_eq!(owner_view.helpful_count, 2);
        assert!(owner_view.author.is_anonymous);
        assert_eq!(owner_view.author.username, "");
        assert_eq!(owner_view.author.full_name, "Thành viên ẩn danh");
        assert_eq!(owner_view.author.avatar_url, "");

        let other_view = anon_doc.to_view_json(Uuid::from_u128(42));
        assert!(!other_view.is_owner);
        assert!(!other_view.has_marked_helpful);
        assert_eq!(other_view.author.username, "");

        let public_doc = sample_doc(false);
        let public_view = public_doc.to_view_json(Uuid::from_u128(42));
        assert!(!public_view.author.is_anonymous);
        assert_eq!(public_view.author.username, "hieulm");
        assert_eq!(public_view.author.full_name, "Hiếu Lương Minh");
    }

    #[test]
    fn validate_and_sanitize_enforces_required_fields_and_strips_xss() {
        let missing = validate_and_sanitize_input(CreateInterviewInput {
            company: "   ".to_string(),
            role: "Dev".to_string(),
            content: "Details".to_string(),
            ..CreateInterviewInput::default()
        });
        assert!(missing.is_err());

        let valid = validate_and_sanitize_input(CreateInterviewInput {
            company: "  TechCorp  ".to_string(),
            role: "  Rust Dev ".to_string(),
            level: "senior".to_string(),
            difficulty: "HARD".to_string(),
            outcome: "invalid".to_string(),
            content: "<p>Good</p><script>alert(1)</script><img src=x onerror=alert(2)>".to_string(),
            tips: "Read docs <svg/onload=alert(3)>".to_string(),
            questions: vec![
                InterviewQuestionItem {
                    question: "What is Pin?".to_string(),
                    answer_hint: "Self-referential futures".to_string(),
                },
                InterviewQuestionItem {
                    question: "   ".to_string(),
                    answer_hint: "Ignored empty question".to_string(),
                },
            ],
            tags: vec!["Rust".to_string(), "rust".to_string(), "Axum".to_string()],
            is_anonymous: true,
            ..CreateInterviewInput::default()
        })
        .ok();
        assert!(valid.is_some());
        if let Some(v) = valid {
            assert_eq!(v.company, "TechCorp");
            assert_eq!(v.role, "Rust Dev");
            assert_eq!(v.level, "Senior");
            assert_eq!(v.difficulty, "Hard");
            assert_eq!(v.outcome, "Offer");
            assert!(!v.content.to_ascii_lowercase().contains("<script"));
            assert!(!v.content.to_ascii_lowercase().contains("onerror"));
            assert!(!v.tips.to_ascii_lowercase().contains("<svg"));
            assert_eq!(v.questions.len(), 1);
            assert_eq!(v.tags, vec!["Rust".to_string(), "Axum".to_string()]);
            assert!(v.is_anonymous);
        }
    }
}
