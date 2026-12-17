// Package blogsme implements /api/Blogs* (7 reachable routes) and /api/Me/* (2 routes) HTTP handlers.
//
// Port of rust/app/src/units/util/handlers/blogs_me.rs.
package blogsme

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/middleware"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/blog"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/slug"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/state"
)

// RegisterRoutes registers all 9 /api/blogs* and /api/me/* routes (normalized to lowercase by ExpressApp).
//
// Note: Express's GET /api/Blogs/:slug (src/routes/blogs.js:15) is permanently shadowed by
// GET /api/Blogs/:id (src/routes/blogs.js:10) and intentionally omitted here.
// Go 1.22+ ServeMux automatically dispatches HEAD requests to GET patterns.
func RegisterRoutes(mux *http.ServeMux, st *state.AppState) {
	mux.HandleFunc("GET /api/blogs", func(w http.ResponseWriter, r *http.Request) {
		listBlogs(w, r, st)
	})
	mux.HandleFunc("POST /api/blogs", func(w http.ResponseWriter, r *http.Request) {
		createBlog(w, r, st)
	})
	mux.HandleFunc("GET /api/blogs/{id}", func(w http.ResponseWriter, r *http.Request) {
		editBlog(w, r, st)
	})
	mux.HandleFunc("PUT /api/blogs/{id}", func(w http.ResponseWriter, r *http.Request) {
		updateBlog(w, r, st)
	})
	mux.HandleFunc("DELETE /api/blogs/{id}", func(w http.ResponseWriter, r *http.Request) {
		softDeleteBlog(w, r, st)
	})
	mux.HandleFunc("PATCH /api/blogs/{id}/restore", func(w http.ResponseWriter, r *http.Request) {
		restoreBlog(w, r, st)
	})
	mux.HandleFunc("DELETE /api/blogs/{id}/force", func(w http.ResponseWriter, r *http.Request) {
		forceDeleteBlog(w, r, st)
	})
	mux.HandleFunc("GET /api/me/stored/blogs", func(w http.ResponseWriter, r *http.Request) {
		storedBlogs(w, r, st)
	})
	mux.HandleFunc("GET /api/me/trash/blogs", func(w http.ResponseWriter, r *http.Request) {
		trashBlogs(w, r, st)
	})
}

// Routes returns a new *http.ServeMux with all /api/blogs* and /api/me/* routes registered.
func Routes(st *state.AppState) *http.ServeMux {
	mux := http.NewServeMux()
	RegisterRoutes(mux, st)
	return mux
}

type storedBlogsResponse struct {
	DeletedCount int64               `json:"deletedCount"`
	Blogs        []blog.BlogReadJSON `json:"blogs"`
}

type trashBlogsResponse struct {
	Blogs []blog.BlogReadJSON `json:"blogs"`
}

type createBlogFields struct {
	name        string
	description string
	level       string
}

func decodeJSONValue(r *http.Request) (any, *apperr.AppError) {
	raw, appErr := apperr.DecodeAppJSON[json.RawMessage](r)
	if appErr != nil {
		return nil, appErr
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, apperr.BadRequest(err.Error())
	}
	return val, nil
}

func isJSTruthy(val any) bool {
	if val == nil {
		return false
	}
	switch v := val.(type) {
	case bool:
		return v
	case json.Number:
		f, err := v.Float64()
		return err == nil && f != 0 && !math.IsNaN(f)
	case float64:
		return v != 0 && !math.IsNaN(v)
	case float32:
		return v != 0 && !math.IsNaN(float64(v))
	case int:
		return v != 0
	case int64:
		return v != 0
	case uint64:
		return v != 0
	case string:
		return v != ""
	case []any, map[string]any:
		return true
	default:
		return false
	}
}

func castJSONToString(val any, field string) (string, *apperr.AppError) {
	switch v := val.(type) {
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case json.Number:
		return v.String(), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32), nil
	case int:
		return strconv.Itoa(v), nil
	case int64:
		return strconv.FormatInt(v, 10), nil
	case uint64:
		return strconv.FormatUint(v, 10), nil
	case nil:
		return "", nil
	default:
		return "", apperr.Internal(fmt.Sprintf("Cast to string failed at path %q for model \"Blog\"", field))
	}
}

func castJSONToOptString(val any, field string) (*string, *apperr.AppError) {
	if val == nil {
		return nil, nil
	}
	s, appErr := castJSONToString(val, field)
	if appErr != nil {
		return nil, appErr
	}
	return &s, nil
}

func castJSONToOptUUID(val any, key string) (*uuid.UUID, *apperr.AppError) {
	if val == nil {
		return nil, nil
	}
	s, ok := val.(string)
	if !ok {
		return nil, apperr.StatusMessage(http.StatusBadRequest, fmt.Sprintf("Invalid UUID for %s", key))
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil, nil
	}
	id, err := uuid.Parse(trimmed)
	if err != nil {
		return nil, apperr.StatusMessage(http.StatusBadRequest, fmt.Sprintf("Invalid UUID for %s", key))
	}
	return &id, nil
}

func extractRequiredBlogFields(body any) (createBlogFields, *apperr.AppError) {
	obj, ok := body.(map[string]any)
	if !ok || obj == nil {
		return createBlogFields{}, apperr.StatusMessage(http.StatusBadRequest, "All fields are required!")
	}

	rawName, hasName := obj["name"]
	rawDesc, hasDesc := obj["description"]
	rawLevel, hasLevel := obj["level"]
	if !hasName || !isJSTruthy(rawName) ||
		!hasDesc || !isJSTruthy(rawDesc) ||
		!hasLevel || !isJSTruthy(rawLevel) {
		return createBlogFields{}, apperr.StatusMessage(http.StatusBadRequest, "All fields are required!")
	}

	name, appErr := castJSONToString(rawName, "name")
	if appErr != nil {
		return createBlogFields{}, appErr
	}
	desc, appErr := castJSONToString(rawDesc, "description")
	if appErr != nil {
		return createBlogFields{}, appErr
	}
	level, appErr := castJSONToString(rawLevel, "level")
	if appErr != nil {
		return createBlogFields{}, appErr
	}

	return createBlogFields{
		name:        name,
		description: desc,
		level:       level,
	}, nil
}

// isUnauthorizedOwner checks blog ownership against the authenticated UUID user.
func isUnauthorizedOwner(blogUserID *uuid.UUID, authUserID uuid.UUID) bool {
	return blogUserID != nil && *blogUserID != authUserID
}

// sanitizeBlogUpdateBody sanitizes a PUT /api/Blogs/:id request body into a whitelisted BlogUpdatePatch
// (excluding immutable id/_id/blogId, createdAt, soft-delete internals, and $-prefixed operators).
func sanitizeBlogUpdateBody(body any) (blog.BlogUpdatePatch, *apperr.AppError) {
	obj, ok := body.(map[string]any)
	if !ok || obj == nil {
		return blog.BlogUpdatePatch{}, apperr.BadRequest("Request body must be a JSON object")
	}

	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var patch blog.BlogUpdatePatch
	for _, key := range keys {
		if strings.HasPrefix(key, "$") {
			continue
		}
		val := obj[key]
		switch key {
		case "name":
			v, appErr := castJSONToOptString(val, "name")
			if appErr != nil {
				return blog.BlogUpdatePatch{}, appErr
			}
			patch.Name = base.OptionalString{Set: true, Value: v}
		case "description":
			v, appErr := castJSONToOptString(val, "description")
			if appErr != nil {
				return blog.BlogUpdatePatch{}, appErr
			}
			patch.Description = base.OptionalString{Set: true, Value: v}
		case "image":
			v, appErr := castJSONToOptString(val, "image")
			if appErr != nil {
				return blog.BlogUpdatePatch{}, appErr
			}
			patch.Image = base.OptionalString{Set: true, Value: v}
		case "level":
			v, appErr := castJSONToOptString(val, "level")
			if appErr != nil {
				return blog.BlogUpdatePatch{}, appErr
			}
			patch.Level = base.OptionalString{Set: true, Value: v}
		case "slug":
			v, appErr := castJSONToOptString(val, "slug")
			if appErr != nil {
				return blog.BlogUpdatePatch{}, appErr
			}
			patch.Slug = base.OptionalString{Set: true, Value: v}
		case "user_id":
			v, appErr := castJSONToOptUUID(val, "user_id")
			if appErr != nil {
				return blog.BlogUpdatePatch{}, appErr
			}
			patch.UserID = base.OptionalUUID{Set: true, Value: v}
		}
	}

	return patch, nil
}

func renderBlogDocs(docs []blog.BlogDoc) []blog.BlogReadJSON {
	out := make([]blog.BlogReadJSON, len(docs))
	for i := range docs {
		out[i] = docs[i].ToReadJSON()
	}
	return out
}

// GET /api/Blogs (public): list all active (non-deleted) blogs in exact read JSON key order.
func listBlogs(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	docs, appErr := blog.ListActive(r.Context(), st.DB)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, renderBlogDocs(docs))
}

// POST /api/Blogs (authenticated): validate fields, allocate UUID v7, generate Hook #2 slug,
// insert into PostgreSQL blogs, and return 201.
func createBlog(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	body, appErr := decodeJSONValue(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	fields, appErr := extractRequiredBlogFields(body)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	desc := fields.description
	level := fields.level
	userID := authUser.ID
	blogSlug := slug.GenerateBlogSlug(fields.name, &desc)
	now := time.Now().UTC()

	blogDoc := blog.BlogDoc{
		ID:          base.GenerateUUID(),
		UserID:      &userID,
		Name:        fields.name,
		Description: &desc,
		Image:       nil,
		Level:       &level,
		Slug:        blogSlug,
		Deleted:     false,
		DeletedAt:   nil,
		CreatedAt:   now,
		UpdatedAt:   now,
		Version:     0,
	}

	if appErr := blogDoc.Insert(r.Context(), st.DB); appErr != nil {
		appErr.WriteResponse(w)
		return
	}

	apperr.WriteExpressJSON(w, http.StatusCreated, blogDoc.ToCreateJSON())
}

// GET /api/Blogs/:id (authenticated): fetch an active blog by UUID and enforce owner check.
func editBlog(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	authUser, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	blogUUID, appErr := base.ParseUUIDID(r.PathValue("id"), "Blog")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	b, appErr := blog.FindActiveByID(r.Context(), st.DB, blogUUID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	if b == nil {
		apperr.StatusMessage(http.StatusNotFound, "Blog not found").WriteResponse(w)
		return
	}
	if isUnauthorizedOwner(b.UserID, authUser.ID) {
		apperr.StatusMessage(http.StatusForbidden, "User is not authorized to edit this blog").WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, b.ToReadJSON())
}

// PUT /api/Blogs/:id (authenticated): update an active blog via sanitized patch + updated_at.
func updateBlog(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if _, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	// Decode body before ParseUUIDID to match Axum's extractor order (AppJson runs before handler body).
	body, appErr := decodeJSONValue(r)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	blogUUID, appErr := base.ParseUUIDID(r.PathValue("id"), "Blog")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	patch, appErr := sanitizeBlogUpdateBody(body)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	rows, appErr := blog.UpdateActiveByID(r.Context(), st.DB, blogUUID, patch)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, apperr.NewUpdateWriteOpResult(rows, rows))
}

// DELETE /api/Blogs/:id (authenticated): soft-delete a blog.
func softDeleteBlog(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if _, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	blogUUID, appErr := base.ParseUUIDID(r.PathValue("id"), "Blog")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	rows, appErr := blog.SoftDeleteByID(r.Context(), st.DB, blogUUID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, apperr.NewUpdateWriteOpResult(rows, rows))
}

// PATCH /api/Blogs/:id/restore (authenticated): restore a soft-deleted blog.
func restoreBlog(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if _, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	blogUUID, appErr := base.ParseUUIDID(r.PathValue("id"), "Blog")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	rows, appErr := blog.RestoreByID(r.Context(), st.DB, blogUUID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, apperr.NewUpdateWriteOpResult(rows, rows))
}

// DELETE /api/Blogs/:id/force (authenticated): permanently delete a blog.
func forceDeleteBlog(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	if _, appErr := middleware.AuthenticateRequest(r, st.Config.AccessTokenSecret); appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	blogUUID, appErr := base.ParseUUIDID(r.PathValue("id"), "Blog")
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	rows, appErr := blog.ForceDeleteByID(r.Context(), st.DB, blogUUID)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, apperr.NewDeleteResult(rows))
}

// GET /api/Me/stored/blogs (public): active blogs + count of soft-deleted blogs (deleted = TRUE).
func storedBlogs(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	var (
		docs         []blog.BlogDoc
		deletedCount int64
		listErr      *apperr.AppError
		countErr     *apperr.AppError
		wg           sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		docs, listErr = blog.ListActive(ctx, st.DB)
		if listErr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		deletedCount, countErr = blog.CountDeleted(ctx, st.DB)
		if countErr != nil {
			cancel()
		}
	}()
	wg.Wait()

	if listErr != nil {
		listErr.WriteResponse(w)
		return
	}
	if countErr != nil {
		countErr.WriteResponse(w)
		return
	}

	apperr.WriteExpressJSON(w, http.StatusOK, storedBlogsResponse{
		DeletedCount: deletedCount,
		Blogs:        renderBlogDocs(docs),
	})
}

// GET /api/Me/trash/blogs (public): soft-deleted blogs (deleted = TRUE).
func trashBlogs(w http.ResponseWriter, r *http.Request, st *state.AppState) {
	docs, appErr := blog.ListDeleted(r.Context(), st.DB)
	if appErr != nil {
		appErr.WriteResponse(w)
		return
	}
	apperr.WriteExpressJSON(w, http.StatusOK, trashBlogsResponse{
		Blogs: renderBlogDocs(docs),
	})
}
