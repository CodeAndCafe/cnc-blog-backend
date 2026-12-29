package postscategories

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/config"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/db"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/comment"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/notification"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

func TestComputePostSlugBaseAndNoChurnRules(t *testing.T) {
	id := uuid.MustParse("01960101-aaaa-7000-8000-1122aabbccdd")

	// Equivalent title punctuation/casing/whitespace yields identical base (no-churn).
	b1 := computePostSlugBase("Kiến trúc Go & PostgreSQL 2026", nil)
	b2 := computePostSlugBase("  KIẾN   TRÚC go && postgresql   2026!!! ", nil)
	if b1 != "kien-truc-go-postgresql-2026" || b1 != b2 {
		t.Fatalf("expected identical base, got %q vs %q", b1, b2)
	}

	// Non-ASCII primary title falls back strictly in order en -> vi -> ja.
	trEnVi := post.PostTranslations{
		"vi": {Title: "Tiêu đề Việt", Description: "D", Content: "<p>C</p>"},
		"en": {Title: "English Fallback", Description: "D", Content: "<p>C</p>"},
		"ja": {Title: "日本語", Description: "D", Content: "<p>C</p>"},
	}
	if got := computePostSlugBase("日本語タイトル", trEnVi); got != "english-fallback" {
		t.Fatalf("fallback en = %q, want english-fallback", got)
	}
	delete(trEnVi, "en")
	if got := computePostSlugBase("🚀🎉🔥", trEnVi); got != "tieu-de-viet" {
		t.Fatalf("fallback vi = %q, want tieu-de-viet", got)
	}
	delete(trEnVi, "vi")
	if got := computePostSlugBase("🚀🎉🔥", trEnVi); got != "" {
		t.Fatalf("empty fallback = %q, want empty", got)
	}
	if got := buildUniquePostSlug(id, "🚀🎉🔥", trEnVi); got != "post-aabbccdd" {
		t.Fatalf("buildUniquePostSlug empty = %q, want post-aabbccdd", got)
	}

	// Secondary locale edits do not change base when primary title has non-empty slug.
	tr1 := post.PostTranslations{
		"vi": {Title: "Bài viết chính", Description: "D", Content: "<p>C</p>"},
		"en": {Title: "Secondary One", Description: "D", Content: "<p>C</p>"},
	}
	tr2 := post.PostTranslations{
		"vi": {Title: "Bài viết chính", Description: "D", Content: "<p>C</p>"},
		"en": {Title: "Completely Different English Title", Description: "D", Content: "<p>C</p>"},
	}
	if computePostSlugBase("Bài viết chính", tr1) != computePostSlugBase("Bài viết chính", tr2) {
		t.Fatal("secondary locale edit must not change base when primary title slug is non-empty")
	}
}

// propTitleCatalog includes Vietnamese diacritics, ASCII, punctuation/casing variants,
// Unicode, emoji, Japanese/empty-transliteration titles, and colliding base strings.
var propTitleCatalog = []string{
	"Kiến trúc Backend Go 2026",
	"  KIẾN  trúc backend go 2026!!  ",
	"Hướng dẫn PostgreSQL Transaction",
	"Huong dan postgresql transaction?",
	"Distributed Cache Invalidation",
	"distributed-cache-invalidation",
	"Alpha Release Notes",
	"Beta Launch Guide",
	"Gamma Deep Dive",
	"Delta Migration Playbook",
	"Café & Code 100% Fast!",
	"日本語タイトル",
	"🚀🔥✨",
	"🎉🌟",
	"foo_bar_baz",
	"Short",
	"Tiếng Việt có dấu đầy đủ ă â đ ê ô ơ ư",
}

type modelPost struct {
	id            uuid.UUID
	userID        uuid.UUID
	createdAt     time.Time
	title         string
	description   string
	content       string
	slug          string
	defaultLocale string
	translations  post.PostTranslations
	deleted       bool
	// tracked slugs ever owned by this post (to verify 1-hop or 404 on every past slug)
	everSlugs []string
}

type modelDenorm struct {
	commentSlugs    map[uuid.UUID][]string
	notifSlugs      map[uuid.UUID][]string
	notifTitles     map[uuid.UUID][]string
	chatSharedSlugs map[uuid.UUID][]string
}

type slugLifecycleModel struct {
	posts   map[uuid.UUID]*modelPost
	history map[string]uuid.UUID // slug -> post_id (mirrors post_slug_history PK)
	cache   *postcache.Cache
	denorm  modelDenorm
}

func newSlugLifecycleModel() *slugLifecycleModel {
	return &slugLifecycleModel{
		posts:   make(map[uuid.UUID]*modelPost),
		history: make(map[string]uuid.UUID),
		cache:   postcache.New(),
		denorm: modelDenorm{
			commentSlugs:    make(map[uuid.UUID][]string),
			notifSlugs:      make(map[uuid.UUID][]string),
			notifTitles:     make(map[uuid.UUID][]string),
			chatSharedSlugs: make(map[uuid.UUID][]string),
		},
	}
}

func (m *slugLifecycleModel) isTakenByOtherActive(candidate string, selfID uuid.UUID) bool {
	for id, p := range m.posts {
		if !p.deleted && id != selfID && p.slug == candidate {
			return true
		}
	}
	if ownerID, ok := m.history[candidate]; ok {
		if p, exists := m.posts[ownerID]; exists && !p.deleted && ownerID != selfID {
			return true
		}
	}
	return false
}

func (m *slugLifecycleModel) resolveFree(candidate string, selfID uuid.UUID) string {
	trySlug := candidate
	for suffix := 2; ; suffix++ {
		if !m.isTakenByOtherActive(trySlug, selfID) {
			return trySlug
		}
		trySlug = fmt.Sprintf("%s-%d", candidate, suffix)
	}
}

func (m *slugLifecycleModel) resolveActive(raw string) (*modelPost, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, ""
	}
	if id, err := uuid.Parse(trimmed); err == nil {
		if p, ok := m.posts[id]; ok && !p.deleted {
			return p, ""
		}
	}
	formatted := utilrs.FormatSlugStr(trimmed)
	// Priority 1: exact canonical posts.slug
	for _, p := range m.posts {
		if !p.deleted && p.slug == trimmed {
			return p, ""
		}
	}
	if formatted != trimmed {
		for _, p := range m.posts {
			if !p.deleted && p.slug == formatted {
				return p, ""
			}
		}
	}
	// Priority 2: 1-hop post_slug_history
	if pid, ok := m.history[trimmed]; ok {
		if p, exists := m.posts[pid]; exists && !p.deleted {
			return p, trimmed
		}
	}
	if formatted != trimmed {
		if pid, ok := m.history[formatted]; ok {
			if p, exists := m.posts[pid]; exists && !p.deleted {
				return p, formatted
			}
		}
	}
	return nil, ""
}

func (m *slugLifecycleModel) createPost(id, userID uuid.UUID, title, defaultLocale string, tr post.PostTranslations, legacySlug string) *modelPost {
	slugVal := legacySlug
	if slugVal == "" {
		slugVal = buildUniquePostSlug(id, title, tr)
	}
	slugVal = m.resolveFree(slugVal, id)
	delete(m.history, slugVal)
	trCopy := make(post.PostTranslations, len(tr))
	for k, v := range tr {
		trCopy[k] = v
	}
	p := &modelPost{
		id:            id,
		userID:        userID,
		createdAt:     time.Now().UTC(),
		title:         title,
		description:   "desc",
		content:       "<p>body</p>",
		slug:          slugVal,
		defaultLocale: defaultLocale,
		translations:  trCopy,
		everSlugs:     []string{slugVal},
	}
	m.posts[id] = p
	m.denorm.commentSlugs[id] = []string{slugVal, slugVal}
	m.denorm.notifSlugs[id] = []string{slugVal}
	m.denorm.notifTitles[id] = []string{title}
	m.denorm.chatSharedSlugs[id] = []string{slugVal}
	return p
}

func (m *slugLifecycleModel) warmCache(p *modelPost, alias string) {
	body := []byte(fmt.Sprintf(`{"id":"%s","slug":"%s","title":%q}`, p.id, p.slug, p.title))
	payload := postcache.NewCachedPayload(body, "")
	keys := []string{p.slug, p.id.String()}
	if alias != "" {
		keys = append(keys, alias)
	}
	m.cache.PutDetail(payload, keys...)
	cmtBody := []byte(fmt.Sprintf(`{"postId":"%s","postSlug":"%s"}`, p.id, p.slug))
	m.cache.PutComments(postcache.CachedCommentEntry{AnonBody: cmtBody}, keys...)
}

func (m *slugLifecycleModel) historyFor(postID uuid.UUID) []string {
	out := []string{}
	for s, pid := range m.history {
		if pid == postID {
			out = append(out, s)
		}
	}
	return out
}

func (m *slugLifecycleModel) updatePost(t *testing.T, id uuid.UUID, reqRef, newTitle, newDesc, newContent, newDefaultLocale string, newTr post.PostTranslations) {
	t.Helper()
	p := m.posts[id]
	if p == nil || p.deleted {
		return
	}
	prevID := p.id
	prevUser := p.userID
	prevCreated := p.createdAt
	prevSlug := p.slug
	prevHistCount := len(m.historyFor(id))

	prevBase := computePostSlugBase(p.title, p.translations)
	nextBase := computePostSlugBase(newTitle, newTr)

	nextSlug := prevSlug
	if prevBase != nextBase {
		cand := buildUniquePostSlug(p.id, newTitle, newTr)
		if cand != prevSlug {
			nextSlug = m.resolveFree(cand, p.id)
		}
	}

	slugChanged := nextSlug != prevSlug
	if prevBase == nextBase && slugChanged {
		t.Fatalf("NO-CHURN VIOLATION: prevBase==nextBase (%q) yet slug changed %q -> %q", prevBase, prevSlug, nextSlug)
	}

	if slugChanged {
		delete(m.history, nextSlug)
		m.history[prevSlug] = p.id
		if !slices.Contains(p.everSlugs, nextSlug) {
			p.everSlugs = append(p.everSlugs, nextSlug)
		}
	}

	p.slug = nextSlug
	p.title = newTitle
	p.description = newDesc
	p.content = newContent
	p.defaultLocale = newDefaultLocale
	trCopy := make(post.PostTranslations, len(newTr))
	for k, v := range newTr {
		trCopy[k] = v
	}
	p.translations = trCopy

	if slugChanged {
		for i := range m.denorm.commentSlugs[id] {
			m.denorm.commentSlugs[id][i] = nextSlug
		}
		for i := range m.denorm.notifSlugs[id] {
			m.denorm.notifSlugs[id][i] = nextSlug
		}
		for i := range m.denorm.notifTitles[id] {
			m.denorm.notifTitles[id][i] = newTitle
		}
		for i := range m.denorm.chatSharedSlugs[id] {
			m.denorm.chatSharedSlugs[id][i] = nextSlug
		}
	} else {
		for i := range m.denorm.notifTitles[id] {
			m.denorm.notifTitles[id][i] = newTitle
		}
	}

	if prevBase == nextBase && len(m.historyFor(id)) != prevHistCount {
		t.Fatalf("NO-CHURN HISTORY VIOLATION: hist count changed from %d to %d when prevBase==nextBase", prevHistCount, len(m.historyFor(id)))
	}
	if p.id != prevID || p.userID != prevUser || !p.createdAt.Equal(prevCreated) {
		t.Fatal("IMMUTABILITY VIOLATION on id/userID/createdAt")
	}

	histSlugs := m.historyFor(id)
	rawKeys := append([]string{nextSlug, prevSlug, id.String(), reqRef}, histSlugs...)
	allKeys := buildPostCacheKeys(rawKeys...)
	m.cache.InvalidateDetail(allKeys...)
	freshBody := []byte(fmt.Sprintf(`{"id":"%s","slug":"%s","title":%q}`, p.id, p.slug, p.title))
	m.cache.PutDetail(postcache.NewCachedPayload(freshBody, ""), nextSlug, id.String())
	if slugChanged {
		m.cache.InvalidateCommentsForPost(allKeys...)
	}
}

func (m *slugLifecycleModel) deletePost(id uuid.UUID, reqRef string) {
	p := m.posts[id]
	if p == nil || p.deleted {
		return
	}
	p.deleted = true
	histSlugs := m.historyFor(id)
	rawKeys := append([]string{p.slug, id.String(), reqRef}, histSlugs...)
	allKeys := buildPostCacheKeys(rawKeys...)
	m.cache.InvalidateDetail(allKeys...)
	m.cache.InvalidateCommentsForPost(allKeys...)
}

func (m *slugLifecycleModel) assertAllInvariants(t *testing.T, seq, step int) {
	t.Helper()

	// 1. Global uniqueness across ALL active canonical slugs + ALL active historical slugs.
	ownerBySlug := make(map[string]uuid.UUID)
	for id, p := range m.posts {
		if p.deleted {
			continue
		}
		if prevOwner, dup := ownerBySlug[p.slug]; dup {
			t.Fatalf("seq=%d step=%d COLLISION: active canonical slug %q owned by both %s and %s", seq, step, p.slug, prevOwner, id)
		}
		ownerBySlug[p.slug] = id
	}
	for histSlug, pid := range m.history {
		p, ok := m.posts[pid]
		if !ok || p.deleted {
			continue
		}
		// 2. Zero self-loops: canonical slug must never appear in post_slug_history for its active post.
		if histSlug == p.slug {
			t.Fatalf("seq=%d step=%d SELF-LOOP: post %s has canonical slug %q inside post_slug_history", seq, step, pid, histSlug)
		}
		if prevOwner, dup := ownerBySlug[histSlug]; dup {
			t.Fatalf("seq=%d step=%d COLLISION: active historical slug %q (post %s) collides with %s", seq, step, histSlug, pid, prevOwner)
		}
		ownerBySlug[histSlug] = pid

		// 3. 1-hop resolution: every active historical slug resolves directly to its post's current canonical slug.
		resolved, _ := m.resolveActive(histSlug)
		if resolved == nil || resolved.id != pid || resolved.slug != p.slug {
			t.Fatalf("seq=%d step=%d BROKEN 1-HOP: histSlug=%q resolved=%v, want post=%s slug=%q", seq, step, histSlug, resolved, pid, p.slug)
		}
	}

	// 4. Every active post resolves by canonical slug and UUID; denormalized tables match canonical slug; cache is fresh.
	for id, p := range m.posts {
		if !p.deleted {
			if r, _ := m.resolveActive(p.slug); r == nil || r.id != id || r.slug != p.slug {
				t.Fatalf("seq=%d step=%d canonical lookup failed for %q", seq, step, p.slug)
			}
			if r, _ := m.resolveActive(id.String()); r == nil || r.id != id || r.slug != p.slug {
				t.Fatalf("seq=%d step=%d UUID lookup failed for %s", seq, step, id)
			}
			for _, cs := range m.denorm.commentSlugs[id] {
				if cs != p.slug {
					t.Fatalf("seq=%d step=%d stale comment post_slug %q != %q", seq, step, cs, p.slug)
				}
			}
			for _, ns := range m.denorm.notifSlugs[id] {
				if ns != p.slug {
					t.Fatalf("seq=%d step=%d stale notif post_slug %q != %q", seq, step, ns, p.slug)
				}
			}
			for _, nt := range m.denorm.notifTitles[id] {
				if nt != p.title {
					t.Fatalf("seq=%d step=%d stale notif post_title %q != %q", seq, step, nt, p.title)
				}
			}
			for _, ms := range m.denorm.chatSharedSlugs[id] {
				if ms != p.slug {
					t.Fatalf("seq=%d step=%d stale chat shared_post_slug %q != %q", seq, step, ms, p.slug)
				}
			}
			// Check L1 detail & comment cache has zero stale payload for canonical, UUID, and all historical slugs.
			checkKeys := append([]string{p.slug, id.String()}, m.historyFor(id)...)
			for _, k := range checkKeys {
				if cached, ok := m.cache.GetDetail(k); ok {
					var parsed struct {
						ID    string `json:"id"`
						Slug  string `json:"slug"`
						Title string `json:"title"`
					}
					if err := json.Unmarshal(cached.Body, &parsed); err != nil || parsed.ID != id.String() || parsed.Slug != p.slug || parsed.Title != p.title {
						t.Fatalf("seq=%d step=%d STALE L1 DETAIL key=%q body=%s want id=%s slug=%q title=%q", seq, step, k, string(cached.Body), id, p.slug, p.title)
					}
				}
				if cmtCached, ok := m.cache.GetComments(k); ok {
					var parsed struct {
						PostID   string `json:"postId"`
						PostSlug string `json:"postSlug"`
					}
					if err := json.Unmarshal(cmtCached.AnonBody, &parsed); err != nil || parsed.PostID != id.String() || parsed.PostSlug != p.slug {
						t.Fatalf("seq=%d step=%d STALE L1 COMMENTS key=%q body=%s want postSlug=%q", seq, step, k, string(cmtCached.AnonBody), p.slug)
					}
				}
			}
		} else {
			// 5. Soft-deleted posts MUST resolve to 404 on canonical and every un-reclaimed historical slug,
			// and MUST NOT have stale cache entries pointing to the deleted post.
			if r, _ := m.resolveActive(id.String()); r != nil {
				t.Fatalf("seq=%d step=%d deleted post UUID %s still resolved!", seq, step, id)
			}
			for _, s := range p.everSlugs {
				if _, reclaimed := ownerBySlug[s]; reclaimed {
					continue
				}
				if r, _ := m.resolveActive(s); r != nil {
					t.Fatalf("seq=%d step=%d deleted post slug %q still resolved to %s!", seq, step, s, r.id)
				}
				if cached, ok := m.cache.GetDetail(s); ok {
					if strings.Contains(string(cached.Body), id.String()) {
						t.Fatalf("seq=%d step=%d STALE L1 DETAIL for deleted post %s under %q", seq, step, id, s)
					}
				}
				if cmtCached, ok := m.cache.GetComments(s); ok {
					if strings.Contains(string(cmtCached.AnonBody), id.String()) {
						t.Fatalf("seq=%d step=%d STALE L1 COMMENTS for deleted post %s under %q", seq, step, id, s)
					}
				}
			}
		}
	}
}

func makeCollidingSuffixUUID(rng *rand.Rand, sharedTail string) uuid.UUID {
	u := base.GenerateUUID()
	hexStr := strings.ReplaceAll(u.String(), "-", "")
	combined := hexStr[:24] + sharedTail
	formatted := combined[0:8] + "-" + combined[8:12] + "-" + combined[12:16] + "-" + combined[16:20] + "-" + combined[20:32]
	return uuid.MustParse(formatted)
}

// TestSlugLifecycleStateMachineProperty1500Sequences executes 1,500 deterministic-seed random
// multi-step operation sequences (>20,000 operations total) exercising every slug transition,
// no-churn edit, multi-hop chain, revert, legacy slug, locale switch, cross-post collision,
// soft-delete, and L1 cache invalidation invariant.
func TestSlugLifecycleStateMachineProperty1500Sequences(t *testing.T) {
	const numSequences = 1500
	rng := rand.New(rand.NewPCG(20261229, 1337))
	userID := base.GenerateUUID()
	totalOps := 0
	totalTransitions := 0
	totalNoChurn := 0
	totalReverts := 0
	totalCollisions := 0
	totalDeletes := 0

	for seq := 0; seq < numSequences; seq++ {
		m := newSlugLifecycleModel()
		sharedTail := fmt.Sprintf("%08x", rng.Uint32())
		postIDs := make([]uuid.UUID, 0, 6)

		// Seed 2 to 4 initial posts (including colliding suffixes and legacy slugs without -8hex).
		initCount := 2 + rng.IntN(3)
		for i := 0; i < initCount; i++ {
			var pid uuid.UUID
			if i < 2 {
				pid = makeCollidingSuffixUUID(rng, sharedTail)
			} else {
				pid = base.GenerateUUID()
			}
			title := propTitleCatalog[rng.IntN(len(propTitleCatalog))]
			tr := post.PostTranslations{
				"vi": {Title: title, Description: "d", Content: "<p>c</p>"},
				"en": {Title: "English " + strconv.Itoa(i), Description: "d", Content: "<p>c</p>"},
			}
			legacySlug := ""
			if i == 0 && seq%3 == 0 {
				legacySlug = computePostSlugBase(title, tr)
				if legacySlug == "" {
					legacySlug = "legacy-post"
				}
			}
			p := m.createPost(pid, userID, title, "vi", tr, legacySlug)
			m.warmCache(p, "")
			postIDs = append(postIDs, pid)
			totalOps++
		}
		m.assertAllInvariants(t, seq, 0)

		steps := 12 + rng.IntN(7)
		for step := 1; step <= steps; step++ {
			activeIDs := make([]uuid.UUID, 0, len(postIDs))
			for _, pid := range postIDs {
				if !m.posts[pid].deleted {
					activeIDs = append(activeIDs, pid)
				}
			}
			if len(activeIDs) == 0 {
				// Re-create a post (possibly colliding with soft-deleted post's old slug!).
				pid := makeCollidingSuffixUUID(rng, sharedTail)
				title := propTitleCatalog[rng.IntN(len(propTitleCatalog))]
				tr := post.PostTranslations{"vi": {Title: title, Description: "d", Content: "<p>c</p>"}}
				p := m.createPost(pid, userID, title, "vi", tr, "")
				m.warmCache(p, "")
				postIDs = append(postIDs, pid)
				totalOps++
				m.assertAllInvariants(t, seq, step)
				continue
			}

			targetID := activeIDs[rng.IntN(len(activeIDs))]
			p := m.posts[targetID]
			// Warm cache via random canonical or historical alias before mutating.
			hist := m.historyFor(targetID)
			reqRef := p.slug
			if len(hist) > 0 && rng.IntN(2) == 0 {
				reqRef = hist[rng.IntN(len(hist))]
				m.warmCache(p, reqRef)
			} else {
				m.warmCache(p, "")
			}

			op := rng.IntN(10)
			switch op {
			case 0, 1, 2: // Rename title (multi-hop A -> B -> C -> D or collision attempt)
				newTitle := propTitleCatalog[rng.IntN(len(propTitleCatalog))]
				newTr := make(post.PostTranslations, len(p.translations))
				for k, v := range p.translations {
					newTr[k] = v
				}
				newTr[p.defaultLocale] = post.PostTranslation{Title: newTitle, Description: "desc2", Content: "<p>body2</p>"}
				prevSlug := p.slug
				prevBase := computePostSlugBase(p.title, p.translations)
				nextBase := computePostSlugBase(newTitle, newTr)
				cand := buildUniquePostSlug(p.id, newTitle, newTr)
				if prevBase != nextBase && m.isTakenByOtherActive(cand, p.id) {
					totalCollisions++
				}
				m.updatePost(t, targetID, reqRef, newTitle, "desc2", "<p>body2</p>", p.defaultLocale, newTr)
				if p.slug != prevSlug {
					totalTransitions++
				} else {
					totalNoChurn++
				}
			case 3: // Revert to an earlier historical slug (A -> B -> A)
				if len(hist) > 0 {
					// Pick a title that regenerates an existing historical base if possible, else first title.
					revertTitle := propTitleCatalog[0]
					for _, candTitle := range propTitleCatalog {
						trTest := post.PostTranslations{p.defaultLocale: {Title: candTitle, Description: "d", Content: "<p>c</p>"}}
						if slices.Contains(hist, buildUniquePostSlug(p.id, candTitle, trTest)) {
							revertTitle = candTitle
							break
						}
					}
					newTr := post.PostTranslations{p.defaultLocale: {Title: revertTitle, Description: "rev", Content: "<p>rev</p>"}}
					prevSlug := p.slug
					m.updatePost(t, targetID, reqRef, revertTitle, "rev", "<p>rev</p>", p.defaultLocale, newTr)
					if p.slug != prevSlug {
						totalReverts++
						totalTransitions++
					}
				} else {
					totalNoChurn++
				}
			case 4: // Content/description-only no-op edit (strict no-churn)
				m.updatePost(t, targetID, reqRef, p.title, fmt.Sprintf("desc-%d", step), fmt.Sprintf("<p>body-%d</p>", step), p.defaultLocale, p.translations)
				totalNoChurn++
			case 5: // Punctuation/casing/whitespace-only edit (strict no-churn)
				mutTitle := "  " + strings.ToUpper(p.title) + "!!!  "
				newTr := make(post.PostTranslations, len(p.translations))
				for k, v := range p.translations {
					newTr[k] = v
				}
				newTr[p.defaultLocale] = post.PostTranslation{Title: mutTitle, Description: p.description, Content: p.content}
				m.updatePost(t, targetID, reqRef, mutTitle, p.description, p.content, p.defaultLocale, newTr)
				totalNoChurn++
			case 6: // Secondary-locale edit
				secLoc := "en"
				if p.defaultLocale == "en" {
					secLoc = "vi"
				}
				newTr := make(post.PostTranslations, len(p.translations))
				for k, v := range p.translations {
					newTr[k] = v
				}
				newTr[secLoc] = post.PostTranslation{
					Title:       propTitleCatalog[rng.IntN(len(propTitleCatalog))],
					Description: "sec-desc",
					Content:     "<p>sec-body</p>",
				}
				prevSlug := p.slug
				m.updatePost(t, targetID, reqRef, p.title, p.description, p.content, p.defaultLocale, newTr)
				if p.slug != prevSlug {
					totalTransitions++
				} else {
					totalNoChurn++
				}
			case 7: // defaultLocale switch (vi <-> en <-> ja)
				locales := [3]string{"vi", "en", "ja"}
				newLoc := locales[rng.IntN(3)]
				newTitle := propTitleCatalog[rng.IntN(len(propTitleCatalog))]
				newTr := make(post.PostTranslations, len(p.translations))
				for k, v := range p.translations {
					newTr[k] = v
				}
				newTr[newLoc] = post.PostTranslation{Title: newTitle, Description: "loc-d", Content: "<p>loc-c</p>"}
				prevSlug := p.slug
				m.updatePost(t, targetID, reqRef, newTitle, "loc-d", "<p>loc-c</p>", newLoc, newTr)
				if p.slug != prevSlug {
					totalTransitions++
				} else {
					totalNoChurn++
				}
			case 8: // Deliberate cross-post collision attempt against another active post's title
				if len(activeIDs) >= 2 {
					other := m.posts[activeIDs[(rng.IntN(len(activeIDs)-1)+1)%len(activeIDs)]]
					if other.id == targetID {
						other = m.posts[activeIDs[0]]
					}
					newTr := post.PostTranslations{p.defaultLocale: {Title: other.title, Description: "col", Content: "<p>col</p>"}}
					prevSlug := p.slug
					m.updatePost(t, targetID, reqRef, other.title, "col", "<p>col</p>", p.defaultLocale, newTr)
					totalCollisions++
					if p.slug != prevSlug {
						totalTransitions++
					}
				}
			case 9: // Soft-delete or create another colliding post
				if len(activeIDs) >= 2 && rng.IntN(2) == 0 {
					m.deletePost(targetID, reqRef)
					totalDeletes++
				} else {
					pid := makeCollidingSuffixUUID(rng, sharedTail)
					title := propTitleCatalog[rng.IntN(len(propTitleCatalog))]
					tr := post.PostTranslations{"vi": {Title: title, Description: "d", Content: "<p>c</p>"}}
					np := m.createPost(pid, userID, title, "vi", tr, "")
					m.warmCache(np, "")
					postIDs = append(postIDs, pid)
				}
			}

			totalOps++
			m.assertAllInvariants(t, seq, step)
		}
	}

	t.Logf("Property state-machine PASSED: sequences=%d totalOps=%d transitions=%d noChurn=%d reverts=%d collisions=%d deletes=%d",
		numSequences, totalOps, totalTransitions, totalNoChurn, totalReverts, totalCollisions, totalDeletes)
}

// miniValkeyServer is a minimal in-process RESP2 server for deterministic Valkey cache & Pub/Sub verification.
type miniValkeyServer struct {
	ln        net.Listener
	mu        sync.Mutex
	store     map[string][]byte
	published []struct {
		channel string
		data    string
	}
	closed bool
}

func startMiniValkey(t *testing.T) (*miniValkeyServer, *redisclient.Client) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("miniValkey listen: %v", err)
	}
	srv := &miniValkeyServer{
		ln:    ln,
		store: make(map[string][]byte),
	}
	go srv.acceptLoop()
	t.Cleanup(func() {
		srv.mu.Lock()
		srv.closed = true
		srv.mu.Unlock()
		_ = ln.Close()
	})

	rc, err := redisclient.New(config.RedisConfig{
		URL: fmt.Sprintf("redis://%s/0", ln.Addr().String()),
	})
	if err != nil {
		t.Fatalf("redisclient.New(miniValkey): %v", err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	return srv, rc
}

func (s *miniValkeyServer) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *miniValkeyServer) readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if line == "" {
		return nil, io.EOF
	}
	if line[0] != '*' {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, io.EOF
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hdr = strings.TrimRight(hdr, "\r\n")
		if len(hdr) == 0 || hdr[0] != '$' {
			return nil, io.EOF
		}
		sz, err := strconv.Atoi(hdr[1:])
		if err != nil || sz < 0 {
			return nil, io.EOF
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:sz]))
	}
	return args, nil
}

func (s *miniValkeyServer) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	w := bufio.NewWriter(conn)
	for {
		args, err := s.readRESPCommand(r)
		if err != nil || len(args) == 0 {
			return
		}
		cmd := strings.ToUpper(args[0])
		switch cmd {
		case "HELLO":
			_, _ = w.WriteString("-ERR unknown command 'HELLO'\r\n")
		case "CLIENT", "AUTH", "SELECT":
			_, _ = w.WriteString("+OK\r\n")
		case "PING":
			_, _ = w.WriteString("+PONG\r\n")
		case "QUIT":
			_, _ = w.WriteString("+OK\r\n")
			_ = w.Flush()
			return
		case "GET":
			if len(args) < 2 {
				_, _ = w.WriteString("$-1\r\n")
				break
			}
			s.mu.Lock()
			val, ok := s.store[args[1]]
			s.mu.Unlock()
			if !ok {
				_, _ = w.WriteString("$-1\r\n")
			} else {
				_, _ = fmt.Fprintf(w, "$%d\r\n%s\r\n", len(val), string(val))
			}
		case "MGET":
			_, _ = fmt.Fprintf(w, "*%d\r\n", len(args)-1)
			s.mu.Lock()
			for _, k := range args[1:] {
				if val, ok := s.store[k]; ok {
					_, _ = fmt.Fprintf(w, "$%d\r\n%s\r\n", len(val), string(val))
				} else {
					_, _ = w.WriteString("$-1\r\n")
				}
			}
			s.mu.Unlock()
		case "SET":
			if len(args) >= 3 {
				cp := []byte(args[2])
				s.mu.Lock()
				s.store[args[1]] = cp
				s.mu.Unlock()
			}
			_, _ = w.WriteString("+OK\r\n")
		case "DEL":
			removed := 0
			s.mu.Lock()
			for _, k := range args[1:] {
				if _, ok := s.store[k]; ok {
					delete(s.store, k)
					removed++
				}
			}
			s.mu.Unlock()
			_, _ = fmt.Fprintf(w, ":%d\r\n", removed)
		case "INCR":
			var next int64 = 1
			if len(args) >= 2 {
				s.mu.Lock()
				if cur, ok := s.store[args[1]]; ok {
					if v, err := strconv.ParseInt(string(cur), 10, 64); err == nil {
						next = v + 1
					}
				}
				s.store[args[1]] = []byte(strconv.FormatInt(next, 10))
				s.mu.Unlock()
			}
			_, _ = fmt.Fprintf(w, ":%d\r\n", next)
		case "EXISTS":
			cnt := 0
			s.mu.Lock()
			for _, k := range args[1:] {
				if _, ok := s.store[k]; ok {
					cnt++
				}
			}
			s.mu.Unlock()
			_, _ = fmt.Fprintf(w, ":%d\r\n", cnt)
		case "PUBLISH":
			if len(args) >= 3 {
				s.mu.Lock()
				s.published = append(s.published, struct {
					channel string
					data    string
				}{channel: args[1], data: args[2]})
				s.mu.Unlock()
			}
			_, _ = w.WriteString(":1\r\n")
		case "SUBSCRIBE":
			for i, ch := range args[1:] {
				_, _ = fmt.Fprintf(w, "*3\r\n$9\r\nsubscribe\r\n$%d\r\n%s\r\n:%d\r\n", len(ch), ch, i+1)
			}
		default:
			_, _ = w.WriteString("+OK\r\n")
		}
		if err := w.Flush(); err != nil {
			return
		}
	}
}

func (s *miniValkeyServer) get(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.store[key]
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, true
}

// TestSlugLifecycleLiveDBPropertyFuzzer runs 1,050 deterministic-seed operations against real
// PostgreSQL, real HTTP handlers, real L1 postcache.Cache, and a real Valkey/RESP client across
// colliding posts, legacy slugs, comments, notifications, and chat_messages, verifying all DB,
// denormalized-table, L1 cache, and Valkey invariants at every step.
func TestSlugLifecycleLiveDBPropertyFuzzer(t *testing.T) {
	dbURL := strings.TrimSpace(os.Getenv("DATABASE_URL"))
	if dbURL == "" {
		dbURL = "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog?connect_timeout=2"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	tmpSchema := fmt.Sprintf("test_slug_fuzzer_%d", time.Now().UnixNano())
	adminPool, err := db.CreateLazyPool(ctx, dbURL)
	if err != nil {
		t.Skipf("skipping live DB fuzzer: %v", err)
	}
	adminConn, err := adminPool.Acquire(ctx)
	if err != nil {
		adminPool.Close()
		t.Skipf("skipping live DB fuzzer (DB unreachable): %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("CREATE SCHEMA %s", tmpSchema)); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("create schema: %v", err)
	}
	if _, err := adminConn.Exec(ctx, fmt.Sprintf("SET search_path TO %s", tmpSchema)); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("set search_path: %v", err)
	}
	if err := db.EnsureSchema(ctx, adminConn); err != nil {
		adminConn.Release()
		adminPool.Close()
		t.Fatalf("EnsureSchema: %v", err)
	}
	adminConn.Release()

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cleanCancel()
		_, _ = adminPool.Exec(cleanCtx, fmt.Sprintf("DROP SCHEMA IF EXISTS %s CASCADE", tmpSchema))
		adminPool.Close()
	})

	sep := "?"
	if strings.Contains(dbURL, "?") {
		sep = "&"
	}
	pool, err := db.CreateLazyPool(ctx, dbURL+sep+"search_path="+tmpSchema)
	if err != nil {
		t.Fatalf("scoped pool: %v", err)
	}
	t.Cleanup(pool.Close)

	valkeySrv, rc := startMiniValkey(t)
	st := newTestState("fuzzer-live-secret")
	st.DB = pool
	st.Redis = rc
	st.Realtime = realtime.NewRealtimeHub()
	st.PostCache = postcache.New()

	mux := http.NewServeMux()
	RegisterRoutes(mux, st)
	app := middleware.NewExpressApp(middleware.WrapServeMux(mux), "http://localhost:3000")

	// Seed 2 users + 1 chat conversation.
	authorID := base.GenerateUUID()
	commenterID := base.GenerateUUID()
	now := time.Now().UTC()
	for _, u := range []user.UserDoc{
		{ID: authorID, Username: "fuzzauthor", Email: "fuzzauthor@test.local", FullName: "Fuzz Author", EmailVerified: true, CreatedAt: now, UpdatedAt: now},
		{ID: commenterID, Username: "fuzzreader", Email: "fuzzreader@test.local", FullName: "Fuzz Reader", EmailVerified: true, CreatedAt: now, UpdatedAt: now},
	} {
		if appErr := u.Insert(ctx, pool); appErr != nil {
			t.Fatalf("insert user: %v", appErr)
		}
	}
	convID := base.GenerateUUID()
	if _, err := pool.Exec(ctx, `INSERT INTO chat_conversations (id, kind, title, creator_id) VALUES ($1, 'group', 'Fuzz Group', $2)`, convID, authorID); err != nil {
		t.Fatalf("seed conv: %v", err)
	}
	tok, _ := middleware.SignJWT(middleware.JwtUser{Username: "fuzzauthor", Email: "fuzzauthor@test.local", ID: authorID}, st.Config.AccessTokenSecret)

	type trackedPost struct {
		id        uuid.UUID
		createdAt time.Time
		slug      string
		title     string
		deleted   bool
		everSlugs []string
	}

	rng := rand.New(rand.NewPCG(20261229, 9001))
	sharedTail := "cafebabe"
	tracked := make([]*trackedPost, 0, 10)

	seedPost := func(pid uuid.UUID, title, explicitSlug string) *trackedPost {
		t.Helper()
		tr := post.PostTranslations{
			"vi": {Title: title, Description: "Initial desc", Content: "<p>Initial body</p>"},
			"en": {Title: "English Init", Description: "EN desc", Content: "<p>EN body</p>"},
		}
		pslug := explicitSlug
		if pslug == "" {
			pslug = buildUniquePostSlug(pid, title, tr)
		}
		doc := post.PostDoc{
			ID:            pid,
			UserID:        &authorID,
			Title:         title,
			Content:       "<p>Initial body</p>",
			Description:   "Initial desc",
			Image:         "https://example.com/img.png",
			Categories:    []string{"Go"},
			Slug:          pslug,
			DefaultLocale: "vi",
			Translations:  tr,
			CreatedAt:     now.Truncate(time.Microsecond),
			UpdatedAt:     now.Truncate(time.Microsecond),
		}
		if appErr := post.InsertActiveWithUniqueSlug(ctx, pool, &doc); appErr != nil {
			t.Fatalf("InsertActiveWithUniqueSlug: %v", appErr)
		}
		// Seed comment, notification, and shared-post chat message referencing this post.
		cmt := comment.CommentDoc{
			ID: base.GenerateUUID(), PostID: doc.ID, PostSlug: doc.Slug,
			UserID: commenterID, AuthorUsername: "fuzzreader", AuthorFullName: "Fuzz Reader",
			Content: "Nice post!", MentionedUsernames: []string{}, LikeUserIDs: []uuid.UUID{},
			CreatedAt: now, UpdatedAt: now,
		}
		if appErr := cmt.Insert(ctx, pool); appErr != nil {
			t.Fatalf("insert comment: %v", appErr)
		}
		notif := notification.NotificationDoc{
			ID: base.GenerateUUID(), RecipientUserID: authorID, ActorUserID: commenterID,
			ActorUsername: "fuzzreader", ActorFullName: "Fuzz Reader", Kind: "post_comment",
			PostID: doc.ID, PostSlug: doc.Slug, PostTitle: doc.Title, CommentID: cmt.ID,
			Preview: "Nice post!", CreatedAt: now,
		}
		if appErr := notif.Insert(ctx, pool); appErr != nil {
			t.Fatalf("insert notif: %v", appErr)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO chat_messages (id, conversation_id, sender_id, sender_username, content, shared_post_id, shared_post_slug, shared_post_title) VALUES ($1, $2, $3, 'fuzzreader', 'check this', $4, $5, $6)`,
			base.GenerateUUID(), convID, commenterID, doc.ID, doc.Slug, doc.Title,
		); err != nil {
			t.Fatalf("insert chat_message: %v", err)
		}
		tp := &trackedPost{id: doc.ID, createdAt: doc.CreatedAt, slug: doc.Slug, title: doc.Title, everSlugs: []string{doc.Slug}}
		tracked = append(tracked, tp)
		return tp
	}

	// Seed 6 posts: 3 sharing identical trailing 8-hex suffix (collision stress!), 1 legacy without suffix, 2 normal.
	seedPost(makeCollidingSuffixUUID(rng, sharedTail), "Alpha Release Notes", "")
	seedPost(makeCollidingSuffixUUID(rng, sharedTail), "Beta Launch Guide", "")
	seedPost(makeCollidingSuffixUUID(rng, sharedTail), "Gamma Deep Dive", "")
	seedPost(base.GenerateUUID(), "Legacy Article Title", "legacy-article-title")
	seedPost(base.GenerateUUID(), "Kiến trúc Backend Go 2026", "")
	seedPost(base.GenerateUUID(), "日本語タイトル", "")

	checkDBAndCacheInvariants := func(step int) {
		t.Helper()
		// 1. Zero self-loops in DB.
		var selfLoops int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM post_slug_history h JOIN posts p ON p.id = h.post_id WHERE p.deleted = FALSE AND h.slug = p.slug`).Scan(&selfLoops); err != nil || selfLoops != 0 {
			t.Fatalf("step=%d DB self-loops=%d err=%v", step, selfLoops, err)
		}
		// 2. Zero active cross-post collisions between posts.slug and active post_slug_history.slug.
		var crossCollisions int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM post_slug_history h JOIN posts hp ON hp.id = h.post_id JOIN posts cp ON cp.slug = h.slug WHERE hp.deleted = FALSE AND cp.deleted = FALSE AND cp.id <> h.post_id`).Scan(&crossCollisions); err != nil || crossCollisions != 0 {
			t.Fatalf("step=%d DB crossCollisions=%d err=%v", step, crossCollisions, err)
		}
		// 3. Zero stale denormalized slugs/titles across comments, notifications, chat_messages.
		var staleComments, staleNotifs, staleChat int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM comments c JOIN posts p ON p.id = c.post_id WHERE c.post_slug IS DISTINCT FROM p.slug`).Scan(&staleComments); err != nil || staleComments != 0 {
			t.Fatalf("step=%d stale comments.post_slug=%d err=%v", step, staleComments, err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notifications n JOIN posts p ON p.id = n.post_id WHERE n.post_slug IS DISTINCT FROM p.slug OR n.post_title IS DISTINCT FROM p.title`).Scan(&staleNotifs); err != nil || staleNotifs != 0 {
			t.Fatalf("step=%d stale notifications=%d err=%v", step, staleNotifs, err)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM chat_messages m JOIN posts p ON p.id = m.shared_post_id WHERE m.shared_post_slug IS DISTINCT FROM p.slug`).Scan(&staleChat); err != nil || staleChat != 0 {
			t.Fatalf("step=%d stale chat_messages.shared_post_slug=%d err=%v", step, staleChat, err)
		}

		// 4. Verify L1 and Valkey caches never hold stale slug/title for any tracked active post.
		detailVer := st.PostCache.DetailVersion(ctx, st.Redis)
		for _, tp := range tracked {
			if tp.deleted {
				continue
			}
			histSlugs, hErr := post.ListSlugHistory(ctx, pool, tp.id)
			if hErr != nil {
				t.Fatalf("step=%d ListSlugHistory: %v", step, hErr)
			}
			checkKeys := append([]string{tp.slug, tp.id.String()}, histSlugs...)
			for _, k := range checkKeys {
				if cached, ok := st.PostCache.GetDetail(k); ok {
					var parsed struct {
						ID    string `json:"id"`
						Slug  string `json:"slug"`
						Title string `json:"title"`
					}
					if err := json.Unmarshal(cached.Body, &parsed); err != nil || parsed.ID != tp.id.String() || parsed.Slug != tp.slug || parsed.Title != tp.title {
						t.Fatalf("step=%d STALE L1 key=%q got=%+v want id=%s slug=%q title=%q", step, k, parsed, tp.id, tp.slug, tp.title)
					}
				}
				if rawVal, ok := valkeySrv.get(redisclient.KeyPostDetail(detailVer, k)); ok {
					var parsed struct {
						ID    string `json:"id"`
						Slug  string `json:"slug"`
						Title string `json:"title"`
					}
					if err := json.Unmarshal(rawVal, &parsed); err != nil || parsed.ID != tp.id.String() || parsed.Slug != tp.slug || parsed.Title != tp.title {
						t.Fatalf("step=%d STALE VALKEY key=%q got=%+v want id=%s slug=%q title=%q", step, k, parsed, tp.id, tp.slug, tp.title)
					}
				}
			}
		}
	}

	const totalLiveOps = 1050
	httpOps := 0
	for step := 1; step <= totalLiveOps; step++ {
		active := make([]*trackedPost, 0, len(tracked))
		for _, tp := range tracked {
			if !tp.deleted {
				active = append(active, tp)
			}
		}
		if len(active) < 3 {
			// Keep at least 3 active colliding posts alive across all 1,050 ops.
			seedPost(makeCollidingSuffixUUID(rng, sharedTail), propTitleCatalog[rng.IntN(len(propTitleCatalog))], "")
			continue
		}

		tp := active[rng.IntN(len(active))]
		hist, hErr := post.ListSlugHistory(ctx, pool, tp.id)
		if hErr != nil {
			t.Fatalf("step=%d ListSlugHistory: %v", step, hErr)
		}

		ref := tp.slug
		if len(hist) > 0 && rng.IntN(2) == 0 {
			ref = hist[rng.IntN(len(hist))]
		} else if rng.IntN(5) == 0 {
			ref = tp.id.String()
		}

		op := rng.IntN(10)
		switch {
		case op <= 4: // HTTP PUT or PATCH rename/edit (using canonical, historical, or UUID ref!)
			method := http.MethodPatch
			if op%2 == 0 {
				method = http.MethodPut
			}
			var payload map[string]any
			switch op {
			case 0: // Full title rename (often colliding across posts)
				newTitle := propTitleCatalog[rng.IntN(len(propTitleCatalog))]
				payload = map[string]any{
					"title":       newTitle,
					"description": fmt.Sprintf("Desc step %d", step),
					"content":     fmt.Sprintf("<p>Body step %d</p>", step),
				}
			case 1: // No-op description/content PATCH (no-churn)
				payload = map[string]any{
					"description": fmt.Sprintf("NoChurn desc %d", step),
					"content":     fmt.Sprintf("<p>NoChurn body %d</p>", step),
				}
			case 2: // DefaultLocale switch PUT
				locs := [3]string{"vi", "en", "ja"}
				loc := locs[rng.IntN(3)]
				newTitle := propTitleCatalog[rng.IntN(len(propTitleCatalog))]
				payload = map[string]any{
					"defaultLocale": loc,
					"translations": map[string]any{
						loc:  map[string]any{"title": newTitle, "description": "LocD", "content": "<p>LocC</p>"},
						"en": map[string]any{"title": "EN " + strconv.Itoa(step%5), "description": "END", "content": "<p>ENC</p>"},
					},
				}
			case 3: // Punctuation/whitespace/casing-only PATCH (no-churn)
				payload = map[string]any{
					"title": "  " + strings.ToUpper(tp.title) + "!! ",
				}
			case 4: // Revert to an earlier title or colliding active post's title
				other := active[rng.IntN(len(active))]
				payload = map[string]any{
					"title":       other.title,
					"description": "Col desc",
					"content":     "<p>Col body</p>",
				}
			}

			// Warm L1 cache via GET on historical/canonical ref before mutating.
			getRec := httptest.NewRecorder()
			app.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/api/posts/"+ref, nil))
			if getRec.Code != http.StatusOK {
				t.Fatalf("step=%d pre-update GET /api/posts/%s = %d %s", step, ref, getRec.Code, getRec.Body.String())
			}

			bodyBytes, _ := json.Marshal(payload)
			req := httptest.NewRequest(method, "/api/posts/"+ref, strings.NewReader(string(bodyBytes)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+tok)
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("step=%d %s /api/posts/%s = %d %s", step, method, ref, rec.Code, rec.Body.String())
			}
			var resp struct {
				Post struct {
					ID        string `json:"id"`
					Slug      string `json:"slug"`
					Title     string `json:"title"`
					CreatedAt string `json:"createdAt"`
				} `json:"post"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("step=%d unmarshal update resp: %v", step, err)
			}
			if resp.Post.ID != tp.id.String() {
				t.Fatalf("step=%d immutable ID changed: %s != %s", step, resp.Post.ID, tp.id)
			}
			tp.slug = resp.Post.Slug
			tp.title = resp.Post.Title
			if !slices.Contains(tp.everSlugs, tp.slug) {
				tp.everSlugs = append(tp.everSlugs, tp.slug)
			}
			httpOps++

		case op == 5 || op == 6: // Verify 1-hop GET resolution on canonical + historical slugs + comments lookup
			checkRefs := []string{tp.slug, tp.id.String()}
			if len(hist) > 0 {
				checkRefs = append(checkRefs, hist[rng.IntN(len(hist))])
			}
			for _, cr := range checkRefs {
				rec := httptest.NewRecorder()
				app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/posts/"+cr, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("step=%d GET /api/posts/%s = %d %s", step, cr, rec.Code, rec.Body.String())
				}
				var got struct {
					ID    string `json:"id"`
					Slug  string `json:"slug"`
					Title string `json:"title"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || got.ID != tp.id.String() || got.Slug != tp.slug || got.Title != tp.title {
					t.Fatalf("step=%d GET /api/posts/%s mismatch got=%+v want id=%s slug=%q title=%q", step, cr, got, tp.id, tp.slug, tp.title)
				}
				cmtLookup, cErr := comment.FindPostAndListActiveByIDOrSlug(ctx, pool, cr)
				if cErr != nil || cmtLookup == nil || cmtLookup.PostID != tp.id || cmtLookup.PostSlug != tp.slug {
					t.Fatalf("step=%d comment lookup(%q) = (%+v, %v), want postSlug=%q", step, cr, cmtLookup, cErr, tp.slug)
				}
				for _, cdoc := range cmtLookup.Comments {
					if cdoc.PostSlug != tp.slug {
						t.Fatalf("step=%d CommentDoc.PostSlug=%q != canonical %q", step, cdoc.PostSlug, tp.slug)
					}
				}
			}
			httpOps++

		case op == 7: // Concurrent 4-goroutine burst updating same post or colliding posts
			var wg sync.WaitGroup
			errCh := make(chan string, 4)
			for g := 0; g < 4; g++ {
				target := active[g%len(active)]
				title := propTitleCatalog[(step+g)%len(propTitleCatalog)]
				wg.Add(1)
				go func(targetRef, tStr string) {
					defer wg.Done()
					b, _ := json.Marshal(map[string]any{"title": tStr})
					req := httptest.NewRequest(http.MethodPatch, "/api/posts/"+targetRef, strings.NewReader(string(b)))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set("Authorization", "Bearer "+tok)
					rec := httptest.NewRecorder()
					app.ServeHTTP(rec, req)
					if rec.Code != http.StatusOK {
						errCh <- fmt.Sprintf("concurrent PATCH %s = %d %s", targetRef, rec.Code, rec.Body.String())
					}
				}(target.id.String(), title)
			}
			wg.Wait()
			close(errCh)
			for msg := range errCh {
				t.Fatalf("step=%d %s", step, msg)
			}
			// Sync tracked state from DB after concurrent burst.
			for _, item := range active {
				fresh, fErr := post.FindByID(ctx, pool, item.id)
				if fErr != nil || fresh == nil {
					t.Fatalf("step=%d FindByID after burst: %v", step, fErr)
				}
				item.slug = fresh.Slug
				item.title = fresh.Title
				if !slices.Contains(item.everSlugs, item.slug) {
					item.everSlugs = append(item.everSlugs, item.slug)
				}
			}
			httpOps++

		case op == 8: // Soft-delete via canonical or historical slug and verify 404 everywhere
			if len(active) > 4 {
				delReq := httptest.NewRequest(http.MethodDelete, "/api/posts/"+ref, nil)
				delReq.Header.Set("Authorization", "Bearer "+tok)
				delRec := httptest.NewRecorder()
				app.ServeHTTP(delRec, delReq)
				if delRec.Code != http.StatusOK {
					t.Fatalf("step=%d DELETE /api/posts/%s = %d %s", step, ref, delRec.Code, delRec.Body.String())
				}
				tp.deleted = true
				for _, deadRef := range append([]string{tp.slug, tp.id.String()}, hist...) {
					r404 := httptest.NewRecorder()
					app.ServeHTTP(r404, httptest.NewRequest(http.MethodGet, "/api/posts/"+deadRef, nil))
					if r404.Code != http.StatusNotFound {
						t.Fatalf("step=%d deleted post GET /api/posts/%s = %d, want 404", step, deadRef, r404.Code)
					}
				}
				httpOps++
			}

		case op == 9: // Re-verify soft-deleted posts stay 404 on UUID and unreclaimed slugs
			for _, dead := range tracked {
				if !dead.deleted {
					continue
				}
				r404 := httptest.NewRecorder()
				app.ServeHTTP(r404, httptest.NewRequest(http.MethodGet, "/api/posts/"+dead.id.String(), nil))
				if r404.Code != http.StatusNotFound {
					t.Fatalf("step=%d deleted post UUID %s returned %d, want 404", step, dead.id, r404.Code)
				}
			}
		}

		// Assert all DB + denormalized + L1 + Valkey invariants after EVERY step.
		checkDBAndCacheInvariants(step)
	}

	t.Logf("Live PostgreSQL + L1 + Valkey fuzzer PASSED: totalSteps=%d httpOps=%d trackedPosts=%d", totalLiveOps, httpOps, len(tracked))
}
