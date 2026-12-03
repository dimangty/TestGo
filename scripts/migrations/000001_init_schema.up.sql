CREATE TABLE users (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    login VARCHAR(32) NOT NULL CONSTRAINT users_login_key UNIQUE CHECK (login ~ '^[a-z0-9_-]{3,32}$'),
    password_hash TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE refresh_tokens (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    login_id UUID NOT NULL,
    token_value VARCHAR(255) NOT NULL UNIQUE,
    expires_at TIMESTAMPTZ NOT NULL,
    used_at TIMESTAMPTZ,
    user_identify_string VARCHAR(255) NOT NULL
);

CREATE UNIQUE INDEX idx_refresh_tokens_active
    ON refresh_tokens (user_id, user_identify_string) WHERE used_at IS NULL;
CREATE INDEX idx_refresh_tokens_user_device
    ON refresh_tokens (user_id, user_identify_string);
CREATE INDEX idx_refresh_tokens_expiration ON refresh_tokens (expires_at);

CREATE TABLE posts (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    author_id UUID NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    title VARCHAR(200) NOT NULL CHECK (char_length(title) > 0),
    body TEXT NOT NULL CHECK (char_length(body) BETWEEN 1 AND 50000),
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_posts_feed ON posts (created_at DESC, id DESC);
CREATE INDEX idx_posts_author ON posts (author_id);
