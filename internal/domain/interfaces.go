package domain

import (
	"context"
	"time"

	"github.com/google/uuid"
)

type TransactionManager interface {
	WithinTransaction(context.Context, func(context.Context) error) error
}

type AccessTokenStopList interface {
	Contains(context.Context, uuid.UUID) (bool, error)
	Revoke(context.Context, uuid.UUID, time.Time) error
}
