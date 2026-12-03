package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"myposts/internal/domain"
)

var (
	postTestActor = uuid.MustParse("b6024da8-4e84-4596-9893-75a982576dcb")
	postTestOther = uuid.MustParse("35617600-5296-4df5-90a4-271ca266d380")
	postTestID    = uuid.MustParse("12345678-9abc-4def-8abc-123456789abc")
)

func TestPostServiceListPosts(t *testing.T) {
	boundary := time.UnixMicro(-1234567).UTC()
	first := domain.PostSummary{ID: postTestOther, AuthorID: postTestActor, AuthorLogin: "alice", Title: "first", CreatedAt: boundary.Add(time.Second), UpdatedAt: boundary.Add(time.Second)}
	last := domain.PostSummary{ID: postTestID, AuthorID: postTestOther, AuthorLogin: "bob", Title: "last", CreatedAt: boundary, UpdatedAt: boundary, IsMine: true}
	extra := domain.PostSummary{ID: postTestActor, AuthorID: postTestActor, AuthorLogin: "alice", Title: "extra", CreatedAt: boundary.Add(-time.Second), UpdatedAt: boundary.Add(-time.Second)}
	var calls int
	repo := &postRepoStub{list: func(_ context.Context, after *domain.Cursor, limit int) ([]domain.PostSummary, error) {
		calls++
		switch calls {
		case 1:
			if after != nil || limit != 3 {
				t.Fatalf("first query: after=%+v, limit=%d; want nil and 3", after, limit)
			}
			return []domain.PostSummary{first, last, extra}, nil
		case 2:
			if after == nil || after.ID != last.ID || !after.CreatedAt.Equal(boundary) || limit != 21 {
				t.Fatalf("next query: after=%+v, limit=%d; want boundary and 21", after, limit)
			}
			return []domain.PostSummary{extra}, nil
		default:
			t.Fatalf("unexpected list call %d", calls)
			return nil, nil
		}
	}}
	svc := NewPostService(repo, nil)
	size := int32(2)
	items, next, err := svc.ListPosts(t.Context(), postTestActor, &size, "")
	if err != nil || len(items) != 2 || items[0].ID != first.ID || !items[0].IsMine || items[1].ID != last.ID || items[1].IsMine || next != samplePostCursor {
		t.Fatalf("first page = (%+v, %q, %v)", items, next, err)
	}
	items, next, err = svc.ListPosts(t.Context(), postTestActor, nil, next)
	if err != nil || len(items) != 1 || items[0].ID != extra.ID || !items[0].IsMine || next != "" {
		t.Fatalf("last page = (%+v, %q, %v)", items, next, err)
	}
}

func TestPostServiceListPostsValidation(t *testing.T) {
	svc := NewPostService(nil, nil)
	for _, size := range []int32{-1, 0, 101} {
		if _, _, err := svc.ListPosts(t.Context(), postTestActor, &size, ""); !errors.Is(err, domain.ErrInvalidArgument) {
			t.Errorf("page size %d: got %v, want ErrInvalidArgument", size, err)
		}
	}
	if _, _, err := svc.ListPosts(t.Context(), postTestActor, nil, "invalid"); !errors.Is(err, domain.ErrInvalidArgument) {
		t.Errorf("invalid cursor: got %v, want ErrInvalidArgument", err)
	}
}

func TestPostServiceGetPost(t *testing.T) {
	created := time.UnixMicro(1234567).UTC()
	post := domain.Post{
		PostSummary: domain.PostSummary{ID: postTestID, AuthorID: postTestActor, AuthorLogin: "alice", Title: "title", CreatedAt: created, UpdatedAt: created},
		Body:        "body",
	}
	svc := NewPostService(&postRepoStub{get: func(_ context.Context, id uuid.UUID) (domain.Post, error) {
		if id != postTestID {
			t.Fatalf("get ID = %s, want %s", id, postTestID)
		}
		return post, nil
	}}, nil)
	for _, tc := range []struct {
		actor  uuid.UUID
		isMine bool
	}{{postTestActor, true}, {postTestOther, false}} {
		got, err := svc.GetPost(t.Context(), tc.actor, postTestID.String())
		want := post
		want.IsMine = tc.isMine
		if err != nil || got != want {
			t.Errorf("GetPost as %s = (%+v, %v), want %+v", tc.actor, got, err, want)
		}
	}
}

func TestPostServiceCreatePost(t *testing.T) {
	title := strings.Repeat("界", 200)
	body := strings.Repeat("𐐀", 50000)
	var called bool
	svc := NewPostService(&postRepoStub{create: func(_ context.Context, author uuid.UUID, gotTitle, gotBody string) error {
		called = true
		if author != postTestActor || gotTitle != title || gotBody != body {
			t.Errorf("create did not pass the actor and trimmed text at the rune limits")
		}
		return nil
	}}, nil)
	if err := svc.CreatePost(t.Context(), postTestActor, "\u2003"+title+"\n", "\t"+body+" "); err != nil || !called {
		t.Fatalf("CreatePost: called=%v, err=%v", called, err)
	}
}

func TestPostServiceCreatePostValidation(t *testing.T) {
	svc := NewPostService(nil, nil)
	for _, tc := range []struct{ name, title, body string }{
		{"blank title", " \t", "body"},
		{"blank body", "title", "\u2003"},
		{"long title", strings.Repeat("界", 201), "body"},
		{"long body", "title", strings.Repeat("𐐀", 50001)},
		{"NUL in title", "post\x00title", "body"},
		{"NUL in body", "title", "post\x00body"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := svc.CreatePost(t.Context(), postTestActor, tc.title, tc.body); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("CreatePost = %v, want ErrInvalidArgument", err)
			}
		})
	}
}

func TestPostServicePostIDValidation(t *testing.T) {
	svc := NewPostService(nil, nil)
	title := "title"
	for _, id := range []string{"", "not-a-uuid", uuid.Nil.String(), strings.ToUpper(postTestID.String()), " " + postTestID.String(), strings.ReplaceAll(postTestID.String(), "-", "")} {
		_, getErr := svc.GetPost(t.Context(), postTestActor, id)
		for method, err := range map[string]error{
			"GetPost":    getErr,
			"UpdatePost": svc.UpdatePost(t.Context(), postTestActor, id, domain.PostPatch{Title: &title}),
			"DeletePost": svc.DeletePost(t.Context(), postTestActor, id),
		} {
			if !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("%s(%q) = %v, want ErrInvalidArgument", method, id, err)
			}
		}
	}
}

func TestPostServiceUpdatePostValidation(t *testing.T) {
	svc := NewPostService(nil, nil)
	title, blank, nul := "valid title", " \n ", "bad\x00text"
	longTitle, longBody := strings.Repeat("界", 201), strings.Repeat("𐐀", 50001)
	for _, tc := range []struct {
		name  string
		patch domain.PostPatch
	}{
		{"absent fields", domain.PostPatch{}},
		{"blank title", domain.PostPatch{Title: &blank}},
		{"NUL body with valid title", domain.PostPatch{Title: &title, Body: &nul}},
		{"long title", domain.PostPatch{Title: &longTitle}},
		{"long body", domain.PostPatch{Body: &longBody}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := svc.UpdatePost(t.Context(), postTestActor, postTestID.String(), tc.patch); !errors.Is(err, domain.ErrInvalidArgument) {
				t.Errorf("UpdatePost = %v, want ErrInvalidArgument", err)
			}
		})
	}
}

func TestPostServiceMutationRequiresOwner(t *testing.T) {
	type txKey struct{}
	for _, method := range []string{"update", "delete"} {
		for _, tc := range []struct {
			name     string
			owner    uuid.UUID
			lookup   error
			want     error
			wantSave bool
		}{
			{name: "missing", lookup: domain.ErrPostNotFound, want: domain.ErrPostNotFound},
			{name: "foreign author", owner: postTestOther, want: domain.ErrPostForbidden},
			{name: "owner", owner: postTestActor, wantSave: true},
		} {
			t.Run(method+"/"+tc.name, func(t *testing.T) {
				var locked, wrote bool
				txCtx := context.WithValue(t.Context(), txKey{}, true)
				checkWrite := func(ctx context.Context, id, actor uuid.UUID) {
					if !locked || ctx != txCtx || id != postTestID || actor != postTestActor {
						t.Fatalf("write must follow the lock using the same transaction, post ID and actor")
					}
					wrote = true
				}
				repo := &postRepoStub{
					lock: func(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
						if ctx != txCtx || id != postTestID {
							t.Fatalf("lock must use the transaction and requested post ID")
						}
						locked = true
						return tc.owner, tc.lookup
					},
				}
				svc := NewPostService(repo, postTestTx(func(ctx context.Context, fn func(context.Context) error) error {
					if ctx != t.Context() {
						t.Fatal("transaction must inherit request context")
					}
					return fn(txCtx)
				}))
				var err error
				if method == "update" {
					title := " \u2003new title\n"
					repo.update = func(ctx context.Context, id, actor uuid.UUID, patch domain.PostPatch) error {
						checkWrite(ctx, id, actor)
						if patch.Title == nil || *patch.Title != "new title" || patch.Body != nil {
							t.Error("update must pass the trimmed title and leave the body absent")
						}
						return nil
					}
					err = svc.UpdatePost(t.Context(), postTestActor, postTestID.String(), domain.PostPatch{Title: &title})
					if title != " \u2003new title\n" {
						t.Error("UpdatePost modified the caller's patch")
					}
				} else {
					repo.delete = func(ctx context.Context, id, actor uuid.UUID) error {
						checkWrite(ctx, id, actor)
						return nil
					}
					err = svc.DeletePost(t.Context(), postTestActor, postTestID.String())
				}
				if !locked || wrote != tc.wantSave || !errors.Is(err, tc.want) {
					t.Errorf("%s: locked=%v, wrote=%v, err=%v; want locked=true, wrote=%v, err=%v", method, locked, wrote, err, tc.wantSave, tc.want)
				}
			})
		}
	}
}

type postRepoStub struct {
	list   func(context.Context, *domain.Cursor, int) ([]domain.PostSummary, error)
	get    func(context.Context, uuid.UUID) (domain.Post, error)
	create func(context.Context, uuid.UUID, string, string) error
	lock   func(context.Context, uuid.UUID) (uuid.UUID, error)
	update func(context.Context, uuid.UUID, uuid.UUID, domain.PostPatch) error
	delete func(context.Context, uuid.UUID, uuid.UUID) error
}

func (s *postRepoStub) ListPosts(ctx context.Context, after *domain.Cursor, limit int) ([]domain.PostSummary, error) {
	return s.list(ctx, after, limit)
}

func (s *postRepoStub) GetPost(ctx context.Context, id uuid.UUID) (domain.Post, error) {
	return s.get(ctx, id)
}

func (s *postRepoStub) CreatePost(ctx context.Context, author uuid.UUID, title, body string) error {
	return s.create(ctx, author, title, body)
}

func (s *postRepoStub) LockPostAuthor(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	return s.lock(ctx, id)
}

func (s *postRepoStub) UpdatePost(ctx context.Context, id, actor uuid.UUID, patch domain.PostPatch) error {
	return s.update(ctx, id, actor, patch)
}

func (s *postRepoStub) DeletePost(ctx context.Context, id, actor uuid.UUID) error {
	return s.delete(ctx, id, actor)
}

type postTestTx func(context.Context, func(context.Context) error) error

func (tx postTestTx) WithinTransaction(ctx context.Context, fn func(context.Context) error) error {
	return tx(ctx, fn)
}
