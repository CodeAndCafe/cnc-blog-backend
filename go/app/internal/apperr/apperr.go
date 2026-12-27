// Package apperr provides Express-compatible JSON/HTML error responses,
// weak ETag computation, and JSON/form-urlencoded request body decoding.
package apperr

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"
)

const (
	CacheControlPrivateNoStore = "private, no-store"
	CacheControlPublicSWR      = "public, max-age=30, stale-while-revalidate=60"
)

// StatusMessageError is the standard controller / validateToken JSON error envelope.
type StatusMessageError struct {
	Status  int    `json:"status"`
	Message string `json:"message"`
}

// AuthErrorBody is the /auth/* JSON error envelope.
type AuthErrorBody struct {
	Error string `json:"error"`
}

// FallbackErrorBody is the Express errorHandle.js fallback envelope.
type FallbackErrorBody struct {
	Title   string  `json:"title"`
	Message string  `json:"message"`
	Stack   *string `json:"stack,omitempty"`
}

// UpdateWriteOpResultJSON preserves exact MongoDB/Mongoose UpdateWriteOpResult JSON key order.
type UpdateWriteOpResultJSON struct {
	Acknowledged  bool  `json:"acknowledged"`
	ModifiedCount int64 `json:"modifiedCount"`
	UpsertedID    any   `json:"upsertedId"`
	UpsertedCount int64 `json:"upsertedCount"`
	MatchedCount  int64 `json:"matchedCount"`
}

// NewUpdateWriteOpResult constructs an UpdateWriteOpResultJSON with acknowledged=true and upsertedId=null.
func NewUpdateWriteOpResult(matchedCount, modifiedCount int64) UpdateWriteOpResultJSON {
	return UpdateWriteOpResultJSON{
		Acknowledged:  true,
		ModifiedCount: modifiedCount,
		UpsertedID:    nil,
		UpsertedCount: 0,
		MatchedCount:  matchedCount,
	}
}

// DeleteResultJSON preserves exact MongoDB/Mongoose DeleteResult JSON key order.
type DeleteResultJSON struct {
	Acknowledged bool  `json:"acknowledged"`
	DeletedCount int64 `json:"deletedCount"`
}

// NewDeleteResult constructs a DeleteResultJSON with acknowledged=true.
func NewDeleteResult(deletedCount int64) DeleteResultJSON {
	return DeleteResultJSON{
		Acknowledged: true,
		DeletedCount: deletedCount,
	}
}

// Kind distinguishes Express error envelope variants.
type Kind int

const (
	KindStatusMessage Kind = iota
	KindAuthError
	KindInternal
	KindBadRequest
	KindPayloadTooLarge
)

// AppError represents an application error mapped to an Express-compatible JSON response.
type AppError struct {
	Kind    Kind
	Status  int
	Message string
}

func (e *AppError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// StatusCode returns the HTTP status code associated with this error.
func (e *AppError) StatusCode() int {
	if e == nil {
		return http.StatusOK
	}
	switch e.Kind {
	case KindStatusMessage, KindAuthError:
		return e.Status
	case KindBadRequest:
		return http.StatusBadRequest
	case KindPayloadTooLarge:
		return http.StatusRequestEntityTooLarge
	default:
		return http.StatusInternalServerError
	}
}

// StatusMessage creates a {"status":<code>,"message":"..."} error.
func StatusMessage(status int, message string) *AppError {
	return &AppError{Kind: KindStatusMessage, Status: status, Message: message}
}

// AuthError creates a {"error":"..."} error.
func AuthError(status int, errMsg string) *AppError {
	return &AppError{Kind: KindAuthError, Status: status, Message: errMsg}
}

// Internal creates a 500 fallback error with title="Not Found" (matching errorHandle.js).
func Internal(message string) *AppError {
	return &AppError{Kind: KindInternal, Status: http.StatusInternalServerError, Message: message}
}

// BadRequest creates a 400 StatusMessage error.
func BadRequest(message string) *AppError {
	return &AppError{Kind: KindBadRequest, Status: http.StatusBadRequest, Message: message}
}

// PayloadTooLarge creates a 413 StatusMessage error.
func PayloadTooLarge(message string) *AppError {
	return &AppError{Kind: KindPayloadTooLarge, Status: http.StatusRequestEntityTooLarge, Message: message}
}

// isPgErrorMessage detects pgconn.PgError.Error() strings ("<SEVERITY>: <msg> (SQLSTATE <5-char>)")
// passed through Internal(err.Error()) so HTTP 500 JSON matches Rust tokio_postgres ("db error")
// without leaking PostgreSQL constraint or schema names.
func isPgErrorMessage(msg string) bool {
	const prefix = " (SQLSTATE "
	const tailLen = len(prefix) + 5 + 1 // " (SQLSTATE XXXXX)"
	if len(msg) < tailLen || msg[len(msg)-1] != ')' {
		return false
	}
	tail := msg[len(msg)-tailLen:]
	if !strings.HasPrefix(tail, prefix) {
		return false
	}
	code := tail[len(prefix) : len(prefix)+5]
	for i := 0; i < 5; i++ {
		c := code[i]
		if !((c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z')) {
			return false
		}
	}
	return true
}

// FromError wraps any error into an *AppError (returning it directly if already *AppError).
// PostgreSQL server errors (*pgconn.PgError) are logged in full and mapped to Internal("db error")
// to match Rust tokio_postgres::Error::Display and avoid leaking constraint details.
func FromError(err error) *AppError {
	if err == nil {
		return nil
	}
	var appErr *AppError
	if errors.As(err, &appErr) {
		return appErr
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		slog.Error(
			"Database error",
			"code", pgErr.Code,
			"severity", pgErr.Severity,
			"message", pgErr.Message,
			"detail", pgErr.Detail,
			"constraint", pgErr.ConstraintName,
		)
		return Internal("db error")
	}
	return Internal(err.Error())
}

// WriteResponse serializes the AppError into w with Express-compatible headers and ETag.
func (e *AppError) WriteResponse(w http.ResponseWriter) {
	if e == nil {
		return
	}
	switch e.Kind {
	case KindStatusMessage:
		WriteExpressJSON(w, e.Status, StatusMessageError{
			Status:  e.Status,
			Message: e.Message,
		})
	case KindAuthError:
		WriteExpressJSON(w, e.Status, AuthErrorBody{
			Error: e.Message,
		})
	case KindInternal:
		slog.Error("Internal server error", "error", e.Message)
		msg := e.Message
		if isPgErrorMessage(msg) {
			msg = "db error"
		}
		WriteExpressJSON(w, http.StatusInternalServerError, FallbackErrorBody{
			Title:   "Not Found",
			Message: msg,
			Stack:   nil,
		})
	case KindBadRequest:
		WriteExpressJSON(w, http.StatusBadRequest, StatusMessageError{
			Status:  http.StatusBadRequest,
			Message: e.Message,
		})
	case KindPayloadTooLarge:
		WriteExpressJSON(w, http.StatusRequestEntityTooLarge, StatusMessageError{
			Status:  http.StatusRequestEntityTooLarge,
			Message: e.Message,
		})
	}
}

// ComputeWeakETag computes a weak Express-style ETag: W/"<hex-len>-<base64url(sha256[:18])>".
func ComputeWeakETag(body []byte) string {
	sum := sha256.Sum256(body)
	tagHash := base64.RawURLEncoding.EncodeToString(sum[:18])
	return fmt.Sprintf(`W/"%x-%s"`, len(body), tagHash)
}

const maxPooledJSONBufferCap = 64 * 1024

var jsonBufPool = sync.Pool{
	New: func() any {
		return bytes.NewBuffer(make([]byte, 0, 512))
	},
}

// MarshalJSONNoEscape marshals payload as compact JSON without HTML-escaping <, >, &
// and without a trailing newline (matching Rust serde_json::to_vec / Express res.json).
func MarshalJSONNoEscape(payload any) ([]byte, error) {
	buf := jsonBufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer func() {
		if buf.Cap() <= maxPooledJSONBufferCap {
			buf.Reset()
			jsonBufPool.Put(buf)
		}
	}()

	enc := json.NewEncoder(buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(payload); err != nil {
		return nil, err
	}
	b := buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	out := make([]byte, len(b))
	copy(out, b)
	return out, nil
}

// WriteExpressJSON writes an Express-compatible JSON response (UTF-8 charset, weak ETag, no trailing newline).
func WriteExpressJSON(w http.ResponseWriter, status int, payload any) {
	body, err := MarshalJSONNoEscape(payload)
	if err != nil {
		slog.Error("Failed to serialize JSON response", "error", err)
		msgBytes, _ := MarshalJSONNoEscape(err.Error())
		if len(msgBytes) == 0 {
			msgBytes = []byte(`"internal"`)
		}
		fallback := fmt.Sprintf(`{"title":"Not Found","message":%s}`, string(msgBytes))
		WriteExpressJSONBytes(w, http.StatusInternalServerError, []byte(fallback))
		return
	}
	WriteExpressJSONBytes(w, status, body)
}

// WriteExpressJSONBytes writes pre-serialized JSON bytes with Express-compatible headers and weak ETag.
func WriteExpressJSONBytes(w http.ResponseWriter, status int, body []byte) {
	WriteExpressJSONBytesWithETag(w, status, body, "")
}

// WriteExpressJSONBytesWithETag writes pre-serialized JSON bytes reusing a pre-computed weak ETag when non-empty.
func WriteExpressJSONBytesWithETag(w http.ResponseWriter, status int, body []byte, etag string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if etag == "" {
		etag = ComputeWeakETag(body)
	}
	w.Header().Set("ETag", etag)
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// SetCacheControl sets the Cache-Control response header.
func SetCacheControl(w http.ResponseWriter, value string) {
	w.Header().Set("Cache-Control", value)
}

func escapeHTML(raw string) string {
	var out strings.Builder
	out.Grow(len(raw))
	for _, ch := range raw {
		switch ch {
		case '&':
			out.WriteString("&amp;")
		case '<':
			out.WriteString("&lt;")
		case '>':
			out.WriteString("&gt;")
		case '"':
			out.WriteString("&quot;")
		case '\'':
			out.WriteString("&#39;")
		default:
			out.WriteRune(ch)
		}
	}
	return out.String()
}

// WriteExpressNotFoundHTML writes Express finalhandler@2.1.0's exact 404 HTML response.
func WriteExpressNotFoundHTML(w http.ResponseWriter, method, originalPath string) {
	body := fmt.Sprintf(
		"<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Cannot %s %s</pre>\n</body>\n</html>\n",
		method,
		escapeHTML(originalPath),
	)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Del("ETag")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(body))
}

func isFormURLEncoded(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return false
	}
	mime, _, _ := strings.Cut(ct, ";")
	return strings.EqualFold(strings.TrimSpace(mime), "application/x-www-form-urlencoded")
}

func parseFormKey(rawKey string) (string, bool) {
	if base, ok := strings.CutSuffix(rawKey, "[]"); ok && base != "" {
		return base, true
	}
	if open := strings.IndexByte(rawKey, '['); open > 0 && strings.HasSuffix(rawKey, "]") {
		idx := rawKey[open+1 : len(rawKey)-1]
		if len(idx) > 0 {
			allDigits := true
			for i := 0; i < len(idx); i++ {
				if idx[i] < '0' || idx[i] > '9' {
					allDigits = false
					break
				}
			}
			if allDigits {
				return rawKey[:open], true
			}
		}
	}
	return rawKey, false
}

// DecodeFormURLEncoded decodes application/x-www-form-urlencoded bytes into a JSON-like object
// matching Express express.urlencoded({ extended: true }) for scalar fields, repeated keys,
// and key[]/key[i] arrays while preserving exact order of pairs.
func DecodeFormURLEncoded(raw []byte) map[string]any {
	result := make(map[string]any)
	if len(raw) == 0 {
		return result
	}
	query := string(raw)
	for query != "" {
		var part string
		part, query, _ = strings.Cut(query, "&")
		if part == "" {
			continue
		}
		rawK, rawV, _ := strings.Cut(part, "=")
		decodedK, errK := url.QueryUnescape(rawK)
		if errK != nil {
			decodedK = rawK
		}
		decodedV, errV := url.QueryUnescape(rawV)
		if errV != nil {
			decodedV = rawV
		}
		key, isArrayKey := parseFormKey(decodedK)
		existing, exists := result[key]
		if !exists {
			if isArrayKey {
				result[key] = []any{decodedV}
			} else {
				result[key] = decodedV
			}
		} else if arr, ok := existing.([]any); ok {
			result[key] = append(arr, decodedV)
		} else {
			result[key] = []any{existing, decodedV}
		}
	}
	return result
}

// DecodeAppJSON decodes a JSON or application/x-www-form-urlencoded request body into T,
// matching Rust's AppJson<T> extractor (empty body -> {}, malformed -> 400, too large -> 413).
func DecodeAppJSON[T any](r *http.Request) (T, *AppError) {
	var zero T
	formEncoded := isFormURLEncoded(r)
	var bodyBytes []byte
	if r.Body != nil {
		var err error
		bodyBytes, err = io.ReadAll(r.Body)
		if err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return zero, PayloadTooLarge("length limit exceeded")
			}
			return zero, BadRequest(err.Error())
		}
	}

	if formEncoded {
		obj := DecodeFormURLEncoded(bodyBytes)
		encoded, err := MarshalJSONNoEscape(obj)
		if err != nil {
			return zero, BadRequest(err.Error())
		}
		var out T
		if err := json.Unmarshal(encoded, &out); err != nil {
			return zero, BadRequest(err.Error())
		}
		return out, nil
	}

	if len(bodyBytes) == 0 {
		bodyBytes = []byte("{}")
	}
	var out T
	if err := json.Unmarshal(bodyBytes, &out); err != nil {
		return zero, BadRequest(err.Error())
	}
	return out, nil
}

// DecodeAppJSONWithLimit enforces an explicit maxBytes body limit before decoding with DecodeAppJSON.
func DecodeAppJSONWithLimit[T any](w http.ResponseWriter, r *http.Request, maxBytes int64) (T, *AppError) {
	if maxBytes > 0 && r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	}
	return DecodeAppJSON[T](r)
}
