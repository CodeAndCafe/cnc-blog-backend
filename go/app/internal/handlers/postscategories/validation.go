package postscategories

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/cv"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/post"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/user"
)

type createPostInput struct {
	title         string
	content       string
	description   string
	image         string
	categories    []string
	defaultLocale string
	translations  post.PostTranslations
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
