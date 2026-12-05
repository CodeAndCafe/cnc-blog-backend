//! PostgreSQL connection pool bootstrap, fail-fast health check, and idempotent schema initialization.

use std::time::Duration;

use deadpool_postgres::{Manager, Object, Pool};
use tokio_postgres::{Config as PgConfig, NoTls};

use super::config::AppConfig;

pub type PgPool = Pool;

const DEFAULT_CONNECT_TIMEOUT_SECS: u64 = 5;
const POOL_MAX_SIZE: usize = 16;

const SCHEMA_SQL: &str = r#"
CREATE TABLE IF NOT EXISTS users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    username TEXT NOT NULL,
    email TEXT UNIQUE NOT NULL,
    password TEXT,
    full_name TEXT NOT NULL DEFAULT '',
    date_of_birth TEXT,
    avatar_image_url TEXT,
    auth_provider TEXT DEFAULT 'local',
    auth_provider_id TEXT,
    is_sso_user BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_users_username ON users (username);
CREATE INDEX IF NOT EXISTS idx_users_username_lower ON users (LOWER(username));
CREATE INDEX IF NOT EXISTS idx_users_sso ON users (auth_provider, auth_provider_id) WHERE auth_provider_id IS NOT NULL;

CREATE TABLE IF NOT EXISTS posts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    title TEXT NOT NULL,
    content TEXT NOT NULL,
    description TEXT NOT NULL,
    image TEXT NOT NULL,
    categories TEXT[] NOT NULL DEFAULT '{}',
    slug TEXT NOT NULL,
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    deleted_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_posts_active_created ON posts (created_at DESC, id DESC) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_posts_slug_active ON posts (slug) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_posts_user_id_active ON posts (user_id, created_at DESC, id DESC) WHERE deleted = FALSE;

CREATE TABLE IF NOT EXISTS blogs (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    name TEXT NOT NULL,
    description TEXT,
    image TEXT,
    level TEXT,
    slug TEXT NOT NULL,
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    deleted_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    version INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_blogs_deleted ON blogs (deleted);

CREATE TABLE IF NOT EXISTS cvs (
    user_id UUID PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    username TEXT NOT NULL,
    username_lower TEXT NOT NULL,
    is_published BOOLEAN NOT NULL DEFAULT TRUE,
    profile JSONB NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_cvs_username_lower ON cvs (username_lower);

CREATE TABLE IF NOT EXISTS interviews (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    author_username TEXT NOT NULL DEFAULT '',
    author_full_name TEXT NOT NULL DEFAULT '',
    author_avatar_url TEXT NOT NULL DEFAULT '',
    is_anonymous BOOLEAN NOT NULL DEFAULT FALSE,
    company TEXT NOT NULL,
    role TEXT NOT NULL,
    level TEXT NOT NULL DEFAULT 'Mid-Level',
    location TEXT NOT NULL DEFAULT '',
    interview_date TEXT NOT NULL DEFAULT '',
    difficulty TEXT NOT NULL DEFAULT 'Medium',
    outcome TEXT NOT NULL DEFAULT 'Offer',
    rounds_summary TEXT NOT NULL DEFAULT '',
    questions JSONB NOT NULL DEFAULT '[]'::jsonb,
    content TEXT NOT NULL,
    tips TEXT NOT NULL DEFAULT '',
    salary_range TEXT NOT NULL DEFAULT '',
    tags TEXT[] NOT NULL DEFAULT '{}',
    slug TEXT NOT NULL,
    helpful_user_ids UUID[] NOT NULL DEFAULT '{}',
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_interviews_active_created ON interviews (created_at DESC, id DESC) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_interviews_slug_active ON interviews (slug) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_interviews_company_lower ON interviews (LOWER(company)) WHERE deleted = FALSE;

CREATE TABLE IF NOT EXISTS comments (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    post_id UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    post_slug TEXT NOT NULL,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    author_username TEXT NOT NULL,
    author_full_name TEXT NOT NULL DEFAULT '',
    author_avatar_url TEXT NOT NULL DEFAULT '',
    parent_id UUID REFERENCES comments(id) ON DELETE CASCADE,
    reply_to_comment_id UUID REFERENCES comments(id) ON DELETE SET NULL,
    reply_to_user_id UUID REFERENCES users(id) ON DELETE SET NULL,
    reply_to_username TEXT,
    reply_to_full_name TEXT,
    mentioned_usernames TEXT[] NOT NULL DEFAULT '{}',
    content TEXT NOT NULL,
    like_user_ids UUID[] NOT NULL DEFAULT '{}',
    deleted BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_comments_post_id_active ON comments (post_id, created_at ASC, id ASC) WHERE deleted = FALSE;
CREATE INDEX IF NOT EXISTS idx_comments_parent_id_active ON comments (parent_id, created_at ASC, id ASC) WHERE deleted = FALSE;

CREATE TABLE IF NOT EXISTS notifications (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    recipient_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    actor_user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    actor_username TEXT NOT NULL,
    actor_full_name TEXT NOT NULL DEFAULT '',
    actor_avatar_url TEXT NOT NULL DEFAULT '',
    kind TEXT NOT NULL,
    post_id UUID NOT NULL REFERENCES posts(id) ON DELETE CASCADE,
    post_slug TEXT NOT NULL,
    post_title TEXT NOT NULL DEFAULT '',
    comment_id UUID NOT NULL REFERENCES comments(id) ON DELETE CASCADE,
    preview TEXT NOT NULL DEFAULT '',
    is_read BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_notifications_recipient_created ON notifications (recipient_user_id, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS idx_notifications_recipient_unread ON notifications (recipient_user_id) WHERE is_read = FALSE;

CREATE TABLE IF NOT EXISTS chat_conversations (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    kind TEXT NOT NULL CHECK (kind IN ('direct', 'group')),
    title TEXT NOT NULL DEFAULT '',
    direct_pair_key TEXT,
    creator_id UUID REFERENCES users(id) ON DELETE SET NULL,
    last_message_id UUID,
    last_message_preview TEXT NOT NULL DEFAULT '',
    last_message_sender_id UUID REFERENCES users(id) ON DELETE SET NULL,
    last_message_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_conversations_direct_pair ON chat_conversations (direct_pair_key) WHERE direct_pair_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS idx_chat_conversations_last_message ON chat_conversations (last_message_at DESC, id DESC);

CREATE TABLE IF NOT EXISTS chat_members (
    conversation_id UUID NOT NULL REFERENCES chat_conversations(id) ON DELETE CASCADE,
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    role TEXT NOT NULL DEFAULT 'member',
    joined_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_read_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (conversation_id, user_id)
);

CREATE INDEX IF NOT EXISTS idx_chat_members_user_id ON chat_members (user_id, conversation_id);

CREATE TABLE IF NOT EXISTS chat_messages (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    conversation_id UUID NOT NULL REFERENCES chat_conversations(id) ON DELETE CASCADE,
    sender_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    sender_username TEXT NOT NULL,
    sender_full_name TEXT NOT NULL DEFAULT '',
    sender_avatar_url TEXT NOT NULL DEFAULT '',
    content TEXT NOT NULL DEFAULT '',
    shared_post_id UUID REFERENCES posts(id) ON DELETE SET NULL,
    shared_post_slug TEXT,
    shared_post_title TEXT,
    shared_post_description TEXT,
    shared_post_image TEXT,
    shared_post_categories TEXT[] NOT NULL DEFAULT '{}',
    shared_post_author_username TEXT,
    shared_post_author_full_name TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_chat_messages_conversation_created ON chat_messages (conversation_id, created_at ASC, id ASC);

DO $$
DECLARE
    v_hieulm_id UUID;
    v_minhnguyen_id UUID;
    v_group_id UUID := 'c0c0a111-0001-4000-8000-000000000201'::uuid;
BEGIN
    SELECT id INTO v_hieulm_id FROM users WHERE username = 'hieulm' LIMIT 1;
    SELECT id INTO v_minhnguyen_id FROM users WHERE username = 'minhnguyen' LIMIT 1;
    IF v_hieulm_id IS NOT NULL
       AND v_minhnguyen_id IS NOT NULL
       AND NOT EXISTS (
           SELECT 1 FROM chat_conversations
           WHERE kind = 'group' AND title = 'Cộng đồng CNC Tech'
       )
    THEN
        INSERT INTO chat_conversations (
            id, kind, title, direct_pair_key, creator_id, last_message_preview
        ) VALUES (
            v_group_id,
            'group',
            'Cộng đồng CNC Tech',
            NULL,
            v_hieulm_id,
            'Chào mừng đến nhóm thảo luận Cộng đồng CNC Tech!'
        )
        ON CONFLICT (id) DO NOTHING;

        INSERT INTO chat_members (conversation_id, user_id, role)
        VALUES
            (v_group_id, v_hieulm_id, 'admin'),
            (v_group_id, v_minhnguyen_id, 'member')
        ON CONFLICT (conversation_id, user_id) DO NOTHING;
    END IF;
END $$;

INSERT INTO interviews (
    id, user_id, author_username, author_full_name, author_avatar_url,
    is_anonymous, company, role, level, location, interview_date, difficulty, outcome,
    rounds_summary, questions, content, tips, salary_range, tags, slug
) VALUES
(
    'a1b2c3d4-0001-4000-8000-000000000101'::uuid, NULL, 'cnc_mentor', 'Cộng đồng CNC Tech', '',
    FALSE, 'VNG Cloud / Systems Team', 'Senior Rust Backend Engineer', 'Senior',
    'TP.HCM / Hybrid', '2026-10', 'Hard', 'Offer',
    'Vòng 1: HR Screen (30p) → Vòng 2: Live Coding Rust & Async (60p) → Vòng 3: System Design phân tán (60p) → Vòng 4: Engineering Manager & Culture Fit',
    '[
        {"question":"Phân biệt tokio::spawn với spawn_blocking và cách tránh starvation trên async runtime?","answerHint":"Nhấn mạnh work-stealing executor, tác vụ CPU-bound như bcrypt/nén dữ liệu phải đưa sang blocking thread pool, tránh giữ std::sync::Mutex qua .await."},
        {"question":"Thiết kế Rate Limiter phân tán cho 50k RPS với độ trễ p99 < 5ms?","answerHint":"Trình bày Token Bucket / Sliding Window Counter dùng Redis Lua script nguyên tử, fallback local limiter khi Redis chậm và chiến lược hot-key sharding."},
        {"question":"Giải thích cách PostgreSQL xử lý MVCC, VACUUM và tối ưu index cho truy vấn case-insensitive?","answerHint":"Nhắc đến tuple visibility, autovacuum bloat, expression index LOWER(col) và lý do tránh OR trên cột chưa đánh index."}
    ]'::jsonb,
    '<p>Quy trình phỏng vấn diễn ra rất chuyên nghiệp và tập trung sâu vào <strong>kinh nghiệm thực chiến production</strong> thay vì chỉ giải thuật toán thuần tuý.</p><p>Ở vòng Live Coding, interviewer đưa ra một HTTP service nhỏ bằng <strong>Axum + Tokio</strong> đang bị memory leak và deadlock nhẹ, yêu cầu mình đọc log, tái hiện lỗi bằng unit test rồi refactor sạch sẽ.</p><p>Vòng System Design đào sâu vào trade-off giữa consistency và latency, cách xử lý graceful shutdown khi deploy rolling update và observability với OpenTelemetry.</p>',
    'Nắm thật chắc ownership/lifetime trong async Rust, hiểu rõ connection pool PostgreSQL (deadpool/sqlx) và luôn chủ động nêu các edge-case lỗi mạng/timeout trước khi interviewer hỏi.',
    '55M – 75M VND / tháng',
    ARRAY['Rust', 'Axum', 'PostgreSQL', 'System Design', 'Backend'],
    'vng-cloud-systems-team-senior-rust-backend-engineer-1'
),
(
    'a1b2c3d4-0002-4000-8000-000000000102'::uuid, NULL, '', 'Thành viên ẩn danh', '',
    TRUE, 'NAB Innovation Centre Vietnam', 'Senior Full-Stack Engineer (Next.js & TypeScript)', 'Senior',
    'Hà Nội / Hybrid', '2026-11', 'Medium', 'Offer',
    'Vòng 1: English & Background Check (30p) → Vòng 2: Take-home Mini App + Code Review (75p) → Vòng 3: Architecture & Behavioral (60p)',
    '[
        {"question":"Phân biệt Server Components, Client Components và cơ chế caching / revalidation trong Next.js App Router?","answerHint":"Nêu rõ ranh giới bundle JS, hydration, fetch cache tags và cách tránh waterfall request."},
        {"question":"Làm thế nào phòng chống XSS và CSRF khi render nội dung người dùng tự soạn thảo?","answerHint":"Sanitize cả phía client lẫn server theo allowlist, CSP header, SameSite cookie và kiểm tra URL scheme."},
        {"question":"Kể về một sự cố production lớn nhất bạn từng xử lý và bài học rút ra?","answerHint":"Trả lời theo cấu trúc STAR: tình huống, nguyên nhân gốc rễ, cách giảm thiểu tức thời và giải pháp phòng ngừa lâu dài."}
    ]'::jsonb,
    '<p>Buổi phỏng vấn thiên nhiều về <strong>clean code, khả năng giao tiếp bằng tiếng Anh</strong> và tư duy sản phẩm.</p><p>Phần ấn tượng nhất là vòng review bài take-home: hai kỹ sư senior cùng pair-programming trực tiếp với mình để mở rộng thêm 2 tính năng mới và kiểm tra cách mình viết test, tách component và xử lý trạng thái lỗi/loading.</p>',
    'Viết README rõ ràng cho bài take-home, giải thích các quyết định kiến trúc và chuẩn bị sẵn 2-3 câu chuyện thực tế về tối ưu hiệu năng frontend (Core Web Vitals).',
    '45M – 65M VND / tháng',
    ARRAY['Next.js', 'TypeScript', 'React', 'Security', 'Full-Stack'],
    'nab-innovation-centre-vietnam-senior-full-stack-engineer-2'
),
(
    'a1b2c3d4-0003-4000-8000-000000000103'::uuid, NULL, 'cnc_mentor', 'Cộng đồng CNC Tech', '',
    FALSE, 'Shopee / Sea Labs', 'Backend & Platform Engineer', 'Mid-Level',
    'Hà Nội', '2026-09', 'Hard', 'Passed',
    'Vòng 1: Online Assessment (2 bài DSA) → Vòng 2: Technical Deep Dive & SQL Tuning (60p) → Vòng 3: System Design & Bar Raiser (60p)',
    '[
        {"question":"Tối ưu câu truy vấn PostgreSQL chậm trên bảng 50 triệu dòng có lọc theo trạng thái và sắp xếp theo thời gian?","answerHint":"Dùng EXPLAIN (ANALYZE, BUFFERS), partial composite index WHERE deleted = FALSE, keyset pagination thay vì OFFSET lớn."},
        {"question":"Bài toán LRU Cache hỗ trợ TTL và truy cập đồng thời cao (thread-safe)?","answerHint":"HashMap + Doubly Linked List kết hợp sharded locks hoặc RwLock để giảm lock contention."}
    ]'::jsonb,
    '<p>Vòng đầu kiểm tra thuật toán mức Medium–Hard (Graph & Dynamic Programming), hai vòng sau hỏi rất kỹ về <strong>cơ chế bên dưới của Database, OS và Networking</strong>.</p><p>Interviewer rất thích khi mình vẽ sơ đồ luồng request từ load balancer đến database index và tự phân tích điểm nghẽn (bottleneck) ở từng tầng.</p>',
    'Luyện kỹ EXPLAIN ANALYZE trên PostgreSQL, chuẩn bị kiến thức chắc về TCP/HTTP, indexing, transaction isolation levels (Read Committed vs Serializable).',
    '38M – 52M VND / tháng',
    ARRAY['PostgreSQL', 'DSA', 'System Design', 'Performance'],
    'shopee-sea-labs-backend-platform-engineer-3'
)
ON CONFLICT (id) DO NOTHING;
"#;

/// Synchronously parse `database_url` and build a lazy `deadpool_postgres::Pool` without opening any socket.
pub fn create_lazy_pool(database_url: &str) -> Result<PgPool, String> {
    let mut pg_cfg: PgConfig = database_url
        .parse()
        .map_err(|e| format!("invalid PostgreSQL connection URL: {e}"))?;
    if pg_cfg.get_connect_timeout().is_none() {
        pg_cfg.connect_timeout(Duration::from_secs(DEFAULT_CONNECT_TIMEOUT_SECS));
    }
    let mgr = Manager::new(pg_cfg, NoTls);
    Pool::builder(mgr)
        .max_size(POOL_MAX_SIZE)
        .build()
        .map_err(|e| format!("failed to build PostgreSQL pool: {e}"))
}

/// Connect to PostgreSQL, verify connectivity with a fail-fast `SELECT 1`, and ensure schema tables/indexes.
pub async fn connect_db(config: &AppConfig) -> Result<PgPool, String> {
    let pool = create_lazy_pool(&config.database_url)?;
    let client = pool
        .get()
        .await
        .map_err(|e| format!("failed to acquire PostgreSQL connection: {e}"))?;
    client
        .simple_query("SELECT 1")
        .await
        .map_err(|e| format!("PostgreSQL health check failed: {e}"))?;
    ensure_schema(&client).await?;
    Ok(pool)
}

/// Ensure all PostgreSQL tables and indexes exist (idempotent).
pub async fn ensure_schema(client: &Object) -> Result<(), String> {
    client
        .batch_execute(SCHEMA_SQL)
        .await
        .map_err(|e| format!("failed to initialize PostgreSQL schema: {e}"))
}

#[cfg(test)]
mod tests {
    use std::path::PathBuf;

    use super::*;

    fn test_config_with_url(database_url: &str) -> AppConfig {
        AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url: database_url.to_string(),
            access_token_secret: "test-secret".to_string(),
            session_secret: "test-session".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: PathBuf::from("src/images"),
            authentik: None,
        }
    }

    #[test]
    fn create_lazy_pool_validates_valid_and_invalid_uris() {
        assert!(
            create_lazy_pool("postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog").is_ok()
        );
        assert!(
            create_lazy_pool(
                "postgresql://postgres:postgres@localhost:5432/test?connect_timeout=2"
            )
            .is_ok()
        );
        assert!(create_lazy_pool("not-a-valid-postgres-uri://[::1").is_err());
        assert!(create_lazy_pool("postgres://user@127.0.0.1:notaport/db").is_err());
    }

    #[tokio::test]
    async fn connect_db_fails_fast_on_unreachable_uri() {
        let cfg =
            test_config_with_url("postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1");
        let res = connect_db(&cfg).await;
        assert!(res.is_err(), "expected unreachable PostgreSQL URI to fail");
    }
}
