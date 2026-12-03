package domain

import (
	"time"

	"github.com/google/uuid"
)

type User struct {
	ID                  uuid.UUID
	Login, PasswordHash string
	CreatedAt           time.Time
}

type RefreshToken struct {
	ID, UserID, LoginID, UserIdentifyString uuid.UUID
	Value                                   string
	ExpiresAt                               time.Time
	UsedAt                                  *time.Time
}

type TokenPair struct {
	AccessToken, RefreshToken string
}

type Principal struct {
	UserID, UserIdentifyString, LoginID, AccessTokenID uuid.UUID
	AccessExpiresAt                                    time.Time
}

type PostSummary struct {
	ID, AuthorID         uuid.UUID
	AuthorLogin, Title   string
	CreatedAt, UpdatedAt time.Time
	IsMine               bool
}

type Post struct {
	PostSummary
	Body string
}

type PostPatch struct{ Title, Body *string }

type Cursor struct {
	CreatedAt time.Time
	ID        uuid.UUID
}

const Issuer = "myposts"

func ParseUUID(s string, v4 bool) (uuid.UUID, bool) {
	id, err := uuid.Parse(s)
	return id, err == nil && id != uuid.Nil && id.String() == s && (!v4 || id.Version() == 4 && id.Variant() == uuid.RFC4122)
}
