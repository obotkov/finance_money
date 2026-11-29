-- Личные ключи доступа для ИИ-ассистентов (MCP, mcp.go). Хранится только SHA-256
-- ключа: сам ключ показывается один раз при создании. В бекапы не попадают.
CREATE TABLE api_tokens (
    id           BIGSERIAL PRIMARY KEY,
    user_id      BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    token_hash   BYTEA NOT NULL UNIQUE,
    name         TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ
);

CREATE INDEX api_tokens_user_idx ON api_tokens (user_id);
