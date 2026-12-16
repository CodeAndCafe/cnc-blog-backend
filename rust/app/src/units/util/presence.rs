//! In-memory foreground Online Presence hub tracking active web & mobile sessions per user.
//!
//! Online status is driven strictly by active foreground heartbeat sessions
//! (`POST /api/chat/presence/heartbeat`), never passively by background SSE connections
//! such as Android's `ChatBubbleSseService` (`?presence=background`).

use std::collections::{BTreeSet, HashMap};
use std::sync::{Arc, RwLock};
use std::time::{Duration, Instant};

use axum::http::StatusCode;
use chrono::Utc;
use uuid::Uuid;

use super::error::AppError;
use super::models::chat::{ChatParticipantJson, ChatUserDirectoryJson};
use super::models::format_js_iso;

/// Foreground presence heartbeat expiry TTL (`45` seconds).
pub const PRESENCE_TTL_SECS: u64 = 45;

/// Background sweeper cadence (`15` seconds).
pub const PRESENCE_SWEEP_INTERVAL_SECS: u64 = 15;

/// Maximum length (in Unicode scalar values) of a client `sessionId`.
pub const MAX_SESSION_ID_CHARS: usize = 64;

/// Defense-in-depth cap on distinct active sessions tracked simultaneously for one account.
const MAX_SESSIONS_PER_USER: usize = 32;

/// Validated foreground client kind reported by heartbeat callers.
#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum PresenceClient {
    Mobile,
    Web,
}

impl PresenceClient {
    /// Strictly parse `"web"` or `"mobile"`.
    pub fn parse(raw: &str) -> Option<Self> {
        match raw.trim() {
            "web" => Some(Self::Web),
            "mobile" => Some(Self::Mobile),
            _ => None,
        }
    }

    /// Canonical lowercase wire string (`"web"` or `"mobile"`).
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Mobile => "mobile",
            Self::Web => "web",
        }
    }
}

/// Validate a heartbeat `client` field (`"web"` | `"mobile"`), returning `400` otherwise.
pub fn parse_presence_client(raw: &str) -> Result<PresenceClient, AppError> {
    PresenceClient::parse(raw).ok_or_else(|| {
        AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "client must be 'web' or 'mobile'".to_string(),
        )
    })
}

/// Validate and normalize a presence `sessionId`: reject control characters, trim whitespace,
/// and enforce `1..=64` Unicode characters.
pub fn validate_session_id(raw: &str) -> Result<String, AppError> {
    if raw.chars().any(char::is_control) {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            "sessionId must not contain control characters".to_string(),
        ));
    }
    let trimmed = raw.trim();
    let len = trimmed.chars().count();
    if len == 0 || len > MAX_SESSION_ID_CHARS {
        return Err(AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("sessionId must be between 1 and {MAX_SESSION_ID_CHARS} characters"),
        ));
    }
    Ok(trimmed.to_string())
}

#[derive(Debug, Clone)]
struct PresenceSession {
    client: PresenceClient,
    last_heartbeat: Instant,
}

/// Effective presence state for a single user (`online_clients` is sorted & deduplicated).
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct PresenceSnapshot {
    pub is_online: bool,
    pub online_clients: Vec<String>,
}

/// State transition produced by a heartbeat, SSE disconnect cleanup, or TTL expiry sweep.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct PresenceTransition {
    pub user_id: Uuid,
    pub prev: PresenceSnapshot,
    pub next: PresenceSnapshot,
    pub changed: bool,
    pub went_offline: bool,
}

fn snapshot_from_sessions(
    sessions: Option<&HashMap<String, PresenceSession>>,
    cutoff_check: Option<(Instant, Duration)>,
) -> PresenceSnapshot {
    let Some(map) = sessions else {
        return PresenceSnapshot::default();
    };
    let mut clients: BTreeSet<&'static str> = BTreeSet::new();
    for session in map.values() {
        if let Some((now, ttl)) = cutoff_check
            && now.saturating_duration_since(session.last_heartbeat) > ttl
        {
            continue;
        }
        clients.insert(session.client.as_str());
    }
    let online_clients: Vec<String> = clients.into_iter().map(str::to_string).collect();
    PresenceSnapshot {
        is_online: !online_clients.is_empty(),
        online_clients,
    }
}

/// Thread-safe in-memory store of active foreground presence sessions per user.
#[derive(Debug, Clone)]
pub struct PresenceHub {
    sessions: Arc<RwLock<HashMap<Uuid, HashMap<String, PresenceSession>>>>,
    ttl: Duration,
}

impl Default for PresenceHub {
    fn default() -> Self {
        Self::new()
    }
}

impl PresenceHub {
    /// Construct a new presence hub with the standard 45-second TTL.
    pub fn new() -> Self {
        Self::with_ttl(Duration::from_secs(PRESENCE_TTL_SECS))
    }

    /// Construct a presence hub with an explicit TTL (useful for deterministic unit tests).
    pub fn with_ttl(ttl: Duration) -> Self {
        Self {
            sessions: Arc::new(RwLock::new(HashMap::new())),
            ttl,
        }
    }

    /// Record a foreground heartbeat (`active == true`) or immediate session removal (`active == false`).
    pub fn heartbeat(
        &self,
        user_id: Uuid,
        session_id: String,
        client: PresenceClient,
        active: bool,
    ) -> PresenceTransition {
        self.heartbeat_at(user_id, session_id, client, active, Instant::now())
    }

    /// Deterministic variant of [`Self::heartbeat`] using caller-supplied `now`.
    pub fn heartbeat_at(
        &self,
        user_id: Uuid,
        session_id: String,
        client: PresenceClient,
        active: bool,
        now: Instant,
    ) -> PresenceTransition {
        let mut guard = self
            .sessions
            .write()
            .unwrap_or_else(std::sync::PoisonError::into_inner);

        // Compute `prev` from stored sessions BEFORE pruning so transitions from previously
        // live-but-recently-stale sessions still trigger offline updates & broadcasts.
        let prev = snapshot_from_sessions(guard.get(&user_id), None);

        if active {
            let user_sessions = guard.entry(user_id).or_default();
            user_sessions
                .retain(|_, s| now.saturating_duration_since(s.last_heartbeat) <= self.ttl);
            if !user_sessions.contains_key(&session_id)
                && user_sessions.len() >= MAX_SESSIONS_PER_USER
                && let Some(oldest_key) = user_sessions
                    .iter()
                    .min_by_key(|(_, s)| s.last_heartbeat)
                    .map(|(k, _)| k.clone())
            {
                user_sessions.remove(&oldest_key);
            }
            user_sessions.insert(
                session_id,
                PresenceSession {
                    client,
                    last_heartbeat: now,
                },
            );
        } else if let Some(user_sessions) = guard.get_mut(&user_id) {
            user_sessions
                .retain(|_, s| now.saturating_duration_since(s.last_heartbeat) <= self.ttl);
            user_sessions.remove(&session_id);
            if user_sessions.is_empty() {
                guard.remove(&user_id);
            }
        }

        let next = snapshot_from_sessions(guard.get(&user_id), None);
        let changed = prev != next;
        let went_offline = prev.is_online && !next.is_online;

        PresenceTransition {
            user_id,
            prev,
            next,
            changed,
            went_offline,
        }
    }

    /// Remove a specific `session_id` (e.g. when a foreground SSE stream drops unexpectedly).
    pub fn remove_session(&self, user_id: Uuid, session_id: &str) -> PresenceTransition {
        self.remove_session_at(user_id, session_id, Instant::now())
    }

    /// Deterministic variant of [`Self::remove_session`] using caller-supplied `now`.
    pub fn remove_session_at(
        &self,
        user_id: Uuid,
        session_id: &str,
        now: Instant,
    ) -> PresenceTransition {
        let mut guard = self
            .sessions
            .write()
            .unwrap_or_else(std::sync::PoisonError::into_inner);

        let prev = snapshot_from_sessions(guard.get(&user_id), None);

        if let Some(user_sessions) = guard.get_mut(&user_id) {
            user_sessions
                .retain(|_, s| now.saturating_duration_since(s.last_heartbeat) <= self.ttl);
            user_sessions.remove(session_id);
            if user_sessions.is_empty() {
                guard.remove(&user_id);
            }
        }

        let next = snapshot_from_sessions(guard.get(&user_id), None);
        let changed = prev != next;
        let went_offline = prev.is_online && !next.is_online;

        PresenceTransition {
            user_id,
            prev,
            next,
            changed,
            went_offline,
        }
    }

    /// Read the current effective presence state for `user_id` (filters out expired sessions on read).
    pub fn snapshot(&self, user_id: Uuid) -> PresenceSnapshot {
        self.snapshot_at(user_id, Instant::now())
    }

    /// Deterministic variant of [`Self::snapshot`] using caller-supplied `now`.
    pub fn snapshot_at(&self, user_id: Uuid, now: Instant) -> PresenceSnapshot {
        let guard = self
            .sessions
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        snapshot_from_sessions(guard.get(&user_id), Some((now, self.ttl)))
    }

    /// Expire all sessions older than `ttl` and return every user whose online status or
    /// `online_clients` set changed.
    pub fn sweep_expired(&self) -> Vec<PresenceTransition> {
        self.sweep_expired_at(Instant::now())
    }

    /// Deterministic variant of [`Self::sweep_expired`] using caller-supplied `now`.
    pub fn sweep_expired_at(&self, now: Instant) -> Vec<PresenceTransition> {
        let mut guard = self
            .sessions
            .write()
            .unwrap_or_else(std::sync::PoisonError::into_inner);

        let mut transitions = Vec::new();
        let mut empty_users = Vec::new();

        for (&user_id, user_sessions) in guard.iter_mut() {
            let prev = snapshot_from_sessions(Some(user_sessions), None);
            let before_len = user_sessions.len();
            user_sessions
                .retain(|_, s| now.saturating_duration_since(s.last_heartbeat) <= self.ttl);
            if user_sessions.is_empty() {
                empty_users.push(user_id);
            }
            if user_sessions.len() != before_len {
                let next = snapshot_from_sessions(Some(user_sessions), None);
                let changed = prev != next;
                if changed {
                    let went_offline = prev.is_online && !next.is_online;
                    transitions.push(PresenceTransition {
                        user_id,
                        prev,
                        next,
                        changed,
                        went_offline,
                    });
                }
            }
        }

        for uid in empty_users {
            guard.remove(&uid);
        }

        transitions
    }

    /// Overlay live `is_online`, `online_clients`, and fresh `last_seen_at` onto participant DTOs.
    pub fn hydrate_participants(&self, participants: &mut [ChatParticipantJson]) {
        if participants.is_empty() {
            return;
        }
        let now = Instant::now();
        let now_iso = format_js_iso(Utc::now());
        let guard = self
            .sessions
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner);

        for participant in participants {
            let snap = snapshot_from_sessions(guard.get(&participant.id), Some((now, self.ttl)));
            participant.is_online = snap.is_online;
            participant.online_clients = snap.online_clients;
            if snap.is_online {
                participant.last_seen_at = Some(now_iso.clone());
            }
        }
    }

    /// Overlay live presence onto every conversation member list in a batch map.
    pub fn hydrate_participants_map(&self, map: &mut HashMap<Uuid, Vec<ChatParticipantJson>>) {
        if map.is_empty() {
            return;
        }
        let now = Instant::now();
        let now_iso = format_js_iso(Utc::now());
        let guard = self
            .sessions
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner);

        for participants in map.values_mut() {
            for participant in participants {
                let snap =
                    snapshot_from_sessions(guard.get(&participant.id), Some((now, self.ttl)));
                participant.is_online = snap.is_online;
                participant.online_clients = snap.online_clients;
                if snap.is_online {
                    participant.last_seen_at = Some(now_iso.clone());
                }
            }
        }
    }

    /// Overlay live `is_online`, `online_clients`, and fresh `last_seen_at` onto user directory DTOs.
    pub fn hydrate_directory_users(&self, users: &mut [ChatUserDirectoryJson]) {
        if users.is_empty() {
            return;
        }
        let now = Instant::now();
        let now_iso = format_js_iso(Utc::now());
        let guard = self
            .sessions
            .read()
            .unwrap_or_else(std::sync::PoisonError::into_inner);

        for user in users {
            let snap = snapshot_from_sessions(guard.get(&user.id), Some((now, self.ttl)));
            user.is_online = snap.is_online;
            user.online_clients = snap.online_clients;
            if snap.is_online {
                user.last_seen_at = Some(now_iso.clone());
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use axum::response::IntoResponse;

    use super::*;

    #[test]
    fn multi_device_online_offline_transitions_track_web_and_mobile_independently() {
        let hub = PresenceHub::new();
        let uid = Uuid::from_u128(0x1111);
        let t0 = Instant::now();

        // Initially offline.
        let initial = hub.snapshot_at(uid, t0);
        assert!(!initial.is_online);
        assert!(initial.online_clients.is_empty());

        // 1. Web opens -> transitions offline -> online(["web"]).
        let t_web_on = hub.heartbeat_at(uid, "tab-1".to_string(), PresenceClient::Web, true, t0);
        assert!(t_web_on.changed);
        assert!(!t_web_on.went_offline);
        assert!(t_web_on.next.is_online);
        assert_eq!(t_web_on.next.online_clients, vec!["web"]);

        // 2. Web refreshes 20s later -> no state change (suppresses redundant SSE broadcast).
        let t1 = t0 + Duration::from_secs(20);
        let t_web_refresh =
            hub.heartbeat_at(uid, "tab-1".to_string(), PresenceClient::Web, true, t1);
        assert!(!t_web_refresh.changed);
        assert!(!t_web_refresh.went_offline);
        assert_eq!(t_web_refresh.next.online_clients, vec!["web"]);

        // 3. Mobile opens -> onlineClients becomes sorted ["mobile", "web"].
        let t2 = t0 + Duration::from_secs(25);
        let t_mob_on = hub.heartbeat_at(uid, "mob-1".to_string(), PresenceClient::Mobile, true, t2);
        assert!(t_mob_on.changed);
        assert!(!t_mob_on.went_offline);
        assert!(t_mob_on.next.is_online);
        assert_eq!(t_mob_on.next.online_clients, vec!["mobile", "web"]);

        // 4. Web tab closes -> still online on mobile, went_offline is false!
        let t3 = t0 + Duration::from_secs(30);
        let t_web_off = hub.heartbeat_at(uid, "tab-1".to_string(), PresenceClient::Web, false, t3);
        assert!(t_web_off.changed);
        assert!(!t_web_off.went_offline);
        assert!(t_web_off.next.is_online);
        assert_eq!(t_web_off.next.online_clients, vec!["mobile"]);

        // 5. Mobile app backgrounds -> offline, went_offline is true!
        let t4 = t0 + Duration::from_secs(35);
        let t_mob_off =
            hub.heartbeat_at(uid, "mob-1".to_string(), PresenceClient::Mobile, false, t4);
        assert!(t_mob_off.changed);
        assert!(t_mob_off.went_offline);
        assert!(!t_mob_off.next.is_online);
        assert!(t_mob_off.next.online_clients.is_empty());

        // 6. Duplicate offline beacon -> idempotent no-op.
        let t_dup = hub.heartbeat_at(uid, "mob-1".to_string(), PresenceClient::Mobile, false, t4);
        assert!(!t_dup.changed);
        assert!(!t_dup.went_offline);
    }

    #[test]
    fn sweeper_expires_stale_sessions_after_45s_and_preserves_fresh_devices() {
        let hub = PresenceHub::new();
        let u_single = Uuid::from_u128(0x2222);
        let u_dual = Uuid::from_u128(0x3333);
        let t0 = Instant::now();

        hub.heartbeat_at(u_single, "web-a".to_string(), PresenceClient::Web, true, t0);
        hub.heartbeat_at(u_dual, "web-b".to_string(), PresenceClient::Web, true, t0);
        hub.heartbeat_at(
            u_dual,
            "mob-b".to_string(),
            PresenceClient::Mobile,
            true,
            t0 + Duration::from_secs(30),
        );

        // At t = 45s (exact boundary): nothing expired yet.
        assert!(
            hub.sweep_expired_at(t0 + Duration::from_secs(PRESENCE_TTL_SECS))
                .is_empty()
        );

        // At t = 46s: snapshot_at already reflects expiry BEFORE sweeper runs.
        let t_expired = t0 + Duration::from_secs(PRESENCE_TTL_SECS + 1);
        assert!(!hub.snapshot_at(u_single, t_expired).is_online);
        assert_eq!(
            hub.snapshot_at(u_dual, t_expired).online_clients,
            vec!["mobile"]
        );

        // Sweeper detects BOTH transitions: u_single went offline, u_dual dropped "web" only.
        let mut transitions = hub.sweep_expired_at(t_expired);
        transitions.sort_by_key(|t| t.user_id);
        assert_eq!(transitions.len(), 2);

        assert_eq!(transitions[0].user_id, u_single);
        assert!(transitions[0].changed);
        assert!(transitions[0].went_offline);
        assert!(!transitions[0].next.is_online);
        assert!(transitions[0].next.online_clients.is_empty());

        assert_eq!(transitions[1].user_id, u_dual);
        assert!(transitions[1].changed);
        assert!(!transitions[1].went_offline);
        assert!(transitions[1].next.is_online);
        assert_eq!(transitions[1].next.online_clients, vec!["mobile"]);

        // Subsequent sweep at t = 47s is empty (no duplicate offline broadcasts).
        assert!(
            hub.sweep_expired_at(t_expired + Duration::from_secs(1))
                .is_empty()
        );

        // At t = 76s: u_dual's mobile session also expires -> went_offline = true.
        let final_sweep = hub.sweep_expired_at(t0 + Duration::from_secs(76));
        assert_eq!(final_sweep.len(), 1);
        assert_eq!(final_sweep[0].user_id, u_dual);
        assert!(final_sweep[0].went_offline);
        assert!(!final_sweep[0].next.is_online);
    }

    #[test]
    fn remove_session_unregisters_killed_stream_immediately() {
        let hub = PresenceHub::new();
        let uid = Uuid::from_u128(0x4444);
        let t0 = Instant::now();

        hub.heartbeat_at(uid, "sse-tab".to_string(), PresenceClient::Web, true, t0);
        let removed = hub.remove_session_at(uid, "sse-tab", t0 + Duration::from_secs(5));
        assert!(removed.changed);
        assert!(removed.went_offline);
        assert!(!removed.next.is_online);

        // Removing again is a clean no-op.
        let noop = hub.remove_session_at(uid, "sse-tab", t0 + Duration::from_secs(6));
        assert!(!noop.changed);
        assert!(!noop.went_offline);
    }

    #[test]
    fn validation_rejects_invalid_client_and_session_id_with_400() {
        assert_eq!(parse_presence_client("web").ok(), Some(PresenceClient::Web));
        assert_eq!(
            parse_presence_client("mobile").ok(),
            Some(PresenceClient::Mobile)
        );
        for bad_client in ["", "   ", "WEB", "Mobile", "desktop", "android", "ios"] {
            let err = parse_presence_client(bad_client);
            assert!(err.is_err(), "expected 400 for client {bad_client:?}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }

        assert_eq!(
            validate_session_id("  abc-123_XYZ  ").ok().as_deref(),
            Some("abc-123_XYZ")
        );
        let max_valid = "a".repeat(MAX_SESSION_ID_CHARS);
        assert_eq!(
            validate_session_id(&max_valid).ok().as_deref(),
            Some(max_valid.as_str())
        );

        let too_long = "a".repeat(MAX_SESSION_ID_CHARS + 1);
        for bad_sid in ["", "   ", "tab\n1", "tab\x001", too_long.as_str()] {
            let err = validate_session_id(bad_sid);
            assert!(err.is_err(), "expected 400 for sessionId {bad_sid:?}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }
    }

    #[test]
    fn hydrate_helpers_overlay_online_status_clients_and_preserve_offline_last_seen() {
        let hub = PresenceHub::new();
        let u_online = Uuid::from_u128(0x5555);
        let u_offline = Uuid::from_u128(0x6666);

        hub.heartbeat(u_online, "m1".to_string(), PresenceClient::Mobile, true);
        hub.heartbeat(u_online, "w1".to_string(), PresenceClient::Web, true);

        let mut participants = vec![
            ChatParticipantJson {
                id: u_online,
                username: "hieulm".to_string(),
                full_name: "Hiếu Lương Minh".to_string(),
                avatar_url: String::new(),
                role: "admin".to_string(),
                nickname: None,
                is_online: false,
                last_seen_at: None,
                online_clients: Vec::new(),
            },
            ChatParticipantJson {
                id: u_offline,
                username: "minhnguyen".to_string(),
                full_name: "Minh Nguyễn".to_string(),
                avatar_url: String::new(),
                role: "member".to_string(),
                nickname: None,
                is_online: false,
                last_seen_at: Some("2026-12-16T10:00:00.000Z".to_string()),
                online_clients: Vec::new(),
            },
        ];

        hub.hydrate_participants(&mut participants);
        assert!(participants[0].is_online);
        assert_eq!(participants[0].online_clients, vec!["mobile", "web"]);
        assert!(participants[0].last_seen_at.is_some());

        assert!(!participants[1].is_online);
        assert!(participants[1].online_clients.is_empty());
        assert_eq!(
            participants[1].last_seen_at.as_deref(),
            Some("2026-12-16T10:00:00.000Z")
        );

        let mut directory = vec![ChatUserDirectoryJson {
            id: u_online,
            username: "hieulm".to_string(),
            full_name: "Hiếu Lương Minh".to_string(),
            avatar_url: String::new(),
            is_online: false,
            last_seen_at: None,
            online_clients: Vec::new(),
        }];
        hub.hydrate_directory_users(&mut directory);
        assert!(directory[0].is_online);
        assert_eq!(directory[0].online_clients, vec!["mobile", "web"]);
        assert!(directory[0].last_seen_at.is_some());
    }
}
