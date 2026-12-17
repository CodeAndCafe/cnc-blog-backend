package blog

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/apperr"
	"github.com/CodeAndCafe/cnc-blog-backend/go/app/internal/models/base"
)

func strPtr(s string) *string { return &s }

func TestBlogCreateAndReadJSONExactKeyOrder(t *testing.T) {
	dt := time.UnixMilli(1764694766000).UTC()
	blogUUID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440022")
	userUUID := uuid.MustParse("550e8400-e29b-41d4-a716-446655440001")

	doc := BlogDoc{
		ID:          blogUUID,
		UserID:      &userUUID,
		Name:        "New Rust Blog",
		Description: strPtr("Migrating Express to Axum"),
		Image:       nil,
		Level:       strPtr("intermediate"),
		Slug:        "new-rust-blog-migrating-express-to-axum",
		Deleted:     false,
		DeletedAt:   nil,
		CreatedAt:   dt,
		UpdatedAt:   dt,
		Version:     0,
	}

	createBytes, err := apperr.MarshalJSONNoEscape(doc.ToCreateJSON())
	if err != nil {
		t.Fatal(err)
	}
	wantCreate := `{"user_id":"550e8400-e29b-41d4-a716-446655440001","name":"New Rust Blog","description":"Migrating Express to Axum","level":"intermediate","id":"550e8400-e29b-41d4-a716-446655440022","_id":"550e8400-e29b-41d4-a716-446655440022","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"new-rust-blog-migrating-express-to-axum","blogId":"550e8400-e29b-41d4-a716-446655440022","__v":0}`
	if string(createBytes) != wantCreate {
		t.Fatalf("create json:\ngot:  %s\nwant: %s", createBytes, wantCreate)
	}

	readBytes, err := apperr.MarshalJSONNoEscape(doc.ToReadJSON())
	if err != nil {
		t.Fatal(err)
	}
	wantRead := `{"_id":"550e8400-e29b-41d4-a716-446655440022","id":"550e8400-e29b-41d4-a716-446655440022","user_id":"550e8400-e29b-41d4-a716-446655440001","name":"New Rust Blog","description":"Migrating Express to Axum","level":"intermediate","deleted":false,"createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"new-rust-blog-migrating-express-to-axum","blogId":"550e8400-e29b-41d4-a716-446655440022","__v":0}`
	if string(readBytes) != wantRead {
		t.Fatalf("read json:\ngot:  %s\nwant: %s", readBytes, wantRead)
	}

	deletedDoc := doc
	deletedDoc.Image = strPtr("cover.png")
	deletedDoc.Deleted = true
	deletedDoc.DeletedAt = &dt
	delBytes, err := apperr.MarshalJSONNoEscape(deletedDoc.ToReadJSON())
	if err != nil {
		t.Fatal(err)
	}
	wantDel := `{"_id":"550e8400-e29b-41d4-a716-446655440022","id":"550e8400-e29b-41d4-a716-446655440022","user_id":"550e8400-e29b-41d4-a716-446655440001","name":"New Rust Blog","description":"Migrating Express to Axum","image":"cover.png","level":"intermediate","deleted":true,"deletedAt":"2025-12-02T16:59:26.000Z","createdAt":"2025-12-02T16:59:26.000Z","updatedAt":"2025-12-02T16:59:26.000Z","slug":"new-rust-blog-migrating-express-to-axum","blogId":"550e8400-e29b-41d4-a716-446655440022","__v":0}`
	if string(delBytes) != wantDel {
		t.Fatalf("deleted read json:\ngot:  %s\nwant: %s", delBytes, wantDel)
	}
}

func TestBlogUpdatePatchIsEmpty(t *testing.T) {
	var patch BlogUpdatePatch
	if !patch.IsEmpty() {
		t.Fatal("expected empty")
	}
	patch.Image = base.NullString()
	if patch.IsEmpty() {
		t.Fatal("expected non-empty")
	}
}
