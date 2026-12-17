// Package base provides shared model utilities ported from rust/app/src/units/util/models/mod.rs:
// JS ISO timestamp formatting, V8-compatible f64 JSON conversion, UUID v7 generation & parsing,
// and a minimal DBTX interface matching *pgxpool.Pool, *pgxpool.Conn, *pgx.Conn, and pgx.Tx.
package base

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/utilrs"
)

// DBTX abstracts pgx query execution across *pgxpool.Pool, *pgxpool.Conn, *pgx.Conn, and pgx.Tx
// (equivalent to Rust deadpool_postgres::GenericClient).
type DBTX interface {
	Exec(ctx context.Context, sql string, arguments ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// OptionalString represents a tri-state string patch field (None -> Set:false, Some(None) -> Set:true/Value:nil,
// Some(Some(v)) -> Set:true/Value:&v).
type OptionalString struct {
	Set   bool
	Value *string
}

// SomeString returns a set, non-null OptionalString.
func SomeString(v string) OptionalString {
	return OptionalString{Set: true, Value: &v}
}

// NullString returns a set, explicitly-null OptionalString.
func NullString() OptionalString {
	return OptionalString{Set: true, Value: nil}
}

// OptionalUUID represents a tri-state UUID patch field.
type OptionalUUID struct {
	Set   bool
	Value *uuid.UUID
}

// SomeUUID returns a set, non-null OptionalUUID.
func SomeUUID(v uuid.UUID) OptionalUUID {
	return OptionalUUID{Set: true, Value: &v}
}

// NullUUID returns a set, explicitly-null OptionalUUID.
func NullUUID() OptionalUUID {
	return OptionalUUID{Set: true, Value: nil}
}

// FormatJSISO formats a UTC time identically to JS Date.prototype.toISOString()
// (YYYY-MM-DDTHH:MM:SS.sssZ, always retaining trailing millisecond zeros).
func FormatJSISO(dt time.Time) string {
	return utilrs.FormatJSISO(dt)
}

// JSF64ToJSON converts a float64 into a JSON-serializable value matching V8 JSON.stringify:
// NaN/±Infinity -> nil (JSON null), -0.0 -> int64(0), integral safe ints -> int64, else float64.
func JSF64ToJSON(v float64) any {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	if v == 0 {
		return int64(0)
	}
	if math.Trunc(v) == v && v >= -9007199254740991.0 && v <= 9007199254740991.0 {
		return int64(v)
	}
	return v
}

// GenerateUUID generates a time-ordered RFC 9562 UUID v7 identifier.
func GenerateUUID() uuid.UUID {
	return uuid.Must(uuid.NewV7())
}

// UUIDRandomSuffix returns the trailing n hex characters of id (excluding hyphens), which live
// in the random rand_b bits of UUID v7 rather than the leading Unix millisecond timestamp bits.
func UUIDRandomSuffix(id uuid.UUID, n int) string {
	simple := strings.ReplaceAll(id.String(), "-", "")
	if n <= 0 || n >= len(simple) {
		return simple
	}
	return simple[len(simple)-n:]
}

// ParseUUIDID parses a UUID string (canonical hyphenated, simple 32-hex, braced, or urn)
// matching Rust uuid::Uuid::parse_str, or returns 400 Bad Request with "Invalid {model} UUID: {raw}".
func ParseUUIDID(raw, model string) (uuid.UUID, *apperr.AppError) {
	id, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil {
		return uuid.Nil, apperr.StatusMessage(
			http.StatusBadRequest,
			fmt.Sprintf("Invalid %s UUID: %s", model, raw),
		)
	}
	return id, nil
}
