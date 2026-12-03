package handlers

import (
	"context"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	"myposts/internal/domain"
	"myposts/pkg/myposts/posts"
)

type postService interface {
	ListPosts(context.Context, uuid.UUID, *int32, string) ([]domain.PostSummary, string, error)
	GetPost(context.Context, uuid.UUID, string) (domain.Post, error)
	CreatePost(context.Context, uuid.UUID, string, string) error
	UpdatePost(context.Context, uuid.UUID, string, domain.PostPatch) error
	DeletePost(context.Context, uuid.UUID, string) error
}

type PostHandler struct {
	posts.UnimplementedPostsServiceServer
	svc postService
}

var _ posts.PostsServiceServer = (*PostHandler)(nil)

func NewPostHandler(svc postService) *PostHandler {
	return &PostHandler{svc: svc}
}

func (h *PostHandler) ListPosts(ctx context.Context, req *posts.ListPostsRequest) (*posts.ListPostsResponse, error) {
	principal, ok := domain.GetPrincipal(ctx)
	if !ok {
		return nil, serviceError(domain.ErrUnauthenticated)
	}
	var pageSize *int32
	if req != nil {
		pageSize = req.PageSize
	}
	items, cursor, err := h.svc.ListPosts(ctx, principal.UserID, pageSize, req.GetNextCursor())
	if err != nil {
		return nil, serviceError(err)
	}
	result := make([]*posts.PostSummary, 0, len(items))
	for _, item := range items {
		result = append(result, summaryToProto(item))
	}
	return &posts.ListPostsResponse{Items: result, NextCursor: cursor}, nil
}

func (h *PostHandler) GetPost(ctx context.Context, req *posts.GetPostRequest) (*posts.GetPostResponse, error) {
	principal, ok := domain.GetPrincipal(ctx)
	if !ok {
		return nil, serviceError(domain.ErrUnauthenticated)
	}
	post, err := h.svc.GetPost(ctx, principal.UserID, req.GetPostId())
	if err != nil {
		return nil, serviceError(err)
	}
	return &posts.GetPostResponse{Post: postToProto(post)}, nil
}

func (h *PostHandler) CreatePost(ctx context.Context, req *posts.CreatePostRequest) (*posts.CreatePostResponse, error) {
	principal, ok := domain.GetPrincipal(ctx)
	if !ok {
		return nil, serviceError(domain.ErrUnauthenticated)
	}
	if err := h.svc.CreatePost(ctx, principal.UserID, req.GetTitle(), req.GetBody()); err != nil {
		return nil, serviceError(err)
	}
	return &posts.CreatePostResponse{}, nil
}

func (h *PostHandler) UpdatePost(ctx context.Context, req *posts.UpdatePostRequest) (*posts.UpdatePostResponse, error) {
	principal, ok := domain.GetPrincipal(ctx)
	if !ok {
		return nil, serviceError(domain.ErrUnauthenticated)
	}
	patch := domain.PostPatch{}
	if fields := req.GetPatch(); fields != nil {
		patch.Title, patch.Body = fields.Title, fields.Body
	}
	if err := h.svc.UpdatePost(ctx, principal.UserID, req.GetPostId(), patch); err != nil {
		return nil, serviceError(err)
	}
	return &posts.UpdatePostResponse{}, nil
}

func (h *PostHandler) DeletePost(ctx context.Context, req *posts.DeletePostRequest) (*posts.DeletePostResponse, error) {
	principal, ok := domain.GetPrincipal(ctx)
	if !ok {
		return nil, serviceError(domain.ErrUnauthenticated)
	}
	if err := h.svc.DeletePost(ctx, principal.UserID, req.GetPostId()); err != nil {
		return nil, serviceError(err)
	}
	return &posts.DeletePostResponse{}, nil
}

func summaryToProto(post domain.PostSummary) *posts.PostSummary {
	return &posts.PostSummary{
		Id:          post.ID.String(),
		AuthorId:    post.AuthorID.String(),
		AuthorLogin: post.AuthorLogin,
		Title:       post.Title,
		CreatedAt:   timestamppb.New(post.CreatedAt),
		UpdatedAt:   timestamppb.New(post.UpdatedAt),
		IsMine:      post.IsMine,
	}
}

func postToProto(post domain.Post) *posts.Post {
	return &posts.Post{
		Id:          post.ID.String(),
		AuthorId:    post.AuthorID.String(),
		AuthorLogin: post.AuthorLogin,
		Title:       post.Title,
		CreatedAt:   timestamppb.New(post.CreatedAt),
		UpdatedAt:   timestamppb.New(post.UpdatedAt),
		IsMine:      post.IsMine,
		Body:        post.Body,
	}
}
