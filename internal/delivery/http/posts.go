package http

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"myposts/internal/domain"
)

type postService interface {
	ListPosts(context.Context, uuid.UUID, *int32, string) ([]domain.PostSummary, string, error)
	GetPost(context.Context, uuid.UUID, string) (domain.Post, error)
	CreatePost(context.Context, uuid.UUID, string, string) error
	UpdatePost(context.Context, uuid.UUID, string, domain.PostPatch) error
	DeletePost(context.Context, uuid.UUID, string) error
}

type postSummary struct {
	ID          string    `json:"id"`
	AuthorID    string    `json:"author_id"`
	AuthorLogin string    `json:"author_login"`
	Title       string    `json:"title"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	IsMine      bool      `json:"is_mine"`
}

func asSummary(p domain.PostSummary) postSummary {
	return postSummary{ID: p.ID.String(), AuthorID: p.AuthorID.String(), AuthorLogin: p.AuthorLogin, Title: p.Title,
		CreatedAt: p.CreatedAt.UTC(), UpdatedAt: p.UpdatedAt.UTC(), IsMine: p.IsMine}
}

type listResponse struct {
	Items      []postSummary `json:"items"`
	NextCursor string        `json:"next_cursor"`
}

func (s *api) listPosts(r *http.Request) (action, error) {
	q := r.URL.Query()
	sizes := append(q["page_size"], q["pageSize"]...)
	cursors := append(q["next_cursor"], q["nextCursor"]...)
	if len(sizes) > 1 || len(cursors) > 1 {
		return nil, domain.ErrInvalidArgument
	}
	var size *int32
	if len(sizes) == 1 {
		n, err := strconv.ParseInt(sizes[0], 10, 32)
		if err != nil {
			return nil, domain.ErrInvalidArgument
		}
		value := int32(n)
		size = &value
	}
	cursor := ""
	if len(cursors) == 1 {
		cursor = cursors[0]
	}
	return func(ctx context.Context, p domain.Principal) (any, error) {
		items, next, err := s.posts.ListPosts(ctx, p.UserID, size, cursor)
		if err != nil {
			return nil, err
		}
		resp := listResponse{Items: make([]postSummary, 0, len(items)), NextCursor: next}
		for _, item := range items {
			resp.Items = append(resp.Items, asSummary(item))
		}
		return resp, nil
	}, nil
}

type postDetail struct {
	postSummary
	Body string `json:"body"`
}

type postResponse struct {
	Post postDetail `json:"post"`
}

func (s *api) getPost(r *http.Request) (action, error) {
	id := r.PathValue("post_id")
	return func(ctx context.Context, p domain.Principal) (any, error) {
		post, err := s.posts.GetPost(ctx, p.UserID, id)
		if err != nil {
			return nil, err
		}
		return postResponse{Post: postDetail{postSummary: asSummary(post.PostSummary), Body: post.Body}}, nil
	}, nil
}

func (s *api) createPost(r *http.Request) (action, error) {
	input, err := decodeFields(r, "title", "body")
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, p domain.Principal) (any, error) {
		return struct{}{}, s.posts.CreatePost(ctx, p.UserID, field(input["title"]), field(input["body"]))
	}, nil
}

func (s *api) updatePost(r *http.Request) (action, error) {
	input, err := decodeFields(r, "title", "body")
	if err != nil {
		return nil, err
	}
	patch := domain.PostPatch{Title: input["title"], Body: input["body"]}
	id := r.PathValue("post_id")
	return func(ctx context.Context, p domain.Principal) (any, error) {
		return struct{}{}, s.posts.UpdatePost(ctx, p.UserID, id, patch)
	}, nil
}

func (s *api) deletePost(r *http.Request) (action, error) {
	id := r.PathValue("post_id")
	return func(ctx context.Context, p domain.Principal) (any, error) {
		return struct{}{}, s.posts.DeletePost(ctx, p.UserID, id)
	}, nil
}
