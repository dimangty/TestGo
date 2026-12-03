package postgres

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"myposts/internal/domain"
)

type PostRepository struct {
	pool *pgxpool.Pool
}

func NewPostRepository(pool *pgxpool.Pool) *PostRepository {
	return &PostRepository{pool: pool}
}

func (r *PostRepository) ListPosts(ctx context.Context, after *domain.Cursor, limit int) ([]domain.PostSummary, error) {
	const op = "list posts"
	const selectSummary = `
SELECT p.id, p.author_id, u.login, p.title, p.created_at, p.updated_at
FROM posts p
JOIN users u ON u.id = p.author_id`
	const firstPage = selectSummary + `
ORDER BY p.created_at DESC, p.id DESC
LIMIT $1`
	const nextPage = selectSummary + `
WHERE (p.created_at, p.id) < ($1::timestamptz, $2::uuid)
ORDER BY p.created_at DESC, p.id DESC
LIMIT $3`

	executor := getExecutor(ctx, r.pool)
	var rows pgx.Rows
	var err error
	if after == nil {
		rows, err = executor.Query(ctx, firstPage, limit)
	} else {
		rows, err = executor.Query(ctx, nextPage, after.CreatedAt, after.ID, limit)
	}
	if err != nil {
		return nil, dbError(ctx, op, err)
	}
	defer rows.Close()

	items := make([]domain.PostSummary, 0, limit)
	for rows.Next() {
		var item domain.PostSummary
		if err := rows.Scan(&item.ID, &item.AuthorID, &item.AuthorLogin, &item.Title, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, dbError(ctx, op, err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, dbError(ctx, op, err)
	}
	return items, nil
}

func (r *PostRepository) GetPost(ctx context.Context, id uuid.UUID) (domain.Post, error) {
	const query = `
SELECT p.id, p.author_id, u.login, p.title, p.created_at, p.updated_at, p.body
FROM posts p
JOIN users u ON u.id = p.author_id
WHERE p.id = $1`
	var post domain.Post
	err := getExecutor(ctx, r.pool).QueryRow(ctx, query, id).Scan(
		&post.ID, &post.AuthorID, &post.AuthorLogin, &post.Title, &post.CreatedAt, &post.UpdatedAt, &post.Body,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Post{}, domain.ErrPostNotFound
	}
	if err != nil {
		return domain.Post{}, dbError(ctx, "get post", err)
	}
	return post, nil
}

func (r *PostRepository) CreatePost(ctx context.Context, author uuid.UUID, title, body string) error {
	const query = `INSERT INTO posts (author_id, title, body) VALUES ($1, $2, $3)`
	if _, err := getExecutor(ctx, r.pool).Exec(ctx, query, author, title, body); err != nil {
		return dbError(ctx, "create post", err)
	}
	return nil
}

func (r *PostRepository) LockPostAuthor(ctx context.Context, id uuid.UUID) (uuid.UUID, error) {
	const query = `SELECT author_id FROM posts WHERE id = $1 FOR UPDATE`
	var author uuid.UUID
	err := getExecutor(ctx, r.pool).QueryRow(ctx, query, id).Scan(&author)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, domain.ErrPostNotFound
	}
	if err != nil {
		return uuid.Nil, dbError(ctx, "lock post author", err)
	}
	return author, nil
}

func (r *PostRepository) UpdatePost(ctx context.Context, id, actor uuid.UUID, patch domain.PostPatch) error {
	const op = "update post"
	const query = `
UPDATE posts
SET title = COALESCE($3::text, title),
    body = COALESCE($4::text, body),
    updated_at = GREATEST(clock_timestamp(), updated_at + INTERVAL '1 microsecond')
WHERE id = $1 AND author_id = $2`
	tag, err := getExecutor(ctx, r.pool).Exec(ctx, query, id, actor, patch.Title, patch.Body)
	if err != nil {
		return dbError(ctx, op, err)
	}
	return checkPostMutation(ctx, op, tag.RowsAffected())
}

func (r *PostRepository) DeletePost(ctx context.Context, id, actor uuid.UUID) error {
	const op = "delete post"
	const query = `DELETE FROM posts WHERE id = $1 AND author_id = $2`
	tag, err := getExecutor(ctx, r.pool).Exec(ctx, query, id, actor)
	if err != nil {
		return dbError(ctx, op, err)
	}
	return checkPostMutation(ctx, op, tag.RowsAffected())
}

func checkPostMutation(ctx context.Context, op string, affected int64) error {
	switch affected {
	case 0:
		return domain.ErrPostNotFound
	case 1:
		return nil
	default:
		return dbError(ctx, op, fmt.Errorf("expected one affected row, got %d", affected))
	}
}
