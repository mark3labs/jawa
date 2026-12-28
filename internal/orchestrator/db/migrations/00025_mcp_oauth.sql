-- +goose Up
CREATE TABLE oauth_clients (
 id TEXT PRIMARY KEY,
 resource TEXT NOT NULL,
 name TEXT NOT NULL,
 redirects TEXT NOT NULL
);
CREATE TABLE oauth_codes (
 code_hash TEXT PRIMARY KEY,
 client_id TEXT NOT NULL REFERENCES oauth_clients(id),
 redirect TEXT NOT NULL,
 challenge TEXT NOT NULL,
 expires_at INTEGER NOT NULL
);
CREATE INDEX oauth_codes_client ON oauth_codes(client_id);
CREATE INDEX oauth_codes_expiry ON oauth_codes(expires_at);

-- All generations of one grant share a revocable API key identity.
CREATE TABLE oauth_tokens (
 refresh_hash TEXT PRIMARY KEY,
 access_hash TEXT NOT NULL UNIQUE,
 key_id TEXT NOT NULL REFERENCES api_keys(id),
 client_id TEXT NOT NULL REFERENCES oauth_clients(id),
 access_expires_at INTEGER NOT NULL,
 refresh_expires_at INTEGER NOT NULL,
 used_at INTEGER NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX oauth_current_refresh ON oauth_tokens(key_id) WHERE used_at=0;
CREATE INDEX oauth_tokens_client ON oauth_tokens(client_id);
CREATE INDEX oauth_tokens_expiry ON oauth_tokens(refresh_expires_at);
-- +goose Down
DROP TABLE oauth_tokens;
DROP TABLE oauth_codes;
DROP TABLE oauth_clients;
