package service

import (
	"context"

	"github.com/google/uuid"
	"myposts/internal/domain"
)

const (
	defaultPostPageSize = 20
	maxPostPageSize     = 100
	maxPostTitleLength  = 200
	maxPostBodyLength   = 50_000
)

type postRepository interface {
	ListPosts(ctx context.Context, after *domain.Cursor, limit int) ([]domain.PostSummary, error)
	GetPost(ctx context.Context, id uuid.UUID) (domain.Post, error)
	CreatePost(ctx context.Context, author uuid.UUID, title, body string) error
	LockPostAuthor(ctx context.Context, id uuid.UUID) (uuid.UUID, error)
	UpdatePost(ctx context.Context, id, actor uuid.UUID, patch domain.PostPatch) error
	DeletePost(ctx context.Context, id, actor uuid.UUID) error
}

type PostService struct {
	repo postRepository
	tx   domain.TransactionManager
}

func NewPostService(repo postRepository, tx domain.TransactionManager) *PostService {
	return &PostService{repo: repo, tx: tx}
}

func (s *PostService) ListPosts(ctx context.Context, actor uuid.UUID, pageSize *int32, nextCursor string) ([]domain.PostSummary, string, error) {
	size := defaultPostPageSize
	if pageSize != nil {
		size = int(*pageSize)
		if size < 1 || size > maxPostPageSize {
			return nil, "", domain.ErrInvalidArgument
		}
	}
	var after *domain.Cursor
	if nextCursor != "" {
		cursor, err := decodeCursor(nextCursor)
		if err != nil {
			return nil, "", err
		}
		after = &cursor
	}
	items, err := s.repo.ListPosts(ctx, after, size+1)
	if err != nil {
		return nil, "", err
	}
	var next string
	if len(items) > size {
		items = items[:size:size]
		last := items[size-1]
		next = encodeCursor(domain.Cursor{CreatedAt: last.CreatedAt, ID: last.ID})
	}
	for i := range items {
		items[i].IsMine = items[i].AuthorID == actor
	}
	return items, next, nil
}

func (s *PostService) GetPost(ctx context.Context, actor uuid.UUID, postID string) (domain.Post, error) {
	id, err := parsePostID(postID)
	if err != nil {
		return domain.Post{}, err
	}
	post, err := s.repo.GetPost(ctx, id)
	if err != nil {
		return domain.Post{}, err
	}
	post.IsMine = post.AuthorID == actor
	return post, nil
}

func (s *PostService) CreatePost(ctx context.Context, actor uuid.UUID, title, body string) error {
	title, err := normalizePostText(title, maxPostTitleLength)
	if err != nil {
		return err
	}
	body, err = normalizePostText(body, maxPostBodyLength)
	if err != nil {
		return err
	}
	return s.repo.CreatePost(ctx, actor, title, body)
}

func (s *PostService) UpdatePost(ctx context.Context, actor uuid.UUID, postID string, patch domain.PostPatch) error {
	id, err := parsePostID(postID)
	if err != nil {
		return err
	}
	if patch.Title == nil && patch.Body == nil {
		return domain.ErrInvalidArgument
	}
	if patch.Title != nil {
		title, err := normalizePostText(*patch.Title, maxPostTitleLength)
		if err != nil {
			return err
		}
		patch.Title = &title
	}
	if patch.Body != nil {
		body, err := normalizePostText(*patch.Body, maxPostBodyLength)
		if err != nil {
			return err
		}
		patch.Body = &body
	}
	return s.withOwnedPost(ctx, id, actor, func(txCtx context.Context) error {
		return s.repo.UpdatePost(txCtx, id, actor, patch)
	})
}

func (s *PostService) DeletePost(ctx context.Context, actor uuid.UUID, postID string) error {
	id, err := parsePostID(postID)
	if err != nil {
		return err
	}
	return s.withOwnedPost(ctx, id, actor, func(txCtx context.Context) error {
		return s.repo.DeletePost(txCtx, id, actor)
	})
}

func (s *PostService) withOwnedPost(ctx context.Context, id, actor uuid.UUID, write func(context.Context) error) error {
	return s.tx.WithinTransaction(ctx, func(txCtx context.Context) error {
		author, err := s.repo.LockPostAuthor(txCtx, id)
		if err != nil {
			return err
		}
		if author != actor {
			return domain.ErrPostForbidden
		}
		return write(txCtx)
	})
}

func parsePostID(postID string) (uuid.UUID, error) {
	id, ok := domain.ParseUUID(postID, false)
	if !ok || id == uuid.Nil {
		return uuid.Nil, domain.ErrInvalidArgument
	}
	return id, nil
}
