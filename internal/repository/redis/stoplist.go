package redis

import (
	"context"
	"fmt"
	"time"

	"myposts/internal/domain"

	"github.com/google/uuid"
	redis "github.com/redis/go-redis/v9"
)

const Timeout = 500 * time.Millisecond

type StopList struct {
	client *redis.Client
	now    func() time.Time
}

func NewStopList(client *redis.Client, now func() time.Time) *StopList {
	return &StopList{client: client, now: now}
}

func key(id uuid.UUID) string { return "stoplist:token:" + domain.Issuer + ":" + id.String() }

func (s *StopList) Contains(ctx context.Context, id uuid.UUID) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	n, err := s.client.Exists(ctx, key(id)).Result()
	if err != nil {
		return false, fmt.Errorf("read stop-list: %w", domain.ErrUnavailable)
	}
	return n != 0, nil
}

func (s *StopList) Revoke(ctx context.Context, id uuid.UUID, expires time.Time) error {
	if !expires.After(s.now()) {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	if err := s.client.Do(ctx, "SET", key(id), "1", "EXAT", expires.Unix()).Err(); err != nil {
		return fmt.Errorf("write stop-list: %w", domain.ErrUnavailable)
	}
	return nil
}
