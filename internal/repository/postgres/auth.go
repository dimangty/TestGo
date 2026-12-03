package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"myposts/internal/domain"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type AuthRepository struct{ pool *pgxpool.Pool }

func NewAuthRepository(pool *pgxpool.Pool) *AuthRepository { return &AuthRepository{pool: pool} }

func (r *AuthRepository) CreateUser(ctx context.Context, login, hash string) (uuid.UUID, error) {
	var id uuid.UUID
	err := getExecutor(ctx, r.pool).QueryRow(ctx, `INSERT INTO users (login,password_hash) VALUES ($1,$2) RETURNING id`, login, hash).Scan(&id)
	if err != nil {
		var e *pgconn.PgError
		if errors.As(err, &e) && e.Code == "23505" && e.ConstraintName == "users_login_key" {
			return uuid.Nil, domain.ErrLoginAlreadyExists
		}
		return uuid.Nil, dbError(ctx, "insert user", err)
	}
	return id, nil
}

func (r *AuthRepository) FindUser(ctx context.Context, login string) (domain.User, error) {
	var u domain.User
	err := getExecutor(ctx, r.pool).QueryRow(ctx, `SELECT id,login,password_hash,created_at FROM users WHERE login=$1`, login).Scan(&u.ID, &u.Login, &u.PasswordHash, &u.CreatedAt)
	return u, authQueryError(ctx, "find user", err, domain.ErrUserNotFound)
}

func (r *AuthRepository) LockUser(ctx context.Context, user uuid.UUID) error {
	var id uuid.UUID
	err := getExecutor(ctx, r.pool).QueryRow(ctx, `SELECT id FROM users WHERE id=$1 FOR NO KEY UPDATE`, user).Scan(&id)
	return authQueryError(ctx, "lock user", err, domain.ErrUserNotFound)
}

func (r *AuthRepository) DeleteDeviceRefresh(ctx context.Context, user, device uuid.UUID) error {
	return r.exec(ctx, "delete device refresh history", `DELETE FROM refresh_tokens WHERE user_id=$1 AND user_identify_string=$2`, user, device.String())
}

func (r *AuthRepository) DeleteLoginRefresh(ctx context.Context, user, device, login uuid.UUID) error {
	return r.exec(ctx, "delete login refresh history", `DELETE FROM refresh_tokens WHERE user_id=$1 AND user_identify_string=$2 AND login_id=$3`, user, device.String(), login)
}

func (r *AuthRepository) InsertRefresh(ctx context.Context, t domain.RefreshToken) error {
	return r.exec(ctx, "insert refresh", `INSERT INTO refresh_tokens (user_id,user_identify_string,login_id,token_value,expires_at) VALUES ($1,$2,$3,$4,$5)`,
		t.UserID, t.UserIdentifyString.String(), t.LoginID, t.Value, t.ExpiresAt)
}

func (r *AuthRepository) FindRefreshUser(ctx context.Context, value string, device uuid.UUID) (uuid.UUID, error) {
	var id uuid.UUID
	err := getExecutor(ctx, r.pool).QueryRow(ctx, `SELECT user_id FROM refresh_tokens WHERE token_value=$1 AND user_identify_string=$2`, value, device.String()).Scan(&id)
	return id, authQueryError(ctx, "look up refresh owner", err, domain.ErrRefreshNotFound)
}

func (r *AuthRepository) LockRefresh(ctx context.Context, value string, user, device uuid.UUID) (domain.RefreshToken, error) {
	const query = `SELECT id,login_id,expires_at,used_at FROM refresh_tokens
WHERE token_value=$1 AND user_id=$2 AND user_identify_string=$3 FOR UPDATE`
	t := domain.RefreshToken{UserID: user, UserIdentifyString: device, Value: value}
	err := getExecutor(ctx, r.pool).QueryRow(ctx, query, value, user, device.String()).Scan(&t.ID, &t.LoginID, &t.ExpiresAt, &t.UsedAt)
	return t, authQueryError(ctx, "lock refresh", err, domain.ErrRefreshNotFound)
}

func (r *AuthRepository) UseRefresh(ctx context.Context, id uuid.UUID, now time.Time) error {
	tag, err := getExecutor(ctx, r.pool).Exec(ctx, `UPDATE refresh_tokens SET used_at=$2 WHERE id=$1 AND used_at IS NULL`, id, now)
	if err != nil {
		return dbError(ctx, "consume refresh", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("consume refresh: expected one active row")
	}
	return nil
}

func (r *AuthRepository) CurrentRefresh(ctx context.Context, user, device, login uuid.UUID, now time.Time) (string, error) {
	const query = `SELECT token_value FROM refresh_tokens WHERE user_id=$1 AND user_identify_string=$2 AND login_id=$3
AND used_at IS NULL AND expires_at > $4 FOR UPDATE`
	var value string
	err := getExecutor(ctx, r.pool).QueryRow(ctx, query, user, device.String(), login, now).Scan(&value)
	return value, authQueryError(ctx, "find current refresh", err, domain.ErrRefreshNotFound)
}

func (r *AuthRepository) Clock(ctx context.Context) (time.Time, error) {
	var now time.Time
	err := getExecutor(ctx, r.pool).QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return now.UTC(), authQueryError(ctx, "read database time", err, nil)
}

// DeleteExpiredRefresh handles one batch without taking any user locks.
func (r *AuthRepository) DeleteExpiredRefresh(ctx context.Context, limit int) (int64, error) {
	const query = `WITH expired AS (
    SELECT id FROM refresh_tokens WHERE expires_at <= statement_timestamp()
    ORDER BY expires_at LIMIT $1 FOR UPDATE SKIP LOCKED
)
DELETE FROM refresh_tokens AS rt USING expired WHERE rt.id=expired.id`
	tag, err := r.pool.Exec(ctx, query, limit)
	if err != nil {
		return 0, dbError(ctx, "clean expired refresh rows", err)
	}
	return tag.RowsAffected(), nil
}

func (r *AuthRepository) exec(ctx context.Context, op, query string, args ...any) error {
	if _, err := getExecutor(ctx, r.pool).Exec(ctx, query, args...); err != nil {
		return dbError(ctx, op, err)
	}
	return nil
}

func authQueryError(ctx context.Context, op string, err, missing error) error {
	if err == nil {
		return nil
	}
	if missing != nil && errors.Is(err, pgx.ErrNoRows) {
		return missing
	}
	return dbError(ctx, op, err)
}
