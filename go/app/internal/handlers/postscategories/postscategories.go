// Package postscategories implements /api/Posts*, /api/me/posts, and /api/Categories/:slug
// handlers ported from rust/app/src/units/util/handlers/posts_categories.rs
// (PostsController.js, CategoryController.js).
package postscategories

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/cv"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/slug"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/postcache"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/realtime"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/redisclient"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

const (
	maxPostTitleChars       = 300
	maxPostDescriptionChars = 1_000
	maxPostContentChars     = 500_000
	maxPostCategories       = 20
	maxCategoryChars        = 60
	maxDataURIImageBytes    = 1_500_000
)

// RegisterRoutes registers the 4 lowercase route patterns (8 method+path bindings, plus Go 1.22+
// ServeMux auto-HEAD on the 4 GET bindings) on mux:
//   - GET /api/posts
//   - POST /api/posts
//   - GET /api/posts/{slug}
//   - PUT /api/posts/{slug}
//   - PATCH /api/posts/{slug}
//   - DELETE /api/posts/{slug}
//   - GET /api/me/posts
//   - GET /api/categories/{slug}
//
// Callers composing the application router mount these routes inside rich_content_routes
// (CompressionMiddleware, BodyLimitMiddleware(middleware.RichContentBodyLimitBytes),
// RequestDecompressionMiddleware, MorganCombinedMiddleware) matching rust/app/src/units/util.rs.
func RegisterRoutes(mux *http.ServeMux, st *state.AppState) {
	handle := func(fn func(http.ResponseWriter, *http.Request) *apperr.AppError) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if st == nil || st.Config == nil {
				apperr.Internal("Application state unavailable").WriteResponse(w)
				return
			}
			if appErr := fn(w, r); appErr != nil {
				appErr.WriteResponse(w)
			}
		}
	}

	mux.HandleFunc("GET /api/posts", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return listPosts(w, r, st)
	}))
	mux.HandleFunc("POST /api/posts", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return createPost(w, r, st)
	}))
	mux.HandleFunc("GET /api/posts/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return postDetail(w, r, st)
	}))
	mux.HandleFunc("PUT /api/posts/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return updatePost(w, r, st)
	}))
	mux.HandleFunc("PATCH /api/posts/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return updatePost(w, r, st)
	}))
	mux.HandleFunc("DELETE /api/posts/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return deletePost(w, r, st)
	}))
	mux.HandleFunc("GET /api/me/posts", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return listMyPosts(w, r, st)
	}))
	mux.HandleFunc("GET /api/categories/{slug}", handle(func(w http.ResponseWriter, r *http.Request) *apperr.AppError {
		return listCategories(w, r, st)
	}))
}

type postsListResponse struct {
	Posts []enrichedPostListJSON `json:"posts"`
}

type paginatedPostsResponse struct {
	Posts       []enrichedPostListJSON `json:"posts"`
	TotalPosts  int                    `json:"totalPosts"`
	TotalPage   any                    `json:"totalPage"`
	CurrentPage any                    `json:"currentPage"`
}

type createPostResponse struct {
	Message string              `json:"message"`
	Post    post.PostCreateJSON `json:"post"`
}

type updatePostResponse struct {
	Message string               `json:"message"`
	Post    enrichedPostReadJSON `json:"post"`
}

type deletePostResponse struct {
	Message string    `json:"message"`
	Deleted bool      `json:"deleted"`
	PostID  uuid.UUID `json:"postId"`
	Slug    string    `json:"slug"`
}

type postAuthorProfileJSON struct {
	ID        uuid.UUID `json:"id"`
	Username  string    `json:"username"`
	FullName  string    `json:"fullName"`
	AvatarURL string    `json:"avatarUrl"`
}

func postAuthorProfileFromUser(u *user.UserDoc) postAuthorProfileJSON {
	fullName := u.FullName
	if strings.TrimSpace(fullName) == "" {
		fullName = u.Username
	}
	rawAvatar := ""
	if u.AvatarImageURL != nil {
		rawAvatar = *u.AvatarImageURL
	}
	return postAuthorProfileJSON{
		ID:        u.ID,
		Username:  u.Username,
		FullName:  fullName,
		AvatarURL: user.SanitizeImageURL(rawAvatar),
	}
}

func postAuthorProfileFromRow(a *post.PostAuthorRow) *postAuthorProfileJSON {
	if a == nil {
		return nil
	}
	fullName := a.FullName
	if strings.TrimSpace(fullName) == "" {
		fullName = a.Username
	}
	rawAvatar := ""
	if a.AvatarImageURL != nil {
		rawAvatar = *a.AvatarImageURL
	}
	return &postAuthorProfileJSON{
		ID:        a.ID,
		Username:  a.Username,
		FullName:  fullName,
		AvatarURL: user.SanitizeImageURL(rawAvatar),
	}
}

func attachAuthorRowRead(
	doc *post.PostDoc,
	author *post.PostAuthorRow,
	viewerID *uuid.UUID,
) enrichedPostReadJSON {
	owner := isPostOwner(doc, viewerID)
	return enrichedPostReadJSON{
		PostReadJSON:  doc.ToReadJSON(),
		AuthorProfile: postAuthorProfileFromRow(author),
		IsOwner:       owner,
		CanEdit:       owner,
	}
}

func attachAuthorRowList(
	doc *post.PostDoc,
	author *post.PostAuthorRow,
	viewerID *uuid.UUID,
) enrichedPostListJSON {
	owner := isPostOwner(doc, viewerID)
	return enrichedPostListJSON{
		PostListJSON:  doc.ToListJSON(),
		AuthorProfile: postAuthorProfileFromRow(author),
		IsOwner:       owner,
		CanEdit:       owner,
	}
}

// enrichedPostReadJSON appends authorProfile, isOwner, and canEdit immediately after
// PostReadJSON's __v field, matching serde_json preserve_order Map::insert in Rust.
type enrichedPostReadJSON struct {
	post.PostReadJSON
	AuthorProfile *postAuthorProfileJSON `json:"authorProfile,omitempty"`
	IsOwner       bool                   `json:"isOwner"`
	CanEdit       bool                   `json:"canEdit"`
}

// enrichedPostListJSON appends authorProfile, isOwner, and canEdit immediately after
// PostListJSON's __v field, matching serde_json preserve_order Map::insert in Rust.
type enrichedPostListJSON struct {
	post.PostListJSON
	AuthorProfile *postAuthorProfileJSON `json:"authorProfile,omitempty"`
	IsOwner       bool                   `json:"isOwner"`
	CanEdit       bool                   `json:"canEdit"`
}

func optionalViewerID(h http.Header, secret string) *uuid.UUID {
	tok, ok := middleware.ExtractBearerToken(h.Get("Authorization"))
	if !ok {
		return nil
	}
	u, appErr := middleware.VerifyJWT(tok, secret)
	if appErr != nil {
		return nil
	}
	id := u.ID
	return &id
}

func publicOrPrivateCacheControl(h http.Header, viewerID *uuid.UUID) string {
	if viewerID != nil || len(h.Values("Authorization")) > 0 {
		return apperr.CacheControlPrivateNoStore
	}
	return apperr.CacheControlPublicSWR
}

func isPostOwner(doc *post.PostDoc, viewerID *uuid.UUID) bool {
	return viewerID != nil && doc.UserID != nil && *doc.UserID == *viewerID
}

func lookupAuthorProfile(doc *post.PostDoc, authors map[uuid.UUID]postAuthorProfileJSON) *postAuthorProfileJSON {
	if doc.UserID == nil {
		return nil
	}
	profile, ok := authors[*doc.UserID]
	if !ok {
		return nil
	}
	cp := profile
	return &cp
}

func attachAuthorProfileRead(
	doc *post.PostDoc,
	authors map[uuid.UUID]postAuthorProfileJSON,
	viewerID *uuid.UUID,
) enrichedPostReadJSON {
	owner := isPostOwner(doc, viewerID)
	return enrichedPostReadJSON{
		PostReadJSON:  doc.ToReadJSON(),
		AuthorProfile: lookupAuthorProfile(doc, authors),
		IsOwner:       owner,
		CanEdit:       owner,
	}
}

func attachAuthorProfileList(
	doc *post.PostDoc,
	authors map[uuid.UUID]postAuthorProfileJSON,
	viewerID *uuid.UUID,
) enrichedPostListJSON {
	owner := isPostOwner(doc, viewerID)
	return enrichedPostListJSON{
		PostListJSON:  doc.ToListJSON(),
		AuthorProfile: lookupAuthorProfile(doc, authors),
		IsOwner:       owner,
		CanEdit:       owner,
	}
}

type cachedPostsListPayload struct {
	Paginated bool                    `json:"paginated"`
	Page      *paginatedPostsResponse `json:"page,omitempty"`
	Flat      *postsListResponse      `json:"flat,omitempty"`
}

func applyViewerOwnershipList(items []enrichedPostListJSON, viewerID *uuid.UUID) {
	if viewerID == nil {
		for i := range items {
			items[i].IsOwner = false
			items[i].CanEdit = false
		}
		return
	}
	vid := viewerID.String()
	for i := range items {
		owner := items[i].UserID != nil && *items[i].UserID == vid
		items[i].IsOwner = owner
		items[i].CanEdit = owner
	}
}

func applyViewerOwnershipRead(item *enrichedPostReadJSON, viewerID *uuid.UUID) {
	if item == nil {
		return
	}
	if viewerID == nil {
		item.IsOwner = false
		item.CanEdit = false
		return
	}
	owner := item.UserID != nil && *item.UserID == viewerID.String()
	item.IsOwner = owner
	item.CanEdit = owner
}

func postAuthorProfileFromCached(p redisclient.CachedUserProfile) postAuthorProfileJSON {
	fullName := p.FullName
	if strings.TrimSpace(fullName) == "" {
		fullName = p.Username
	}
	return postAuthorProfileJSON{
		ID:        p.ID,
		Username:  p.Username,
		FullName:  fullName,
		AvatarURL: user.SanitizeImageURL(p.AvatarImageURL),
	}
}

func loadAuthorsForPostsWithRedis(
	ctx context.Context,
	q base.DBTX,
	rc *redisclient.Client,
	docs []post.PostDoc,
) (map[uuid.UUID]postAuthorProfileJSON, *apperr.AppError) {
	seen := make(map[uuid.UUID]struct{}, len(docs))
	authorIDs := make([]uuid.UUID, 0, len(docs))
	for i := range docs {
		if docs[i].UserID == nil {
			continue
		}
		id := *docs[i].UserID
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		authorIDs = append(authorIDs, id)
	}
	authors := make(map[uuid.UUID]postAuthorProfileJSON, len(authorIDs))
	if len(authorIDs) == 0 {
		return authors, nil
	}

	missIDs := authorIDs
	if rc != nil {
		keys := make([]string, len(authorIDs))
		for i, id := range authorIDs {
			keys[i] = redisclient.KeyUserProfile(id)
		}
		if cachedVals, ok := redisclient.MGetStrings(ctx, rc, keys); ok && len(cachedVals) == len(authorIDs) {
			misses := make([]uuid.UUID, 0, len(authorIDs))
			for i, raw := range cachedVals {
				if raw != nil {
					var prof redisclient.CachedUserProfile
					if err := json.Unmarshal([]byte(*raw), &prof); err == nil && prof.ID != uuid.Nil {
						authors[prof.ID] = postAuthorProfileFromCached(prof)
						continue
					}
				}
				misses = append(misses, authorIDs[i])
			}
			missIDs = misses
		}
	}

	if len(missIDs) == 0 {
		return authors, nil
	}

	users, appErr := user.FindByIDs(ctx, q, missIDs)
	if appErr != nil {
		return nil, appErr
	}
	for i := range users {
		authors[users[i].ID] = postAuthorProfileFromUser(&users[i])
		if rc != nil {
			rawAvatar := ""
			if users[i].AvatarImageURL != nil {
				rawAvatar = *users[i].AvatarImageURL
			}
			redisclient.SetJSON(ctx, rc, redisclient.KeyUserProfile(users[i].ID), redisclient.CachedUserProfile{
				ID:             users[i].ID,
				Username:       users[i].Username,
				Email:          users[i].Email,
				FullName:       strings.TrimSpace(users[i].FullName),
				AvatarImageURL: user.SanitizeImageURL(rawAvatar),
			}, redisclient.TTLUserProfile)
		}
	}
	return authors, nil
}

func loadAuthorsForPosts(ctx context.Context, q base.DBTX, docs []post.PostDoc) (map[uuid.UUID]postAuthorProfileJSON, *apperr.AppError) {
	return loadAuthorsForPostsWithRedis(ctx, q, nil, docs)
}

func enrichPostsListWithRedis(
	ctx context.Context,
	q base.DBTX,
	rc *redisclient.Client,
	docs []post.PostDoc,
	viewerID *uuid.UUID,
) ([]enrichedPostListJSON, *apperr.AppError) {
	authors, appErr := loadAuthorsForPostsWithRedis(ctx, q, rc, docs)
	if appErr != nil {
		return nil, appErr
	}
	out := make([]enrichedPostListJSON, len(docs))
	for i := range docs {
		out[i] = attachAuthorProfileList(&docs[i], authors, viewerID)
	}
	return out, nil
}

func enrichPostsList(
	ctx context.Context,
	q base.DBTX,
	docs []post.PostDoc,
	viewerID *uuid.UUID,
) ([]enrichedPostListJSON, *apperr.AppError) {
	return enrichPostsListWithRedis(ctx, q, nil, docs, viewerID)
}

func enrichPostReadWithRedis(
	ctx context.Context,
	q base.DBTX,
	rc *redisclient.Client,
	doc *post.PostDoc,
	viewerID *uuid.UUID,
) (enrichedPostReadJSON, *apperr.AppError) {
	authors, appErr := loadAuthorsForPostsWithRedis(ctx, q, rc, []post.PostDoc{*doc})
	if appErr != nil {
		return enrichedPostReadJSON{}, appErr
	}
	return attachAuthorProfileRead(doc, authors, viewerID), nil
}

func enrichPostRead(
	ctx context.Context,
	q base.DBTX,
	doc *post.PostDoc,
	viewerID *uuid.UUID,
) (enrichedPostReadJSON, *apperr.AppError) {
	return enrichPostReadWithRedis(ctx, q, nil, doc, viewerID)
}

type jsQueryParamKind uint8

const (
	jsQueryMissing jsQueryParamKind = iota
	jsQuerySingle
	// jsQueryMultiple represents duplicate query keys (JS array with len >= 2), which is always
	// truthy and coerces to NaN under Number(arr) because arr.join(",") contains ','.
	jsQueryMultiple
)

type jsQueryParam struct {
	kind  jsQueryParamKind
	value string
}

func (p *jsQueryParam) push(v string) {
	if p.kind == jsQueryMissing {
		p.kind = jsQuerySingle
		p.value = v
		return
	}
	p.kind = jsQueryMultiple
	p.value = ""
}

func (p jsQueryParam) isTruthy() bool {
	switch p.kind {
	case jsQueryMissing:
		return false
	case jsQuerySingle:
		return p.value != ""
	default:
		return true
	}
}

func (p jsQueryParam) toJSNumber() float64 {
	if p.kind != jsQuerySingle {
		return math.NaN()
	}
	return jsStringToNumber(p.value)
}

type paginationComputation struct {
	start       int
	end         int
	totalPosts  int
	totalPage   any
	currentPage any
}

type createPostInput struct {
	title         string
	content       string
	description   string
	image         string
	categories    []string
	defaultLocale string
	translations  post.PostTranslations
}

// parsePaginationQuery parses pageNumber and pageSize from a raw query string with
// Express 5 querystring.parse / rust url::form_urlencoded::parse semantics.
func parsePaginationQuery(rawQuery string) (jsQueryParam, jsQueryParam) {
	var pageNumber, pageSize jsQueryParam
	if rawQuery == "" {
		return pageNumber, pageSize
	}
	rest := rawQuery
	for rest != "" {
		var part string
		part, rest, _ = strings.Cut(rest, "&")
		if part == "" {
			continue
		}
		rawK, rawV, _ := strings.Cut(part, "=")
		key := queryUnescapeLossy(rawK)
		if key != "pageNumber" && key != "pageSize" {
			continue
		}
		val := queryUnescapeLossy(rawV)
		if key == "pageNumber" {
			pageNumber.push(val)
		} else {
			pageSize.push(val)
		}
	}
	return pageNumber, pageSize
}

func queryUnescapeLossy(s string) string {
	if decoded, err := url.QueryUnescape(s); err == nil {
		return decoded
	}
	// Preserve invalid percent sequences literally while converting '+' to ' ' (matching form_urlencoded).
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		if s[i] == '+' {
			out = append(out, ' ')
			i++
			continue
		}
		if s[i] == '%' && i+2 < len(s) {
			if hi, okHi := hexDigit(s[i+1]); okHi {
				if lo, okLo := hexDigit(s[i+2]); okLo {
					out = append(out, (hi<<4)|lo)
					i += 3
					continue
				}
			}
		}
		out = append(out, s[i])
		i++
	}
	return strings.ToValidUTF8(string(out), "\uFFFD")
}

func hexDigit(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}

func parseRadixInt(digits string, radix int) float64 {
	if digits == "" {
		return math.NaN()
	}
	for i := 0; i < len(digits); i++ {
		b := digits[i]
		switch radix {
		case 2:
			if b != '0' && b != '1' {
				return math.NaN()
			}
		case 8:
			if b < '0' || b > '7' {
				return math.NaN()
			}
		case 16:
			if _, ok := hexDigit(b); !ok {
				return math.NaN()
			}
		default:
			return math.NaN()
		}
	}
	if v, err := strconv.ParseUint(digits, radix, 64); err == nil {
		return float64(v)
	}
	baseF := float64(radix)
	acc := 0.0
	for i := 0; i < len(digits); i++ {
		d, ok := hexDigit(digits[i])
		if !ok {
			return math.NaN()
		}
		acc = acc*baseF + float64(d)
	}
	return acc
}

// jsStringToNumber implements ECMA-262 StringToNumber (Number(str)) for query string pagination values.
func jsStringToNumber(s string) float64 {
	trimmed := strings.TrimFunc(s, utilrs.IsJSWhitespace)
	if trimmed == "" {
		return 0.0
	}
	switch trimmed {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(trimmed) >= 2 && trimmed[0] == '0' {
		switch trimmed[1] {
		case 'x', 'X':
			return parseRadixInt(trimmed[2:], 16)
		case 'b', 'B':
			return parseRadixInt(trimmed[2:], 2)
		case 'o', 'O':
			return parseRadixInt(trimmed[2:], 8)
		}
	}
	// Reject non-JS case-insensitive "inf"/"infinity"/"nan" spellings and underscores.
	for i := 0; i < len(trimmed); i++ {
		b := trimmed[i]
		if !((b >= '0' && b <= '9') || b == '+' || b == '-' || b == '.' || b == 'e' || b == 'E') {
			return math.NaN()
		}
	}
	v, err := strconv.ParseFloat(trimmed, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) {
			return v
		}
		return math.NaN()
	}
	return v
}

// jsToIntegerOrInfinity implements ECMA-262 7.1.5 ToIntegerOrInfinity (truncates toward zero).
func jsToIntegerOrInfinity(n float64) float64 {
	if math.IsNaN(n) || n == 0.0 {
		return 0.0
	}
	if math.IsInf(n, 0) {
		return n
	}
	return math.Trunc(n)
}

// jsSliceBounds implements ECMA-262 23.1.3.26 Array.prototype.slice(start, end) bounds on length.
func jsSliceBounds(length int, start, end float64) (int, int) {
	lenF := float64(length)
	resolve := func(raw float64) int {
		rel := jsToIntegerOrInfinity(raw)
		if math.IsInf(rel, -1) {
			return 0
		}
		if rel < 0.0 {
			shifted := lenF + rel
			if shifted <= 0.0 {
				return 0
			}
			idx := int(shifted)
			if idx > length {
				return length
			}
			return idx
		}
		if rel >= lenF {
			return length
		}
		idx := int(rel)
		if idx > length {
			return length
		}
		return idx
	}
	k := resolve(start)
	finalIdx := resolve(end)
	if finalIdx <= k {
		return 0, 0
	}
	return k, finalIdx
}

func computePagination(totalItems int, pageNumber, pageSize jsQueryParam) (paginationComputation, bool) {
	if !(pageNumber.isTruthy() && pageSize.isTruthy()) {
		return paginationComputation{}, false
	}
	currentPage := pageNumber.toJSNumber()
	perPage := pageSize.toJSNumber()
	totalPage := math.Ceil(float64(totalItems) / perPage)
	startIndex := (currentPage - 1.0) * perPage
	// CRITICAL parity: startIndex + perPage (NOT currentPage * perPage), which diverges on (1, Infinity).
	endIndex := startIndex + perPage
	start, end := jsSliceBounds(totalItems, startIndex, endIndex)
	return paginationComputation{
		start:       start,
		end:         end,
		totalPosts:  totalItems,
		totalPage:   base.JSF64ToJSON(totalPage),
		currentPage: base.JSF64ToJSON(currentPage),
	}, true
}

func isJSTruthy(val any) bool {
	switch v := val.(type) {
	case nil:
		return false
	case bool:
		return v
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return i != 0
		}
		if u, err := strconv.ParseUint(v.String(), 10, 64); err == nil {
			return u != 0
		}
		f, err := v.Float64()
		return err == nil && f != 0.0 && !math.IsNaN(f)
	case float64:
		return v != 0.0 && !math.IsNaN(v)
	case int:
		return v != 0
	case int64:
		return v != 0
	case uint64:
		return v != 0
	case string:
		return v != ""
	case []any, map[string]any:
		// Empty array [] and empty object {} are truthy in JavaScript.
		return true
	default:
		return true
	}
}

func formatCompactJSON(val any) string {
	b, err := apperr.MarshalJSONNoEscape(val)
	if err != nil {
		return fmt.Sprint(val)
	}
	return string(b)
}

func formatScalarNumber(val any) (string, bool) {
	switch v := val.(type) {
	case json.Number:
		return v.String(), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case int:
		return strconv.Itoa(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	default:
		return "", false
	}
}

func castMongooseString(val any, field string) (string, *apperr.AppError) {
	if s, ok := val.(string); ok {
		return s, nil
	}
	if b, ok := val.(bool); ok {
		return strconv.FormatBool(b), nil
	}
	if n, ok := formatScalarNumber(val); ok {
		return n, nil
	}
	return "", apperr.Internal(fmt.Sprintf(
		"Post validation failed: %s: Cast to string failed for value \"%s\" at path \"%s\"",
		field, formatCompactJSON(val), field,
	))
}

func castMongooseStringArray(val any) ([]string, *apperr.AppError) {
	switch v := val.(type) {
	case []any:
		out := make([]string, len(v))
		for i, item := range v {
			s, appErr := castMongooseString(item, "categories")
			if appErr != nil {
				return nil, appErr
			}
			out[i] = s
		}
		return out, nil
	case string, bool, json.Number, float64, int, int64, uint64:
		s, appErr := castMongooseString(val, "categories")
		if appErr != nil {
			return nil, appErr
		}
		return []string{s}, nil
	default:
		return nil, apperr.Internal(fmt.Sprintf(
			"Post validation failed: categories: Cast to [string] failed for value \"%s\" at path \"categories\"",
			formatCompactJSON(val),
		))
	}
}

func castUpdateString(val any, field string) (string, *apperr.AppError) {
	if s, ok := val.(string); ok {
		return s, nil
	}
	if b, ok := val.(bool); ok {
		return strconv.FormatBool(b), nil
	}
	if n, ok := formatScalarNumber(val); ok {
		return n, nil
	}
	return "", apperr.StatusMessage(http.StatusBadRequest, fmt.Sprintf("Invalid value for %s", field))
}

func parseDefaultLocale(m map[string]any, fallback string) (string, *apperr.AppError) {
	rawVal, hasKey := m["defaultLocale"]
	if !hasKey {
		rawVal, hasKey = m["default_locale"]
	}
	if !hasKey || rawVal == nil {
		if loc, ok := post.NormalizePostLocale(fallback); ok {
			return loc, nil
		}
		return post.DefaultPostLocale, nil
	}
	s, ok := rawVal.(string)
	if !ok {
		return "", apperr.StatusMessage(http.StatusBadRequest, "Invalid defaultLocale. Supported locales: vi, en, ja")
	}
	loc, valid := post.NormalizePostLocale(s)
	if !valid {
		return "", apperr.StatusMessage(http.StatusBadRequest, "Invalid defaultLocale. Supported locales: vi, en, ja")
	}
	return loc, nil
}

func extractOptionalTranslationField(obj map[string]any, locale, field string) (string, *apperr.AppError) {
	val, ok := obj[field]
	if !ok || val == nil {
		return "", nil
	}
	return castUpdateString(val, fmt.Sprintf("translations.%s.%s", locale, field))
}

func parseTranslationsObject(val any) (post.PostTranslations, *apperr.AppError) {
	m, ok := val.(map[string]any)
	if !ok {
		return nil, apperr.StatusMessage(http.StatusBadRequest, "Invalid translations format")
	}

	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	parsed := post.PostTranslations{}
	for _, rawLocale := range keys {
		locale, valid := post.NormalizePostLocale(rawLocale)
		if !valid {
			continue
		}
		rawEntry := m[rawLocale]
		if rawEntry == nil {
			continue
		}
		entryObj, isObj := rawEntry.(map[string]any)
		if !isObj {
			return nil, apperr.StatusMessage(
				http.StatusBadRequest,
				fmt.Sprintf("Invalid translation object for '%s'", locale),
			)
		}

		rawTitle, appErr := extractOptionalTranslationField(entryObj, locale, "title")
		if appErr != nil {
			return nil, appErr
		}
		rawDesc, appErr := extractOptionalTranslationField(entryObj, locale, "description")
		if appErr != nil {
			return nil, appErr
		}
		rawContent, appErr := extractOptionalTranslationField(entryObj, locale, "content")
		if appErr != nil {
			return nil, appErr
		}

		title := takeRunes(strings.TrimSpace(rawTitle), maxPostTitleChars)
		description := takeRunes(strings.TrimSpace(rawDesc), maxPostDescriptionChars)
		content := cv.SanitizeTextOrHTML(rawContent, maxPostContentChars)

		titleEmpty := title == ""
		descEmpty := description == ""
		contentBlank := isBlankRichHTML(content)

		if titleEmpty && descEmpty && contentBlank {
			continue
		}
		if titleEmpty || descEmpty || contentBlank {
			return nil, apperr.StatusMessage(
				http.StatusBadRequest,
				fmt.Sprintf("Translation for '%s' requires title, description, and content", locale),
			)
		}

		parsed[locale] = post.PostTranslation{
			Title:       title,
			Description: description,
			Content:     content,
		}
	}
	return parsed, nil
}

func parseCreatePostInput(body any) (createPostInput, *apperr.AppError) {
	m, ok := body.(map[string]any)
	if !ok {
		return createPostInput{}, apperr.StatusMessage(http.StatusBadRequest, "All fields are required!")
	}

	defaultLocale, appErr := parseDefaultLocale(m, post.DefaultPostLocale)
	if appErr != nil {
		return createPostInput{}, appErr
	}

	rawTr, hasTrKey := m["translations"]
	hasTranslations := hasTrKey && rawTr != nil
	translations := post.PostTranslations{}
	if hasTranslations {
		translations, appErr = parseTranslationsObject(rawTr)
		if appErr != nil {
			return createPostInput{}, appErr
		}
	}

	required := func(field string) (any, bool) {
		v, exists := m[field]
		if !exists || !isJSTruthy(v) {
			return nil, false
		}
		return v, true
	}

	var title, description, content string
	if defaultTr, exists := translations[defaultLocale]; exists {
		title = defaultTr.Title
		description = defaultTr.Description
		content = defaultTr.Content
	} else {
		titleVal, hasTitle := required("title")
		contentVal, hasContent := required("content")
		descVal, hasDesc := required("description")
		if !hasTitle || !hasContent || !hasDesc {
			msg := "All fields are required!"
			if hasTranslations {
				msg = fmt.Sprintf("Translation for '%s' requires title, description, and content", defaultLocale)
			}
			return createPostInput{}, apperr.StatusMessage(http.StatusBadRequest, msg)
		}

		rawTitle, errT := castMongooseString(titleVal, "title")
		if errT != nil {
			return createPostInput{}, errT
		}
		rawDesc, errD := castMongooseString(descVal, "description")
		if errD != nil {
			return createPostInput{}, errD
		}
		rawContent, errC := castMongooseString(contentVal, "content")
		if errC != nil {
			return createPostInput{}, errC
		}

		title = takeRunes(strings.TrimSpace(rawTitle), maxPostTitleChars)
		description = takeRunes(strings.TrimSpace(rawDesc), maxPostDescriptionChars)
		content = cv.SanitizeTextOrHTML(rawContent, maxPostContentChars)

		if title == "" || description == "" || isBlankRichHTML(content) {
			return createPostInput{}, apperr.StatusMessage(http.StatusBadRequest, "All fields are required!")
		}

		translations[defaultLocale] = post.PostTranslation{
			Title:       title,
			Description: description,
			Content:     content,
		}
	}

	imageVal, hasImage := required("image")
	catsVal, hasCats := required("categories")
	if !hasImage || !hasCats {
		return createPostInput{}, apperr.StatusMessage(http.StatusBadRequest, "All fields are required!")
	}

	image, errImg := castMongooseString(imageVal, "image")
	if errImg != nil {
		return createPostInput{}, errImg
	}
	categories, errCats := castMongooseStringArray(catsVal)
	if errCats != nil {
		return createPostInput{}, errCats
	}

	return createPostInput{
		title:         title,
		content:       content,
		description:   description,
		image:         image,
		categories:    categories,
		defaultLocale: defaultLocale,
		translations:  translations,
	}, nil
}

func isBlankRichHTML(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		if unicode.IsSpace(r) {
			continue
		}
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	switch b.String() {
	case "<p></p>", "<p><br></p>", "<p><br/></p>", "<br>", "<br/>", "<p>&nbsp;</p>":
		return true
	default:
		return false
	}
}

func isASCIIWhitespace(r rune) bool {
	return r == ' ' || r == '\t' || r == '\n' || r == '\f' || r == '\r'
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func hasDangerousImageScheme(raw string) bool {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if isASCIIWhitespace(r) || unicode.IsControl(r) {
			continue
		}
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	compact := b.String()
	return strings.HasPrefix(compact, "javascript:") ||
		strings.HasPrefix(compact, "vbscript:") ||
		strings.HasPrefix(compact, "data:text/html") ||
		strings.HasPrefix(compact, "data:image/svg+xml")
}

var safeRasterDataURIPrefixes = []string{
	"data:image/png;base64,",
	"data:image/jpeg;base64,",
	"data:image/jpg;base64,",
	"data:image/gif;base64,",
	"data:image/webp;base64,",
	"data:image/avif;base64,",
	"data:image/bmp;base64,",
}

func isSafeRasterDataURI(raw string) bool {
	if len(raw) > maxDataURIImageBytes || hasControlRune(raw) {
		return false
	}
	prefixLen := -1
	for _, prefix := range safeRasterDataURIPrefixes {
		if len(raw) >= len(prefix) && equalASCIIFold(raw[:len(prefix)], prefix) {
			prefixLen = len(prefix)
			break
		}
	}
	if prefixLen < 0 {
		return false
	}
	payload := raw[prefixLen:]
	if strings.TrimSpace(payload) == "" {
		return false
	}
	for i := 0; i < len(payload); i++ {
		b := payload[i]
		isAlnum := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
		if !isAlnum && b != '+' && b != '/' && b != '=' && b != ' ' && b != '\t' {
			return false
		}
	}
	return true
}

func validatePostImage(raw, existingImage string) (string, *apperr.AppError) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if hasControlRune(trimmed) || hasDangerousImageScheme(trimmed) {
		return "", apperr.StatusMessage(http.StatusBadRequest, "Invalid cover image URL")
	}
	if sanitized := user.SanitizeImageURL(trimmed); sanitized != "" {
		return sanitized, nil
	}
	if isSafeRasterDataURI(trimmed) {
		return trimmed, nil
	}
	// Preserve an unchanged legacy non-standard image string (e.g. relative filename) when editing text.
	existingTrimmed := strings.TrimSpace(existingImage)
	if existingTrimmed != "" && trimmed == existingTrimmed {
		return trimmed, nil
	}
	return "", apperr.StatusMessage(http.StatusBadRequest, "Invalid cover image URL")
}

func parseUpdateCategories(val any) ([]string, *apperr.AppError) {
	var rawItems []string
	switch v := val.(type) {
	case []any:
		rawItems = make([]string, len(v))
		for i, item := range v {
			s, appErr := castUpdateString(item, "categories")
			if appErr != nil {
				return nil, appErr
			}
			rawItems[i] = s
		}
	case string, bool, json.Number, float64, int, int64, uint64:
		s, appErr := castUpdateString(val, "categories")
		if appErr != nil {
			return nil, appErr
		}
		rawItems = []string{s}
	default:
		return nil, apperr.StatusMessage(http.StatusBadRequest, "Invalid categories format")
	}

	capHint := len(rawItems)
	if capHint > maxPostCategories {
		capHint = maxPostCategories
	}
	cleaned := make([]string, 0, capHint)
	for _, raw := range rawItems {
		tag := takeRunes(strings.TrimSpace(raw), maxCategoryChars)
		if tag == "" {
			continue
		}
		dup := false
		for _, existing := range cleaned {
			if equalASCIIFold(existing, tag) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		cleaned = append(cleaned, tag)
		if len(cleaned) >= maxPostCategories {
			break
		}
	}
	return cleaned, nil
}

func cloneNonNilStrings(src []string) []string {
	if len(src) == 0 {
		return []string{}
	}
	cp := make([]string, len(src))
	copy(cp, src)
	return cp
}

// parseUpdatePostInput validates and normalizes PUT/PATCH /api/posts/{slug} against existing.
// Immutable fields (id, _id, post_id, user_id, slug, createdAt, deleted, __v) are ignored.
func parseUpdatePostInput(body any, existing *post.PostDoc, isPatch bool) (post.PostUpdateInput, *apperr.AppError) {
	m, ok := body.(map[string]any)
	if !ok {
		return post.PostUpdateInput{}, apperr.StatusMessage(http.StatusBadRequest, "Request body must be a JSON object")
	}

	existingDefaultLocale := existing.EffectiveDefaultLocale()
	defaultLocale, appErr := parseDefaultLocale(m, existingDefaultLocale)
	if appErr != nil {
		return post.PostUpdateInput{}, appErr
	}

	missingLocaleMsg := func() *apperr.AppError {
		return apperr.StatusMessage(
			http.StatusBadRequest,
			fmt.Sprintf("Translation for '%s' requires title, description, and content", defaultLocale),
		)
	}

	var title, description, content string
	var translations post.PostTranslations

	if trVal, hasTr := m["translations"]; hasTr && trVal != nil {
		parsedTranslations, errTr := parseTranslationsObject(trVal)
		if errTr != nil {
			return post.PostUpdateInput{}, errTr
		}

		if _, hasDefault := parsedTranslations[defaultLocale]; !hasDefault {
			topTitle, hasTitle := nonNullField(m, "title")
			topDesc, hasDesc := nonNullField(m, "description")
			topContent, hasContent := nonNullField(m, "content")

			if !hasTitle && !hasDesc && !hasContent {
				return post.PostUpdateInput{}, missingLocaleMsg()
			}
			if !hasTitle || !hasDesc || !hasContent {
				return post.PostUpdateInput{}, missingLocaleMsg()
			}

			rawTitle, errT := castUpdateString(topTitle, "title")
			if errT != nil {
				return post.PostUpdateInput{}, errT
			}
			rawDesc, errD := castUpdateString(topDesc, "description")
			if errD != nil {
				return post.PostUpdateInput{}, errD
			}
			rawContent, errC := castUpdateString(topContent, "content")
			if errC != nil {
				return post.PostUpdateInput{}, errC
			}

			mergedTitle := takeRunes(strings.TrimSpace(rawTitle), maxPostTitleChars)
			mergedDesc := takeRunes(strings.TrimSpace(rawDesc), maxPostDescriptionChars)
			mergedContent := cv.SanitizeTextOrHTML(rawContent, maxPostContentChars)

			if mergedTitle == "" || mergedDesc == "" || isBlankRichHTML(mergedContent) {
				return post.PostUpdateInput{}, missingLocaleMsg()
			}

			parsedTranslations[defaultLocale] = post.PostTranslation{
				Title:       mergedTitle,
				Description: mergedDesc,
				Content:     mergedContent,
			}
		}

		defaultTr, hasDefault := parsedTranslations[defaultLocale]
		if !hasDefault {
			return post.PostUpdateInput{}, missingLocaleMsg()
		}
		title = defaultTr.Title
		description = defaultTr.Description
		content = defaultTr.Content
		translations = parsedTranslations
	} else {
		// Legacy update (no translations provided): preserve other existing locales and update
		// translations[defaultLocale] from the updated top-level fields.
		preservedTranslations := existing.EffectiveTranslations()
		var fallbackTr *post.PostTranslation
		if defaultLocale == existingDefaultLocale {
			cp := post.PostTranslation{
				Title:       existing.Title,
				Description: existing.Description,
				Content:     existing.Content,
			}
			fallbackTr = &cp
		} else if tr, exists := preservedTranslations[defaultLocale]; exists {
			cp := tr
			fallbackTr = &cp
		}

		if val, has := nonNullField(m, "title"); has {
			raw, errT := castUpdateString(val, "title")
			if errT != nil {
				return post.PostUpdateInput{}, errT
			}
			trimmed := takeRunes(strings.TrimSpace(raw), maxPostTitleChars)
			if trimmed == "" {
				return post.PostUpdateInput{}, apperr.StatusMessage(http.StatusBadRequest, "Title is required!")
			}
			title = trimmed
		} else if isPatch {
			if fallbackTr == nil {
				return post.PostUpdateInput{}, missingLocaleMsg()
			}
			title = fallbackTr.Title
		} else {
			return post.PostUpdateInput{}, apperr.StatusMessage(http.StatusBadRequest, "Title, description, and content are required!")
		}

		if val, has := nonNullField(m, "description"); has {
			raw, errD := castUpdateString(val, "description")
			if errD != nil {
				return post.PostUpdateInput{}, errD
			}
			trimmed := takeRunes(strings.TrimSpace(raw), maxPostDescriptionChars)
			if trimmed == "" {
				return post.PostUpdateInput{}, apperr.StatusMessage(http.StatusBadRequest, "Description is required!")
			}
			description = trimmed
		} else if isPatch {
			if fallbackTr == nil {
				return post.PostUpdateInput{}, missingLocaleMsg()
			}
			description = fallbackTr.Description
		} else {
			return post.PostUpdateInput{}, apperr.StatusMessage(http.StatusBadRequest, "Title, description, and content are required!")
		}

		if val, has := nonNullField(m, "content"); has {
			raw, errC := castUpdateString(val, "content")
			if errC != nil {
				return post.PostUpdateInput{}, errC
			}
			sanitized := cv.SanitizeTextOrHTML(raw, maxPostContentChars)
			if isBlankRichHTML(sanitized) {
				return post.PostUpdateInput{}, apperr.StatusMessage(http.StatusBadRequest, "Content is required!")
			}
			content = sanitized
		} else if isPatch {
			if fallbackTr == nil {
				return post.PostUpdateInput{}, missingLocaleMsg()
			}
			content = fallbackTr.Content
		} else {
			return post.PostUpdateInput{}, apperr.StatusMessage(http.StatusBadRequest, "Title, description, and content are required!")
		}

		preservedTranslations[defaultLocale] = post.PostTranslation{
			Title:       title,
			Description: description,
			Content:     content,
		}
		translations = preservedTranslations
	}

	image := existing.Image
	if val, has := nonNullField(m, "image"); has {
		raw, errImg := castUpdateString(val, "image")
		if errImg != nil {
			return post.PostUpdateInput{}, errImg
		}
		validated, errVal := validatePostImage(raw, existing.Image)
		if errVal != nil {
			return post.PostUpdateInput{}, errVal
		}
		image = validated
	}

	categories := cloneNonNilStrings(existing.Categories)
	if val, has := nonNullField(m, "categories"); has {
		parsedCats, errCats := parseUpdateCategories(val)
		if errCats != nil {
			return post.PostUpdateInput{}, errCats
		}
		categories = parsedCats
	}

	return post.PostUpdateInput{
		Title:         title,
		Content:       content,
		Description:   description,
		Image:         image,
		Categories:    categories,
		DefaultLocale: defaultLocale,
		Translations:  translations,
	}, nil
}

func nonNullField(m map[string]any, key string) (any, bool) {
	v, ok := m[key]
	if !ok || v == nil {
		return nil, false
	}
	return v, true
}

// computeFastSQLPageBounds extracts SQL LIMIT/OFFSET for standard positive finite pagination
// queries (currentPage >= 1 && perPage > 0), preserving exact ECMA-262 Array.prototype.slice semantics.
func computeFastSQLPageBounds(pageNumber, pageSize jsQueryParam) (limit, offset int64, currentPage, perPage float64, ok bool) {
	if !(pageNumber.isTruthy() && pageSize.isTruthy()) {
		return 0, 0, 0, 0, false
	}
	currentPage = pageNumber.toJSNumber()
	perPage = pageSize.toJSNumber()
	if math.IsNaN(currentPage) || math.IsInf(currentPage, 0) ||
		math.IsNaN(perPage) || math.IsInf(perPage, 0) ||
		currentPage < 1.0 || perPage <= 0.0 {
		return 0, 0, 0, 0, false
	}
	startF := jsToIntegerOrInfinity((currentPage - 1.0) * perPage)
	endF := jsToIntegerOrInfinity((currentPage-1.0)*perPage + perPage)
	// float64(math.MaxInt64) rounds up to 2^63, so require strict '<' to avoid int64 overflow.
	const maxInt64Bound = float64(math.MaxInt64)
	if !math.IsNaN(startF) && !math.IsInf(startF, 0) &&
		!math.IsNaN(endF) && !math.IsInf(endF, 0) &&
		startF >= 0.0 && endF >= startF && endF < maxInt64Bound {
		offset = int64(startF)
		endI := int64(endF)
		limit = endI - offset
		return limit, offset, currentPage, perPage, true
	}
	return 0, 0, 0, 0, false
}

func decodeBodyValue(r *http.Request) (any, *apperr.AppError) {
	raw, appErr := apperr.DecodeAppJSON[json.RawMessage](r)
	if appErr != nil {
		return nil, appErr
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var body any
	if err := dec.Decode(&body); err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return body, nil
}

func writeExpressJSONForRequest(w http.ResponseWriter, r *http.Request, status int, payload any) {
	if r == nil || r.Method != http.MethodHead {
		apperr.WriteExpressJSON(w, status, payload)
		return
	}
	body, err := apperr.MarshalJSONNoEscape(payload)
	if err != nil {
		msgBytes, _ := apperr.MarshalJSONNoEscape(err.Error())
		if len(msgBytes) == 0 {
			msgBytes = []byte(`"internal"`)
		}
		fallback := []byte(fmt.Sprintf(`{"title":"Not Found","message":%s}`, string(msgBytes)))
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("ETag", apperr.ComputeWeakETag(fallback))
		w.Header().Set("Content-Length", strconv.Itoa(len(fallback)))
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", apperr.ComputeWeakETag(body))
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
}

func canonicalPostsQueryKey(pn, ps jsQueryParam) string {
	return fmt.Sprintf("pn=%d:%q&ps=%d:%q", pn.kind, pn.value, ps.kind, ps.value)
}

func writeExpressJSONBytesForRequest(w http.ResponseWriter, r *http.Request, status int, body []byte, etag string) {
	if etag == "" {
		etag = apperr.ComputeWeakETag(body)
	}
	if r == nil || r.Method != http.MethodHead {
		apperr.WriteExpressJSONBytesWithETag(w, status, body, etag)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("ETag", etag)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
}

// decodeCachedPostsListBytes extracts direct JSON bytes from either the new direct response
// format ({"posts":[...]}) or legacy cachedPostsListPayload envelopes (rolling deploy safe).
func decodeCachedPostsListBytes(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, false
	}
	if bytes.HasPrefix(trimmed, []byte(`{"posts":`)) {
		return trimmed, true
	}
	var legacy cachedPostsListPayload
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&legacy); err != nil {
		return nil, false
	}
	if legacy.Paginated && legacy.Page != nil {
		if legacy.Page.Posts == nil {
			legacy.Page.Posts = []enrichedPostListJSON{}
		}
		if b, err := apperr.MarshalJSONNoEscape(*legacy.Page); err == nil {
			return b, true
		}
	}
	if !legacy.Paginated && legacy.Flat != nil {
		if legacy.Flat.Posts == nil {
			legacy.Flat.Posts = []enrichedPostListJSON{}
		}
		if b, err := apperr.MarshalJSONNoEscape(*legacy.Flat); err == nil {
			return b, true
		}
	}
	return nil, false
}

func servePostsListPayload(
	w http.ResponseWriter,
	r *http.Request,
	payload postcache.CachedPayload,
	viewerID *uuid.UUID,
	cacheControl string,
) *apperr.AppError {
	apperr.SetCacheControl(w, cacheControl)
	if viewerID == nil {
		writeExpressJSONBytesForRequest(w, r, http.StatusOK, payload.Body, payload.ETag)
		return nil
	}
	type flexPostsList struct {
		Posts       []enrichedPostListJSON `json:"posts"`
		TotalPosts  *int                   `json:"totalPosts,omitempty"`
		TotalPage   any                    `json:"totalPage,omitempty"`
		CurrentPage any                    `json:"currentPage,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(payload.Body))
	dec.UseNumber()
	var parsed flexPostsList
	if err := dec.Decode(&parsed); err != nil {
		return apperr.Internal(err.Error())
	}
	if parsed.Posts == nil {
		parsed.Posts = []enrichedPostListJSON{}
	}
	applyViewerOwnershipList(parsed.Posts, viewerID)
	if parsed.TotalPosts != nil {
		writeExpressJSONForRequest(w, r, http.StatusOK, paginatedPostsResponse{
			Posts:       parsed.Posts,
			TotalPosts:  *parsed.TotalPosts,
			TotalPage:   parsed.TotalPage,
			CurrentPage: parsed.CurrentPage,
		})
		return nil
	}
	writeExpressJSONForRequest(w, r, http.StatusOK, postsListResponse{Posts: parsed.Posts})
	return nil
}

func servePostDetailPayload(
	w http.ResponseWriter,
	r *http.Request,
	payload postcache.CachedPayload,
	viewerID *uuid.UUID,
	cacheControl string,
) *apperr.AppError {
	apperr.SetCacheControl(w, cacheControl)
	if viewerID == nil {
		writeExpressJSONBytesForRequest(w, r, http.StatusOK, payload.Body, payload.ETag)
		return nil
	}
	var item enrichedPostReadJSON
	if err := json.Unmarshal(payload.Body, &item); err != nil {
		return apperr.Internal(err.Error())
	}
	applyViewerOwnershipRead(&item, viewerID)
	writeExpressJSONForRequest(w, r, http.StatusOK, item)
	return nil
}

func listPosts(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	ctx := r.Context()
	rawQuery := ""
	if r != nil && r.URL != nil {
		rawQuery = r.URL.RawQuery
	}
	pageNumber, pageSize := parsePaginationQuery(rawQuery)
	viewerID := optionalViewerID(r.Header, st.Config.AccessTokenSecret)
	cacheControl := publicOrPrivateCacheControl(r.Header, viewerID)

	cache := st.PostCache
	canonKey := canonicalPostsQueryKey(pageNumber, pageSize)
	postsVer := cache.ListVersion(ctx, st.Redis)

	if payload, ok := cache.GetList(canonKey); ok {
		return servePostsListPayload(w, r, payload, viewerID, cacheControl)
	}

	redisKey := redisclient.KeyPostsList(postsVer, canonKey)
	if st.Redis != nil {
		if raw, ok := redisclient.GetBytesFast(ctx, st.Redis, redisKey); ok {
			if body, valid := decodeCachedPostsListBytes(raw); valid {
				payload := postcache.CachedPayload{
					Body: body,
					ETag: apperr.ComputeWeakETag(body),
				}
				cache.PutList(canonKey, payload)
				return servePostsListPayload(w, r, payload, viewerID, cacheControl)
			}
		}
	}

	sfKey := fmt.Sprintf("v%d:%s", postsVer, canonKey)
	payload, appErr := cache.DoList(ctx, sfKey, func(sfCtx context.Context) (postcache.CachedPayload, *apperr.AppError) {
		if existing, ok := cache.GetList(canonKey); ok {
			return existing, nil
		}

		var resp any
		if limit, offset, currentPage, perPage, ok := computeFastSQLPageBounds(pageNumber, pageSize); ok {
			rows, totalPosts, qErr := post.ListActiveSummariesWithAuthorPage(sfCtx, st.DB, limit, offset)
			if qErr != nil {
				return postcache.CachedPayload{}, qErr
			}
			posts := make([]enrichedPostListJSON, len(rows))
			for i := range rows {
				posts[i] = attachAuthorRowList(&rows[i].Doc, rows[i].Author, nil)
			}
			resp = paginatedPostsResponse{
				Posts:       posts,
				TotalPosts:  int(totalPosts),
				TotalPage:   base.JSF64ToJSON(math.Ceil(float64(totalPosts) / perPage)),
				CurrentPage: base.JSF64ToJSON(currentPage),
			}
		} else if pageNumber.isTruthy() && pageSize.isTruthy() {
			totalPosts, qErr := post.CountActive(sfCtx, st.DB)
			if qErr != nil {
				return postcache.CachedPayload{}, qErr
			}
			if page, ok := computePagination(int(totalPosts), pageNumber, pageSize); ok {
				posts := []enrichedPostListJSON{}
				if page.end > page.start {
					rows, listErr := post.ListActiveSummariesWithAuthor(sfCtx, st.DB, &post.LimitOffset{
						Limit:  int64(page.end - page.start),
						Offset: int64(page.start),
					})
					if listErr != nil {
						return postcache.CachedPayload{}, listErr
					}
					posts = make([]enrichedPostListJSON, len(rows))
					for i := range rows {
						posts[i] = attachAuthorRowList(&rows[i].Doc, rows[i].Author, nil)
					}
				}
				resp = paginatedPostsResponse{
					Posts:       posts,
					TotalPosts:  page.totalPosts,
					TotalPage:   page.totalPage,
					CurrentPage: page.currentPage,
				}
			}
		}

		if resp == nil {
			rows, qErr := post.ListActiveSummariesWithAuthor(sfCtx, st.DB, nil)
			if qErr != nil {
				return postcache.CachedPayload{}, qErr
			}
			posts := make([]enrichedPostListJSON, len(rows))
			for i := range rows {
				posts[i] = attachAuthorRowList(&rows[i].Doc, rows[i].Author, nil)
			}
			resp = postsListResponse{Posts: posts}
		}

		body, mErr := apperr.MarshalJSONNoEscape(resp)
		if mErr != nil {
			return postcache.CachedPayload{}, apperr.Internal(mErr.Error())
		}
		p := postcache.CachedPayload{
			Body: body,
			ETag: apperr.ComputeWeakETag(body),
		}
		cache.PutList(canonKey, p)
		if st.Redis != nil {
			redisclient.SetBytesAsync(st.Redis, redisKey, body, redisclient.TTLPosts)
		}
		return p, nil
	})
	if appErr != nil {
		return appErr
	}
	return servePostsListPayload(w, r, payload, viewerID, cacheControl)
}

func postDetail(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	ctx := r.Context()
	postSlug := r.PathValue("slug")
	trimmed := strings.TrimSpace(postSlug)
	formatted := utilrs.FormatSlugStr(trimmed)
	viewerID := optionalViewerID(r.Header, st.Config.AccessTokenSecret)
	cacheControl := publicOrPrivateCacheControl(r.Header, viewerID)

	cache := st.PostCache
	detailVer := cache.DetailVersion(ctx, st.Redis)

	if payload, ok := cache.GetDetail(trimmed); ok {
		return servePostDetailPayload(w, r, payload, viewerID, cacheControl)
	}
	if formatted != "" && formatted != trimmed {
		if payload, ok := cache.GetDetail(formatted); ok {
			return servePostDetailPayload(w, r, payload, viewerID, cacheControl)
		}
	}

	redisKey := redisclient.KeyPostDetail(detailVer, trimmed)
	if st.Redis != nil {
		if raw, ok := redisclient.GetBytesFast(ctx, st.Redis, redisKey); ok && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
			body := bytes.TrimSpace(raw)
			payload := postcache.CachedPayload{
				Body: body,
				ETag: apperr.ComputeWeakETag(body),
			}
			cache.PutDetail(payload, trimmed)
			return servePostDetailPayload(w, r, payload, viewerID, cacheControl)
		}
	}

	sfKey := fmt.Sprintf("v%d:%s", detailVer, trimmed)
	if formatted != "" && formatted != trimmed {
		if _, err := uuid.Parse(trimmed); err != nil {
			sfKey = fmt.Sprintf("v%d:%s", detailVer, formatted)
		}
	}

	payload, appErr := cache.DoDetail(ctx, sfKey, func(sfCtx context.Context) (postcache.CachedPayload, *apperr.AppError) {
		if existing, ok := cache.GetDetail(trimmed); ok {
			return existing, nil
		}
		item, qErr := post.FindActiveWithAuthorByIDOrSlug(sfCtx, st.DB, postSlug)
		if qErr != nil {
			return postcache.CachedPayload{}, qErr
		}
		if item == nil {
			return postcache.CachedPayload{}, apperr.StatusMessage(http.StatusNotFound, "Post not found!")
		}
		enriched := attachAuthorRowRead(&item.Doc, item.Author, nil)
		body, mErr := apperr.MarshalJSONNoEscape(enriched)
		if mErr != nil {
			return postcache.CachedPayload{}, apperr.Internal(mErr.Error())
		}
		p := postcache.CachedPayload{
			Body: body,
			ETag: apperr.ComputeWeakETag(body),
		}
		slugRef := item.Doc.Slug
		idRef := item.Doc.ID.String()
		cache.PutDetail(p, slugRef, idRef, trimmed)
		if st.Redis != nil {
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), body, redisclient.TTLPosts)
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, idRef), body, redisclient.TTLPosts)
			if trimmed != slugRef && trimmed != idRef {
				redisclient.SetBytesAsync(st.Redis, redisKey, body, redisclient.TTLPosts)
			}
		}
		return p, nil
	})
	if appErr != nil {
		return appErr
	}
	return servePostDetailPayload(w, r, payload, viewerID, cacheControl)
}

func listMyPosts(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		return appErr
	}
	ctx := r.Context()
	docs, appErr := post.ListAllActiveSummariesByUser(ctx, st.DB, authUser.ID)
	if appErr != nil {
		return appErr
	}
	viewerID := authUser.ID
	posts, appErr := enrichPostsListWithRedis(ctx, st.DB, st.Redis, docs, &viewerID)
	if appErr != nil {
		return appErr
	}
	apperr.SetCacheControl(w, apperr.CacheControlPrivateNoStore)
	writeExpressJSONForRequest(w, r, http.StatusOK, postsListResponse{Posts: posts})
	return nil
}

func updatePost(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		return appErr
	}
	body, appErr := decodeBodyValue(r)
	if appErr != nil {
		return appErr
	}
	ctx := r.Context()
	postRef := r.PathValue("slug")
	existing, appErr := post.FindActiveByIDOrSlug(ctx, st.DB, postRef)
	if appErr != nil {
		return appErr
	}
	if existing == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}
	if existing.UserID == nil || *existing.UserID != authUser.ID {
		return apperr.StatusMessage(http.StatusForbidden, "You are not authorized to edit this post")
	}

	input, appErr := parseUpdatePostInput(body, existing, r.Method == http.MethodPatch)
	if appErr != nil {
		return appErr
	}

	updated, appErr := post.UpdateActiveByIDAndUser(ctx, st.DB, existing.ID, authUser.ID, input)
	if appErr != nil {
		return appErr
	}
	if updated == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}

	viewerID := authUser.ID
	enriched, appErr := enrichPostReadWithRedis(ctx, st.DB, st.Redis, updated, &viewerID)
	if appErr != nil {
		return appErr
	}
	if newVer, ok := redisclient.BumpVersionReturn(ctx, st.Redis, redisclient.KeyPostsVersion); ok {
		st.PostCache.SetListVersion(newVer)
	}
	st.PostCache.InvalidateLists()
	anonEnriched := enriched
	anonEnriched.IsOwner = false
	anonEnriched.CanEdit = false
	slugRef := updated.Slug
	idRef := updated.ID.String()
	reqRef := strings.TrimSpace(postRef)
	detailKeys := []string{slugRef, idRef}
	if reqRef != "" && reqRef != slugRef && reqRef != idRef {
		detailKeys = append(detailKeys, reqRef)
	}
	detailVer := st.PostCache.DetailVersion(ctx, st.Redis)
	if anonBody, mErr := apperr.MarshalJSONNoEscape(anonEnriched); mErr == nil {
		st.PostCache.PutDetail(postcache.CachedPayload{
			Body: anonBody,
			ETag: apperr.ComputeWeakETag(anonBody),
		}, detailKeys...)
		if st.Redis != nil {
			redisclient.SetBytes(ctx, st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), anonBody, redisclient.TTLPosts)
			redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, idRef), anonBody, redisclient.TTLPosts)
			if reqRef != "" && reqRef != slugRef && reqRef != idRef {
				redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, reqRef), anonBody, redisclient.TTLPosts)
			}
		}
	} else {
		st.PostCache.InvalidateDetail(detailKeys...)
		redisclient.Delete(ctx, st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), redisclient.KeyPostDetail(detailVer, idRef))
	}
	redisclient.Delete(ctx, st.Redis, redisclient.KeyCVDetail(authUser.Username, true))
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsLists})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostDetail, Keys: detailKeys})
	}
	triggerAsyncPageListsWarmup(st)
	apperr.WriteExpressJSON(w, http.StatusOK, updatePostResponse{
		Message: "Post updated successfully",
		Post:    enriched,
	})
	return nil
}

func deletePost(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		return appErr
	}
	ctx := r.Context()
	postRef := r.PathValue("slug")
	existing, appErr := post.FindActiveByIDOrSlug(ctx, st.DB, postRef)
	if appErr != nil {
		return appErr
	}
	if existing == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}
	if existing.UserID == nil || *existing.UserID != authUser.ID {
		return apperr.StatusMessage(http.StatusForbidden, "You can only delete your own posts")
	}

	deleted, appErr := post.SoftDeleteByIDAndUser(ctx, st.DB, existing.ID, authUser.ID)
	if appErr != nil {
		return appErr
	}
	if deleted == nil {
		return apperr.StatusMessage(http.StatusNotFound, "Post not found!")
	}

	if newVer, ok := redisclient.BumpVersionReturn(ctx, st.Redis, redisclient.KeyPostsVersion); ok {
		st.PostCache.SetListVersion(newVer)
	}
	slugRef := deleted.Slug
	idRef := deleted.ID.String()
	reqRef := strings.TrimSpace(postRef)
	detailKeys := []string{slugRef, idRef}
	if reqRef != "" && reqRef != slugRef && reqRef != idRef {
		detailKeys = append(detailKeys, reqRef)
	}
	detailVer := st.PostCache.DetailVersion(ctx, st.Redis)
	commentsVer := st.PostCache.CommentsVersion(ctx, st.Redis)
	st.PostCache.InvalidateLists()
	st.PostCache.InvalidateDetail(detailKeys...)
	st.PostCache.InvalidateCommentsForPost(detailKeys...)
	delRedisKeys := []string{
		redisclient.KeyPostDetail(detailVer, slugRef),
		redisclient.KeyPostDetail(detailVer, idRef),
		redisclient.KeyPostComments(commentsVer, slugRef),
		redisclient.KeyPostComments(commentsVer, idRef),
		redisclient.KeyCVDetail(authUser.Username, true),
	}
	if reqRef != "" && reqRef != slugRef && reqRef != idRef {
		delRedisKeys = append(
			delRedisKeys,
			redisclient.KeyPostDetail(detailVer, reqRef),
			redisclient.KeyPostComments(commentsVer, reqRef),
		)
	}
	redisclient.Delete(ctx, st.Redis, delRedisKeys...)
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsLists})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostDetail, Keys: detailKeys})
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopeCommentsPost, Keys: detailKeys})
	}
	triggerAsyncPageListsWarmup(st)
	apperr.WriteExpressJSON(w, http.StatusOK, deletePostResponse{
		Message: "Post deleted successfully",
		Deleted: true,
		PostID:  deleted.ID,
		Slug:    deleted.Slug,
	})
	return nil
}

func buildUniquePostSlug(postID uuid.UUID, title string, translations post.PostTranslations) string {
	shortID := base.UUIDRandomSuffix(postID, 8)
	baseSlug := slug.GeneratePostSlug(title)
	if baseSlug == "" {
		for _, fallbackLoc := range [3]string{"en", "vi", "ja"} {
			if tr, exists := translations[fallbackLoc]; exists {
				if candidate := slug.GeneratePostSlug(tr.Title); candidate != "" {
					baseSlug = candidate
					break
				}
			}
		}
	}
	if baseSlug == "" {
		return "post-" + shortID
	}
	return baseSlug + "-" + shortID
}

func createPost(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		return appErr
	}
	body, appErr := decodeBodyValue(r)
	if appErr != nil {
		return appErr
	}
	input, appErr := parseCreatePostInput(body)
	if appErr != nil {
		return appErr
	}

	postID := base.GenerateUUID()
	postSlug := buildUniquePostSlug(postID, input.title, input.translations)

	now := time.Now().UTC()
	ownerID := authUser.ID
	doc := post.PostDoc{
		ID:            postID,
		UserID:        &ownerID,
		Title:         input.title,
		Content:       input.content,
		Description:   input.description,
		Image:         input.image,
		Categories:    input.categories,
		Slug:          postSlug,
		DefaultLocale: input.defaultLocale,
		Translations:  input.translations,
		Deleted:       false,
		DeletedAt:     nil,
		CreatedAt:     now,
		UpdatedAt:     now,
		Version:       0,
	}

	if appErr := doc.Insert(r.Context(), st.DB); appErr != nil {
		return appErr
	}

	if newVer, ok := redisclient.BumpVersionReturn(r.Context(), st.Redis, redisclient.KeyPostsVersion); ok {
		st.PostCache.SetListVersion(newVer)
	}
	st.PostCache.InvalidateLists()
	redisclient.Delete(r.Context(), st.Redis, redisclient.KeyCVDetail(authUser.Username, true))
	if st.Realtime != nil {
		st.Realtime.PublishCacheInvalidation(realtime.CacheInvalidationEvent{Scope: postcache.ScopePostsLists})
	}
	// Pre-warm the newly created post detail and page 1 lists in the background without slowing POST /api/posts.
	go func(created post.PostDoc) {
		warmCtx, cancel := context.WithTimeout(context.Background(), mutationWarmupTimeout)
		defer cancel()
		if enriched, eErr := enrichPostReadWithRedis(warmCtx, st.DB, st.Redis, &created, nil); eErr == nil {
			if body, mErr := apperr.MarshalJSONNoEscape(enriched); mErr == nil {
				detailVer := st.PostCache.DetailVersion(warmCtx, st.Redis)
				slugRef := created.Slug
				idRef := created.ID.String()
				st.PostCache.PutDetail(postcache.CachedPayload{
					Body: body,
					ETag: apperr.ComputeWeakETag(body),
				}, slugRef, idRef)
				if st.Redis != nil {
					redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, slugRef), body, redisclient.TTLPosts)
					redisclient.SetBytesAsync(st.Redis, redisclient.KeyPostDetail(detailVer, idRef), body, redisclient.TTLPosts)
				}
			}
		}
		WarmRecentPostsCache(warmCtx, st, mutationWarmupLimit, false)
	}(doc)
	apperr.WriteExpressJSON(w, http.StatusCreated, createPostResponse{
		Message: "Post created successfully",
		Post:    doc.ToCreateJSON(),
	})
	return nil
}

func listCategories(w http.ResponseWriter, r *http.Request, st *state.AppState) *apperr.AppError {
	ctx := r.Context()
	pattern := r.PathValue("slug")
	cache := st.PostCache
	postsVer := cache.ListVersion(ctx, st.Redis)
	if payload, ok := cache.GetCategories(pattern); ok {
		writeExpressJSONBytesForRequest(w, r, http.StatusOK, payload.Body, payload.ETag)
		return nil
	}
	cacheKey := redisclient.KeyCategories(postsVer, pattern)
	if st.Redis != nil {
		if raw, ok := redisclient.GetBytesFast(ctx, st.Redis, cacheKey); ok && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("[")) {
			body := bytes.TrimSpace(raw)
			payload := postcache.CachedPayload{
				Body: body,
				ETag: apperr.ComputeWeakETag(body),
			}
			cache.PutCategories(pattern, payload)
			writeExpressJSONBytesForRequest(w, r, http.StatusOK, payload.Body, payload.ETag)
			return nil
		}
	}
	sfKey := fmt.Sprintf("v%d:%s", postsVer, pattern)
	payload, appErr := cache.DoCategories(ctx, sfKey, func(sfCtx context.Context) (postcache.CachedPayload, *apperr.AppError) {
		if existing, ok := cache.GetCategories(pattern); ok {
			return existing, nil
		}
		categories, qErr := post.DistinctMatchingCategories(sfCtx, st.DB, pattern)
		if qErr != nil {
			return postcache.CachedPayload{}, qErr
		}
		if categories == nil {
			categories = []string{}
		}
		body, mErr := apperr.MarshalJSONNoEscape(categories)
		if mErr != nil {
			return postcache.CachedPayload{}, apperr.Internal(mErr.Error())
		}
		p := postcache.CachedPayload{
			Body: body,
			ETag: apperr.ComputeWeakETag(body),
		}
		cache.PutCategories(pattern, p)
		if st.Redis != nil {
			redisclient.SetBytesAsyncJittered(st.Redis, cacheKey, body, redisclient.TTLCategories)
		}
		return p, nil
	})
	if appErr != nil {
		return appErr
	}
	writeExpressJSONBytesForRequest(w, r, http.StatusOK, payload.Body, payload.ETag)
	return nil
}

func takeRunes(s string, maxChars int) string {
	count := 0
	for i := range s {
		if count == maxChars {
			return s[:i]
		}
		count++
	}
	return s
}

func equalASCIIFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
