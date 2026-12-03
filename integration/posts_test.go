//go:build integration

package integration_test

import (
	"slices"
	"testing"
	"time"

	"myposts/internal/domain"
	"myposts/internal/repository/postgres"
	"myposts/internal/service"

	"github.com/google/uuid"
)

func TestMigrationsUpDown(t *testing.T) {
	f := newFixture(t)
	countTables := func() int {
		return f.count(t, `SELECT count(*) FROM pg_tables WHERE schemaname = $1`, f.schema)
	}
	if got := countTables(); got != 3 {
		t.Fatalf("up migration: got %d private tables, want 3", got)
	}
	requireOK(t, "apply down migration", applyMigration(f.ctx, f.pool, migrationFile(t, "down")))
	if got := countTables(); got != 0 {
		t.Errorf("down migration: got %d remaining private tables, want 0", got)
	}
	requireOK(t, "reapply up migration", applyMigration(f.ctx, f.pool, migrationFile(t, "up")))
	if got := countTables(); got != 3 {
		t.Errorf("reapplied up migration: got %d private tables, want 3", got)
	}
}

func TestPostsCRUDAndOwnership(t *testing.T) {
	f := newFixture(t)
	posts := service.NewPostService(postgres.NewPostRepository(f.pool), postgres.NewTxManager(f.pool))
	author, reader := seedUser(t, f, "author_one"), seedUser(t, f, "reader_two")

	requireOK(t, "author creates post", posts.CreatePost(f.ctx, author, "  Title  ", "  Original body  "))
	items, cursor, err := posts.ListPosts(f.ctx, reader, nil, "")
	requireOK(t, "reader lists feed", err)
	if len(items) != 1 || cursor != "" {
		t.Fatalf("single-post feed: got %d items and cursor %q", len(items), cursor)
	}
	item := items[0]
	if item.ID == uuid.Nil || item.AuthorID != author || item.AuthorLogin != "author_one" || item.Title != "Title" || item.IsMine {
		t.Fatalf("reader feed item has incorrect ID, author, title or ownership: %+v", item)
	}
	id := item.ID.String()
	before, err := posts.GetPost(f.ctx, reader, id)
	requireOK(t, "reader opens another user's post", err)
	if before.Body != "Original body" || before.IsMine || before.CreatedAt.IsZero() || !before.CreatedAt.Equal(before.UpdatedAt) || before.AuthorID != author {
		t.Fatalf("created post has incorrect body, owner or timestamps: %+v", before)
	}

	title := "  Changed title  "
	patch := domain.PostPatch{Title: &title}
	requireError(t, "reader cannot patch", posts.UpdatePost(f.ctx, reader, id, patch), domain.ErrPostForbidden)
	requireError(t, "reader cannot delete", posts.DeletePost(f.ctx, reader, id), domain.ErrPostForbidden)
	unchanged, err := posts.GetPost(f.ctx, author, id)
	requireOK(t, "author opens post after forbidden operations", err)
	if !unchanged.IsMine || unchanged.Title != before.Title || unchanged.Body != before.Body || !unchanged.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("forbidden write changed the post, or owner was not recognized: %+v", unchanged)
	}

	requireOK(t, "author patches title only", posts.UpdatePost(f.ctx, author, id, patch))
	after, err := posts.GetPost(f.ctx, author, id)
	requireOK(t, "author opens patched post", err)
	if after.Title != "Changed title" || after.Body != before.Body || after.AuthorID != author || !after.IsMine ||
		!after.CreatedAt.Equal(before.CreatedAt) || after.UpdatedAt.Before(before.UpdatedAt.Add(time.Microsecond)) {
		t.Fatalf("title-only patch changed an omitted field or did not advance updated_at: before=%+v after=%+v", before, after)
	}

	requireOK(t, "author deletes post", posts.DeletePost(f.ctx, author, id))
	_, err = posts.GetPost(f.ctx, author, id)
	requireError(t, "get deleted post", err, domain.ErrPostNotFound)
	requireError(t, "patch deleted post", posts.UpdatePost(f.ctx, author, id, patch), domain.ErrPostNotFound)
	requireError(t, "repeat delete", posts.DeletePost(f.ctx, author, id), domain.ErrPostNotFound)
	if n := f.count(t, `SELECT count(*) FROM posts WHERE id = $1`, item.ID); n != 0 {
		t.Errorf("delete left %d physical rows for the post", n)
	}
}

func TestPostsConcurrentPatchesPreserveBothFieldsAndAdvanceUpdatedAt(t *testing.T) {
	f := newFixture(t)
	posts := service.NewPostService(postgres.NewPostRepository(f.pool), postgres.NewTxManager(f.pool))
	author := seedUser(t, f, "patch_author")
	requireOK(t, "create post", posts.CreatePost(f.ctx, author, "Original title", "Original body"))
	var id uuid.UUID
	var created, updated time.Time
	// Move the timestamp ahead of the wall clock to exercise the specified
	// monotonic floor rather than relying on elapsed time between writes.
	err := f.pool.QueryRow(f.ctx, `UPDATE posts SET updated_at = clock_timestamp() + interval '1 hour'
		RETURNING id, created_at, updated_at`).Scan(&id, &created, &updated)
	requireOK(t, "set timestamp baseline", err)
	title, body := "Changed title", "Changed body"
	for i, err := range together(
		func() error { return posts.UpdatePost(f.ctx, author, id.String(), domain.PostPatch{Title: &title}) },
		func() error { return posts.UpdatePost(f.ctx, author, id.String(), domain.PostPatch{Body: &body}) },
	) {
		if err != nil {
			t.Fatalf("concurrent patch %d: %v", i, err)
		}
	}
	got, err := posts.GetPost(f.ctx, author, id.String())
	requireOK(t, "read concurrently patched post", err)
	if got.Title != title || got.Body != body {
		t.Fatalf("concurrent disjoint patches lost a field: title=%q body=%q", got.Title, got.Body)
	}
	if !got.CreatedAt.Equal(created) || got.UpdatedAt.Before(updated.Add(2*time.Microsecond)) {
		t.Fatalf("timestamps after two patches: created_at=%v updated_at=%v (initial %v/%v)", got.CreatedAt, got.UpdatedAt, created, updated)
	}
}

func TestPostsCursorSurvivesDeletedBoundaryAndNewerInsert(t *testing.T) {
	f := newFixture(t)
	posts := service.NewPostService(postgres.NewPostRepository(f.pool), postgres.NewTxManager(f.pool))
	author := seedUser(t, f, "feed_author")
	// A non-round microsecond timestamp and ordered, fixed UUIDs make both
	// dimensions of the cursor observable across page boundaries.
	ts := time.Date(2026, 4, 5, 6, 7, 8, 123456000, time.UTC)
	a := uuid.MustParse("00000000-0000-4000-8000-000000000001")
	b := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	c := uuid.MustParse("00000000-0000-4000-8000-000000000003")
	older := uuid.MustParse("00000000-0000-4000-8000-000000000004")
	newer := uuid.MustParse("00000000-0000-4000-8000-000000000005")
	insert := func(id uuid.UUID, at time.Time) {
		f.exec(t, `INSERT INTO posts(id, author_id, title, body, created_at, updated_at)
			VALUES ($1, $2, 'feed title', 'feed body', $3, $3)`, id, author, at)
	}
	insert(b, ts)
	insert(older, ts.Add(-time.Microsecond))
	insert(a, ts)
	insert(c, ts)

	size := int32(2)
	first, cursor, err := posts.ListPosts(f.ctx, author, &size, "")
	requireOK(t, "list first page", err)
	requirePostIDs(t, first, c, b)
	if cursor == "" {
		t.Fatal("first page lost next cursor despite two more posts")
	}

	requireOK(t, "delete cursor row", posts.DeletePost(f.ctx, author, b.String()))
	insert(newer, ts.Add(time.Microsecond))
	newTitle := "edited after first page"
	requireOK(t, "edit a post below the cursor", posts.UpdatePost(f.ctx, author, a.String(), domain.PostPatch{Title: &newTitle}))
	second, end, err := posts.ListPosts(f.ctx, author, &size, cursor)
	requireOK(t, "resume using deleted cursor row", err)
	requirePostIDs(t, second, a, older)
	if end != "" || second[0].Title != newTitle || !second[0].CreatedAt.Equal(ts) {
		t.Fatalf("last page: next_cursor=%q, edited row=%+v", end, second[0])
	}
	fresh, _, err := posts.ListPosts(f.ctx, author, &size, "")
	requireOK(t, "reload first page", err)
	requirePostIDs(t, fresh, newer, c)
}

func TestPostsListRejectsInvalidPagination(t *testing.T) {
	f := newFixture(t)
	posts := service.NewPostService(postgres.NewPostRepository(f.pool), postgres.NewTxManager(f.pool))
	actor := seedUser(t, f, "page_reader")
	for _, tc := range []struct {
		name   string
		size   int32
		cursor string
	}{
		{"explicit_zero_size", 0, ""},
		{"negative_size", -1, ""},
		{"size_above_maximum", 101, ""},
		{"malformed_cursor", 1, "not a cursor"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := posts.ListPosts(f.ctx, actor, &tc.size, tc.cursor)
			requireError(t, "invalid page request", err, domain.ErrInvalidArgument)
		})
	}
}

func seedUser(t *testing.T, f *fixture, login string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	f.exec(t, `INSERT INTO users(id, login, password_hash) VALUES ($1, $2, 'unused by posts')`, id, login)
	return id
}

func requirePostIDs(t *testing.T, items []domain.PostSummary, want ...uuid.UUID) {
	t.Helper()
	got := make([]uuid.UUID, 0, len(items))
	for _, item := range items {
		got = append(got, item.ID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("feed order: got %v, want %v", got, want)
	}
}
