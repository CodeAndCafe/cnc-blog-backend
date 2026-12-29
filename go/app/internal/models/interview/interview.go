// Package interview implements the PostgreSQL interviews table model, validation/XSS sanitization,
// anonymous privacy masking, and parameterized SQL repository helpers ported from
// rust/app/src/units/util/models/interview.rs.
package interview

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/cv"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

const (
	MaxQuestions = 30
	MaxTags      = 12
)

var (
	ValidDifficulties = []string{"Easy", "Medium", "Hard"}
	ValidOutcomes     = []string{"Offer", "Passed", "Pending", "Rejected"}
	ValidLevels       = []string{
		"Intern",
		"Fresher",
		"Junior",
		"Mid-Level",
		"Senior",
		"Staff / Lead",
		"Manager",
	}
)

const selectColumns = "id, user_id, author_username, author_full_name, " +
	"author_avatar_url, is_anonymous, company, role, level, location, interview_date, " +
	"difficulty, outcome, rounds_summary, questions, content, tips, salary_range, tags, " +
	"slug, helpful_user_ids, deleted, created_at, updated_at"

const selectColumnsJoined = "i.id, i.user_id, " +
	"COALESCE(NULLIF(BTRIM(u.username), ''), i.author_username), " +
	"COALESCE(NULLIF(BTRIM(u.full_name), ''), i.author_full_name), " +
	"COALESCE(NULLIF(BTRIM(u.avatar_image_url), ''), i.author_avatar_url), " +
	"i.is_anonymous, i.company, i.role, i.level, i.location, i.interview_date, " +
	"i.difficulty, i.outcome, i.rounds_summary, i.questions, i.content, i.tips, i.salary_range, i.tags, " +
	"i.slug, i.helpful_user_ids, i.deleted, i.created_at, i.updated_at"

// InterviewQuestionItem is a single Q&A entry inside an interview experience post.
type InterviewQuestionItem struct {
	Question   string `json:"question"`
	AnswerHint string `json:"answerHint"`
}

// InterviewAuthorView is author metadata exposed to authenticated viewers (masked when IsAnonymous is true).
type InterviewAuthorView struct {
	Username    string `json:"username"`
	FullName    string `json:"fullName"`
	AvatarURL   string `json:"avatarUrl"`
	IsAnonymous bool   `json:"isAnonymous"`
}

// InterviewDoc is a persistent row inside the PostgreSQL interviews table.
type InterviewDoc struct {
	ID              uuid.UUID
	UserID          *uuid.UUID
	AuthorUsername  string
	AuthorFullName  string
	AuthorAvatarURL string
	IsAnonymous     bool
	Company         string
	Role            string
	Level           string
	Location        string
	InterviewDate   string
	Difficulty      string
	Outcome         string
	RoundsSummary   string
	Questions       []InterviewQuestionItem
	Content         string
	Tips            string
	SalaryRange     string
	Tags            []string
	Slug            string
	HelpfulUserIDs  []uuid.UUID
	Deleted         bool
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// InterviewViewJSON is the public-to-members JSON view of an interview experience.
type InterviewViewJSON struct {
	ID               uuid.UUID               `json:"id"`
	Author           InterviewAuthorView     `json:"author"`
	Company          string                  `json:"company"`
	Role             string                  `json:"role"`
	Level            string                  `json:"level"`
	Location         string                  `json:"location"`
	InterviewDate    string                  `json:"interviewDate"`
	Difficulty       string                  `json:"difficulty"`
	Outcome          string                  `json:"outcome"`
	RoundsSummary    string                  `json:"roundsSummary"`
	Questions        []InterviewQuestionItem `json:"questions"`
	Content          string                  `json:"content"`
	Tips             string                  `json:"tips"`
	SalaryRange      string                  `json:"salaryRange"`
	Tags             []string                `json:"tags"`
	Slug             string                  `json:"slug"`
	HelpfulCount     int                     `json:"helpfulCount"`
	HasMarkedHelpful bool                    `json:"hasMarkedHelpful"`
	IsOwner          bool                    `json:"isOwner"`
	CreatedAt        string                  `json:"createdAt"`
	UpdatedAt        string                  `json:"updatedAt"`
}

// CreateInterviewInput is the incoming JSON payload for creating or updating an interview experience.
type CreateInterviewInput struct {
	Company       string                  `json:"company"`
	Role          string                  `json:"role"`
	Level         string                  `json:"level"`
	Location      string                  `json:"location"`
	InterviewDate string                  `json:"interviewDate"`
	Difficulty    string                  `json:"difficulty"`
	Outcome       string                  `json:"outcome"`
	RoundsSummary string                  `json:"roundsSummary"`
	Questions     []InterviewQuestionItem `json:"questions"`
	Content       string                  `json:"content"`
	Tips          string                  `json:"tips"`
	SalaryRange   string                  `json:"salaryRange"`
	Tags          []string                `json:"tags"`
	IsAnonymous   bool                    `json:"isAnonymous"`
}

// ValidatedInterviewInput is the sanitized & validated payload ready for INSERT / UPDATE.
type ValidatedInterviewInput struct {
	Company       string
	Role          string
	Level         string
	Location      string
	InterviewDate string
	Difficulty    string
	Outcome       string
	RoundsSummary string
	Questions     []InterviewQuestionItem
	Content       string
	Tips          string
	SalaryRange   string
	Tags          []string
	IsAnonymous   bool
}

func truncateTrimmed(raw string, maxChars int) string {
	trimmed := strings.TrimSpace(raw)
	count := 0
	for i := range trimmed {
		if count == maxChars {
			return trimmed[:i]
		}
		count++
	}
	return trimmed
}

func normalizeCanonical(raw string, allowed []string, fallback string) string {
	trimmed := strings.TrimSpace(raw)
	for _, item := range allowed {
		if strings.EqualFold(item, trimmed) {
			return item
		}
	}
	return fallback
}

// ValidateAndSanitizeInput validates required fields, normalizes enums, and sanitizes HTML/text against XSS.
func ValidateAndSanitizeInput(input CreateInterviewInput) (ValidatedInterviewInput, *apperr.AppError) {
	company := truncateTrimmed(input.Company, 140)
	role := truncateTrimmed(input.Role, 160)
	content := strings.TrimSpace(cv.SanitizeTextOrHTML(input.Content, 100000))

	if company == "" || role == "" || content == "" {
		return ValidatedInterviewInput{}, apperr.StatusMessage(
			http.StatusBadRequest,
			"Company, role, and experience content are mandatory!",
		)
	}

	level := normalizeCanonical(input.Level, ValidLevels, "Mid-Level")
	difficulty := normalizeCanonical(input.Difficulty, ValidDifficulties, "Medium")
	outcome := normalizeCanonical(input.Outcome, ValidOutcomes, "Offer")
	location := truncateTrimmed(input.Location, 120)
	interviewDate := truncateTrimmed(input.InterviewDate, 40)
	roundsSummary := strings.TrimSpace(cv.SanitizeTextOrHTML(input.RoundsSummary, 2000))
	tips := strings.TrimSpace(cv.SanitizeTextOrHTML(input.Tips, 6000))
	salaryRange := truncateTrimmed(input.SalaryRange, 100)

	qCap := len(input.Questions)
	if qCap > MaxQuestions {
		qCap = MaxQuestions
	}
	questions := make([]InterviewQuestionItem, 0, qCap)
	for i := 0; i < qCap; i++ {
		q := input.Questions[i]
		qText := strings.TrimSpace(cv.SanitizeTextOrHTML(q.Question, 1000))
		hint := strings.TrimSpace(cv.SanitizeTextOrHTML(q.AnswerHint, 3000))
		if qText != "" {
			questions = append(questions, InterviewQuestionItem{
				Question:   qText,
				AnswerHint: hint,
			})
		}
	}

	tags := make([]string, 0, min(len(input.Tags), MaxTags))
	for _, rawTag := range input.Tags {
		tag := truncateTrimmed(rawTag, 40)
		if tag == "" {
			continue
		}
		dup := false
		for _, existing := range tags {
			if strings.EqualFold(existing, tag) {
				dup = true
				break
			}
		}
		if !dup {
			tags = append(tags, tag)
			if len(tags) >= MaxTags {
				break
			}
		}
	}

	return ValidatedInterviewInput{
		Company:       company,
		Role:          role,
		Level:         level,
		Location:      location,
		InterviewDate: interviewDate,
		Difficulty:    difficulty,
		Outcome:       outcome,
		RoundsSummary: roundsSummary,
		Questions:     questions,
		Content:       content,
		Tips:          tips,
		SalaryRange:   salaryRange,
		Tags:          tags,
		IsAnonymous:   input.IsAnonymous,
	}, nil
}

// ToViewJSON builds a viewer-aware JSON DTO, strictly masking anonymous author identity.
func (d *InterviewDoc) ToViewJSON(viewerUserID uuid.UUID) InterviewViewJSON {
	isOwner := d.UserID != nil && *d.UserID == viewerUserID
	hasMarked := slices.Contains(d.HelpfulUserIDs, viewerUserID)
	var author InterviewAuthorView
	if d.IsAnonymous {
		author = InterviewAuthorView{
			Username:    "",
			FullName:    "Thành viên ẩn danh",
			AvatarURL:   "",
			IsAnonymous: true,
		}
	} else {
		displayName := d.AuthorFullName
		if strings.TrimSpace(displayName) == "" {
			displayName = d.AuthorUsername
		}
		author = InterviewAuthorView{
			Username:    d.AuthorUsername,
			FullName:    displayName,
			AvatarURL:   user.SanitizeImageURL(d.AuthorAvatarURL),
			IsAnonymous: false,
		}
	}

	questions := make([]InterviewQuestionItem, len(d.Questions))
	copy(questions, d.Questions)
	tags := make([]string, len(d.Tags))
	copy(tags, d.Tags)

	return InterviewViewJSON{
		ID:               d.ID,
		Author:           author,
		Company:          d.Company,
		Role:             d.Role,
		Level:            d.Level,
		Location:         d.Location,
		InterviewDate:    d.InterviewDate,
		Difficulty:       d.Difficulty,
		Outcome:          d.Outcome,
		RoundsSummary:    d.RoundsSummary,
		Questions:        questions,
		Content:          d.Content,
		Tips:             d.Tips,
		SalaryRange:      d.SalaryRange,
		Tags:             tags,
		Slug:             d.Slug,
		HelpfulCount:     len(d.HelpfulUserIDs),
		HasMarkedHelpful: hasMarked,
		IsOwner:          isOwner,
		CreatedAt:        base.FormatJSISO(d.CreatedAt),
		UpdatedAt:        base.FormatJSISO(d.UpdatedAt),
	}
}

func scanInterviewRow(row pgx.Row) (*InterviewDoc, error) {
	var d InterviewDoc
	var rawQuestions []byte
	var tags []string
	var helpful []uuid.UUID
	err := row.Scan(
		&d.ID,
		&d.UserID,
		&d.AuthorUsername,
		&d.AuthorFullName,
		&d.AuthorAvatarURL,
		&d.IsAnonymous,
		&d.Company,
		&d.Role,
		&d.Level,
		&d.Location,
		&d.InterviewDate,
		&d.Difficulty,
		&d.Outcome,
		&d.RoundsSummary,
		&rawQuestions,
		&d.Content,
		&d.Tips,
		&d.SalaryRange,
		&tags,
		&d.Slug,
		&helpful,
		&d.Deleted,
		&d.CreatedAt,
		&d.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	d.Questions = []InterviewQuestionItem{}
	if len(rawQuestions) > 0 {
		var parsed []InterviewQuestionItem
		if json.Unmarshal(rawQuestions, &parsed) == nil && parsed != nil {
			d.Questions = parsed
		}
	}
	if tags != nil {
		d.Tags = tags
	} else {
		d.Tags = []string{}
	}
	if helpful != nil {
		d.HelpfulUserIDs = helpful
	} else {
		d.HelpfulUserIDs = []uuid.UUID{}
	}
	d.CreatedAt = d.CreatedAt.UTC()
	d.UpdatedAt = d.UpdatedAt.UTC()
	return &d, nil
}

// InterviewStats aggregates global active interview counts for GET /api/interviews.
type InterviewStats struct {
	Total          int    `json:"total"`
	CompaniesCount int    `json:"companiesCount"`
	OfferRate      uint64 `json:"offerRate"`
}

// InterviewFilterOptions configures SQL-pushed filtering, search, sorting, and pagination.
type InterviewFilterOptions struct {
	Search     string
	Difficulty string
	Outcome    string
	Tag        string
	SortMode   string
	MineUserID *uuid.UUID
	Limit      int64
	Offset     int64
}

// ComputeStats computes aggregate stats across all active interviews directly in PostgreSQL
// using idx_interviews_active_stats without loading interview content or JSONB columns.
func ComputeStats(ctx context.Context, q base.DBTX) (InterviewStats, *apperr.AppError) {
	var (
		total          int
		companiesCount int
		offers         int64
	)
	err := q.QueryRow(
		ctx,
		"SELECT "+
			"COUNT(*)::INT, "+
			"COUNT(DISTINCT NULLIF(LOWER(BTRIM(company)), ''))::INT, "+
			"COUNT(*) FILTER (WHERE LOWER(outcome) IN ('offer', 'passed'))::BIGINT "+
			"FROM interviews "+
			"WHERE deleted = FALSE",
	).Scan(&total, &companiesCount, &offers)
	if err != nil {
		return InterviewStats{}, apperr.Internal(err.Error())
	}
	var offerRate uint64
	if total > 0 && offers > 0 {
		offerRate = (uint64(offers) * 100) / uint64(total)
	}
	return InterviewStats{
		Total:          total,
		CompaniesCount: companiesCount,
		OfferRate:      offerRate,
	}, nil
}

// ListFiltered queries active interviews with all filtering, trigram-assisted search, sorting,
// and LIMIT/OFFSET pagination executed inside PostgreSQL, wrapping pagination in a CTE before
// LEFT JOIN users so only returned rows join users.
func ListFiltered(ctx context.Context, q base.DBTX, opts InterviewFilterOptions) ([]InterviewDoc, *apperr.AppError) {
	var (
		whereClauses = []string{"deleted = FALSE"}
		args         = make([]any, 0, 8)
		argIdx       = 1
	)
	addArg := func(v any) string {
		args = append(args, v)
		ph := fmt.Sprintf("$%d", argIdx)
		argIdx++
		return ph
	}

	if strings.EqualFold(opts.SortMode, "mine") && opts.MineUserID != nil {
		whereClauses = append(whereClauses, "user_id = "+addArg(*opts.MineUserID))
	}
	if opts.Difficulty != "" {
		whereClauses = append(whereClauses, "LOWER(difficulty) = LOWER("+addArg(opts.Difficulty)+")")
	}
	if opts.Outcome != "" {
		whereClauses = append(whereClauses, "LOWER(outcome) = LOWER("+addArg(opts.Outcome)+")")
	}
	if opts.Tag != "" {
		ph := addArg(opts.Tag)
		whereClauses = append(whereClauses, "EXISTS (SELECT 1 FROM unnest(tags) AS t WHERE LOWER(t) = LOWER("+ph+"))")
	}
	if opts.Search != "" {
		if !strings.Contains(opts.Search, "\n") {
			// search_text stores LOWER() of every searchable field joined with '\n', so a newline-free
			// substring cannot cross field boundaries and uses fast bytewise LIKE + pg_trgm GIN.
			lowerPattern := "%" + user.EscapeLikePattern(strings.ToLower(opts.Search)) + "%"
			ph := addArg(lowerPattern)
			whereClauses = append(whereClauses, "search_text LIKE "+ph+` ESCAPE '\'`)
		} else {
			likePattern := "%" + user.EscapeLikePattern(opts.Search) + "%"
			lowerPattern := "%" + user.EscapeLikePattern(strings.ToLower(opts.Search)) + "%"
			phLower := addArg(lowerPattern)
			ph := addArg(likePattern)
			whereClauses = append(
				whereClauses,
				"(search_text LIKE "+phLower+` ESCAPE '\' `+
					"AND ("+
					"company ILIKE "+ph+` ESCAPE '\' `+
					"OR role ILIKE "+ph+` ESCAPE '\' `+
					"OR level ILIKE "+ph+` ESCAPE '\' `+
					"OR location ILIKE "+ph+` ESCAPE '\' `+
					"OR rounds_summary ILIKE "+ph+` ESCAPE '\' `+
					"OR content ILIKE "+ph+` ESCAPE '\' `+
					"OR tips ILIKE "+ph+` ESCAPE '\' `+
					"OR EXISTS (SELECT 1 FROM unnest(tags) AS t WHERE t ILIKE "+ph+` ESCAPE '\') `+
					"OR EXISTS (SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(questions) = 'array' THEN questions ELSE '[]'::jsonb END) AS q WHERE COALESCE(q->>'question', '') ILIKE "+ph+` ESCAPE '\')`+
					"))",
			)
		}
	}

	orderClause := "created_at DESC, id DESC"
	outerOrder := "i.created_at DESC, i.id DESC"
	if strings.EqualFold(opts.SortMode, "helpful") {
		orderClause = "cardinality(helpful_user_ids) DESC, created_at DESC, id DESC"
		outerOrder = "cardinality(i.helpful_user_ids) DESC, i.created_at DESC, i.id DESC"
	}

	var limitOffset string
	if opts.Limit > 0 {
		limitOffset = " LIMIT " + addArg(opts.Limit)
		if opts.Offset > 0 {
			limitOffset += " OFFSET " + addArg(opts.Offset)
		}
	} else if opts.Offset > 0 {
		limitOffset = " OFFSET " + addArg(opts.Offset)
	}

	sql := "WITH page AS ( " +
		"SELECT " + selectColumns + " " +
		"FROM interviews " +
		"WHERE " + strings.Join(whereClauses, " AND ") + " " +
		"ORDER BY " + orderClause +
		limitOffset + " " +
		") " +
		"SELECT " + selectColumnsJoined + " " +
		"FROM page i " +
		"LEFT JOIN users u ON u.id = i.user_id " +
		"ORDER BY " + outerOrder

	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []InterviewDoc{}
	for rows.Next() {
		d, scanErr := scanInterviewRow(rows)
		if scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// ListActive fetches all active (non-deleted) interview experiences ordered newest first.
func ListActive(ctx context.Context, q base.DBTX) ([]InterviewDoc, *apperr.AppError) {
	rows, err := q.Query(ctx, "SELECT "+selectColumnsJoined+" FROM interviews i LEFT JOIN users u ON u.id = i.user_id WHERE i.deleted = FALSE ORDER BY i.created_at DESC, i.id DESC")
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	defer rows.Close()

	out := []InterviewDoc{}
	for rows.Next() {
		d, scanErr := scanInterviewRow(rows)
		if scanErr != nil {
			return nil, apperr.Internal(scanErr.Error())
		}
		out = append(out, *d)
	}
	if err := rows.Err(); err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return out, nil
}

// FindActiveByIDOrSlug finds an active interview experience by UUID id, exact slug, or normalized slug.
func FindActiveByIDOrSlug(ctx context.Context, q base.DBTX, raw string) (*InterviewDoc, *apperr.AppError) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var parsedUUID *uuid.UUID
	if id, err := uuid.Parse(trimmed); err == nil {
		parsedUUID = &id
	}
	formattedSlug := utilrs.FormatSlugStr(trimmed)
	sql := "SELECT " + selectColumnsJoined + " FROM interviews i LEFT JOIN users u ON u.id = i.user_id " +
		"WHERE i.deleted = FALSE AND (($1::UUID IS NOT NULL AND i.id = $1) OR i.slug = $2 OR i.slug = $3) LIMIT 1"
	d, err := scanInterviewRow(q.QueryRow(ctx, sql, parsedUUID, trimmed, formattedSlug))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	return d, nil
}

// Insert inserts a new interview experience into PostgreSQL.
func (d *InterviewDoc) Insert(ctx context.Context, q base.DBTX) *apperr.AppError {
	qs := d.Questions
	if qs == nil {
		qs = []InterviewQuestionItem{}
	}
	qBytes, err := apperr.MarshalJSONNoEscape(qs)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	tags := d.Tags
	if tags == nil {
		tags = []string{}
	}
	helpful := d.HelpfulUserIDs
	if helpful == nil {
		helpful = []uuid.UUID{}
	}
	_, err = q.Exec(
		ctx,
		"INSERT INTO interviews ( "+
			"id, user_id, author_username, author_full_name, author_avatar_url, "+
			"is_anonymous, company, role, level, location, interview_date, difficulty, outcome, "+
			"rounds_summary, questions, content, tips, salary_range, tags, slug, helpful_user_ids, "+
			"deleted, created_at, updated_at "+
			") VALUES ( "+
			"$1, $2, $3, $4, $5, "+
			"$6, $7, $8, $9, $10, $11, $12, $13, "+
			"$14, $15, $16, $17, $18, $19, $20, $21, "+
			"$22, $23, $24 "+
			")",
		d.ID, d.UserID, d.AuthorUsername, d.AuthorFullName, d.AuthorAvatarURL,
		d.IsAnonymous, d.Company, d.Role, d.Level, d.Location, d.InterviewDate, d.Difficulty, d.Outcome,
		d.RoundsSummary, qBytes, d.Content, d.Tips, d.SalaryRange, tags, d.Slug, helpful,
		d.Deleted, d.CreatedAt, d.UpdatedAt,
	)
	if err != nil {
		return apperr.Internal(err.Error())
	}
	return nil
}

// UpdateByID updates an active interview experience by UUID id and returns the updated record (or nil).
func UpdateByID(ctx context.Context, q base.DBTX, id uuid.UUID, valid ValidatedInterviewInput) (*InterviewDoc, *apperr.AppError) {
	qs := valid.Questions
	if qs == nil {
		qs = []InterviewQuestionItem{}
	}
	qBytes, err := apperr.MarshalJSONNoEscape(qs)
	if err != nil {
		return nil, apperr.Internal(err.Error())
	}
	tags := valid.Tags
	if tags == nil {
		tags = []string{}
	}
	sql := "UPDATE interviews SET " +
		"is_anonymous = $2, company = $3, role = $4, level = $5, location = $6, " +
		"interview_date = $7, difficulty = $8, outcome = $9, rounds_summary = $10, " +
		"questions = $11, content = $12, tips = $13, salary_range = $14, tags = $15, " +
		"updated_at = NOW() " +
		"WHERE id = $1 AND deleted = FALSE RETURNING " + selectColumns
	d, scanErr := scanInterviewRow(q.QueryRow(
		ctx, sql,
		id, valid.IsAnonymous, valid.Company, valid.Role, valid.Level, valid.Location,
		valid.InterviewDate, valid.Difficulty, valid.Outcome, valid.RoundsSummary,
		qBytes, valid.Content, valid.Tips, valid.SalaryRange, tags,
	))
	if errors.Is(scanErr, pgx.ErrNoRows) {
		return nil, nil
	}
	if scanErr != nil {
		return nil, apperr.Internal(scanErr.Error())
	}
	return d, nil
}

// SoftDeleteByID soft-deletes an active interview experience by UUID id.
func SoftDeleteByID(ctx context.Context, q base.DBTX, id uuid.UUID) (int64, *apperr.AppError) {
	tag, err := q.Exec(
		ctx,
		"UPDATE interviews SET deleted = TRUE, updated_at = NOW() WHERE id = $1 AND deleted = FALSE",
		id,
	)
	if err != nil {
		return 0, apperr.Internal(err.Error())
	}
	return tag.RowsAffected(), nil
}

// ToggleHelpful atomically toggles userID inside helpful_user_ids and returns (count, hasMarked, found, err).
func ToggleHelpful(ctx context.Context, q base.DBTX, id, userID uuid.UUID) (int, bool, bool, *apperr.AppError) {
	var ids []uuid.UUID
	err := q.QueryRow(
		ctx,
		"UPDATE interviews SET "+
			"helpful_user_ids = CASE "+
			"WHEN $2 = ANY(helpful_user_ids) THEN array_remove(helpful_user_ids, $2) "+
			"ELSE array_append(helpful_user_ids, $2) "+
			"END "+
			"WHERE id = $1 AND deleted = FALSE "+
			"RETURNING helpful_user_ids",
		id, userID,
	).Scan(&ids)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, false, nil
	}
	if err != nil {
		return 0, false, false, apperr.Internal(err.Error())
	}
	return len(ids), slices.Contains(ids, userID), true, nil
}
