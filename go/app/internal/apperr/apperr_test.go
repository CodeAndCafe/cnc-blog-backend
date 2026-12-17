package apperr

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestWriteExpressJSONHeadersETagAndNoNewline(t *testing.T) {
	rec := httptest.NewRecorder()
	type payload struct {
		Status string `json:"status"`
		Count  int    `json:"count"`
		HTML   string `json:"html"`
	}
	WriteExpressJSON(rec, http.StatusOK, payload{Status: "ok", Count: 1, HTML: "<b>a&b</b>"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("ct = %q", ct)
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `W/"`) {
		t.Fatalf("etag = %q", etag)
	}
	wantBody := `{"status":"ok","count":1,"html":"<b>a&b</b>"}`
	if rec.Body.String() != wantBody {
		t.Fatalf("body = %q, want %q", rec.Body.String(), wantBody)
	}
}

func TestWriteExpressNotFoundHTMLExactContract(t *testing.T) {
	rec := httptest.NewRecorder()
	WriteExpressNotFoundHTML(rec, http.MethodGet, "/api/does-not-exist")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d", rec.Code)
	}
	if rec.Header().Get("Content-Type") != "text/html; charset=utf-8" ||
		rec.Header().Get("Content-Security-Policy") != "default-src 'none'" ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" ||
		rec.Header().Get("ETag") != "" {
		t.Fatalf("headers = %v", rec.Header())
	}
	want := "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Cannot GET /api/does-not-exist</pre>\n</body>\n</html>\n"
	if rec.Body.String() != want || len(rec.Body.Bytes()) != 157 {
		t.Fatalf("body len=%d got %q", len(rec.Body.Bytes()), rec.Body.String())
	}
}

func TestWriteResultDTOKeyOrder(t *testing.T) {
	up, err := MarshalJSONNoEscape(NewUpdateWriteOpResult(1, 1))
	if err != nil {
		t.Fatal(err)
	}
	wantUp := `{"acknowledged":true,"modifiedCount":1,"upsertedId":null,"upsertedCount":0,"matchedCount":1}`
	if string(up) != wantUp {
		t.Fatalf("got %s, want %s", up, wantUp)
	}
	del, err := MarshalJSONNoEscape(NewDeleteResult(1))
	if err != nil {
		t.Fatal(err)
	}
	if string(del) != `{"acknowledged":true,"deletedCount":1}` {
		t.Fatalf("got %s", del)
	}
}

func TestAppErrorEnvelopes(t *testing.T) {
	rec := httptest.NewRecorder()
	StatusMessage(http.StatusUnauthorized, "nope").WriteResponse(rec)
	if rec.Code != 401 || rec.Body.String() != `{"status":401,"message":"nope"}` {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}

	rec2 := httptest.NewRecorder()
	AuthError(http.StatusServiceUnavailable, "no sso").WriteResponse(rec2)
	if rec2.Code != 503 || rec2.Body.String() != `{"error":"no sso"}` {
		t.Fatalf("got %d %s", rec2.Code, rec2.Body.String())
	}

	rec3 := httptest.NewRecorder()
	Internal("boom").WriteResponse(rec3)
	if rec3.Code != 500 || rec3.Body.String() != `{"title":"Not Found","message":"boom"}` {
		t.Fatalf("got %d %s", rec3.Code, rec3.Body.String())
	}

	// *pgconn.PgError via FromError (including wrapped) and via Internal(pgErr.Error())
	// must serialize as Rust-compatible {"title":"Not Found","message":"db error"}.
	pgErr := &pgconn.PgError{
		Severity:       "ERROR",
		Code:           "23505",
		Message:        `duplicate key value violates unique constraint "users_email_key"`,
		ConstraintName: "users_email_key",
	}
	wrappedPg := fmt.Errorf("insert user: %w", pgErr)
	fromErr := FromError(wrappedPg)
	if fromErr.StatusCode() != 500 || fromErr.Message != "db error" {
		t.Fatalf("FromError(pgErr) = %+v", fromErr)
	}
	rec4 := httptest.NewRecorder()
	fromErr.WriteResponse(rec4)
	if rec4.Code != 500 || rec4.Body.String() != `{"title":"Not Found","message":"db error"}` {
		t.Fatalf("FromError response = %d %s", rec4.Code, rec4.Body.String())
	}

	rec5 := httptest.NewRecorder()
	Internal(pgErr.Error()).WriteResponse(rec5)
	if rec5.Code != 500 || rec5.Body.String() != `{"title":"Not Found","message":"db error"}` {
		t.Fatalf("Internal(pgErr.Error()) response = %d %s", rec5.Code, rec5.Body.String())
	}
}

func TestDecodeAppJSONAndFormURLEncoded(t *testing.T) {
	type body struct {
		Name *string `json:"name"`
	}
	reqEmpty := httptest.NewRequest(http.MethodPost, "/", nil)
	parsed, appErr := DecodeAppJSON[body](reqEmpty)
	if appErr != nil || parsed.Name != nil {
		t.Fatalf("empty got (%+v, %v)", parsed, appErr)
	}

	reqBad := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{bad"))
	_, appErr = DecodeAppJSON[body](reqBad)
	if appErr == nil || appErr.StatusCode() != http.StatusBadRequest {
		t.Fatalf("bad got %v", appErr)
	}

	reqBig := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader([]byte(`{"name":"0123456789"}`)))
	rec := httptest.NewRecorder()
	_, appErr = DecodeAppJSONWithLimit[body](rec, reqBig, 5)
	if appErr == nil || appErr.StatusCode() != http.StatusRequestEntityTooLarge {
		t.Fatalf("big got %v", appErr)
	}

	type reg struct {
		Username       *string `json:"username"`
		Email          *string `json:"email"`
		FullName       *string `json:"fullName"`
		AvatarImageURL *string `json:"avatarImageUrl"`
	}
	reqForm := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(
		"username=bob&email=bob%2B1%40example.com&fullName=Nguy%E1%BB%85n+V%C4%83n+B&avatarImageUrl=https%3A%2F%2Fexample.com%2Fa.png",
	))
	reqForm.Header.Set("Content-Type", "Application/X-WWW-Form-Urlencoded; charset=UTF-8")
	gotReg, appErr := DecodeAppJSON[reg](reqForm)
	if appErr != nil || *gotReg.Username != "bob" || *gotReg.Email != "bob+1@example.com" || *gotReg.FullName != "Nguyễn Văn B" {
		t.Fatalf("form reg got (%+v, %v)", gotReg, appErr)
	}

	for _, tc := range []struct {
		raw  string
		want []any
	}{
		{"categories=rust&categories=backend", []any{"rust", "backend"}},
		{"categories[]=rust", []any{"rust"}},
		{"categories[0]=rust&categories[1]=axum", []any{"rust", "axum"}},
	} {
		m := DecodeFormURLEncoded([]byte(tc.raw))
		if !reflect.DeepEqual(m["categories"], tc.want) {
			t.Fatalf("%s -> %#v, want %#v", tc.raw, m["categories"], tc.want)
		}
	}
}
