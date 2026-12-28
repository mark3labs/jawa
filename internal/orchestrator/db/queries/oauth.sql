-- name: InsertOAuthClient :exec
INSERT INTO oauth_clients(id,resource,name,redirects) VALUES(?,?,?,?);

-- name: GetOAuthClient :one
SELECT name,redirects FROM oauth_clients WHERE resource=? AND id=?;

-- name: PruneOAuthClients :exec
DELETE FROM oauth_clients WHERE id IN (
 SELECT c.id FROM oauth_clients c
 WHERE NOT EXISTS (SELECT 1 FROM oauth_tokens t WHERE t.client_id=c.id)
 AND NOT EXISTS (SELECT 1 FROM oauth_codes a WHERE a.client_id=c.id)
 ORDER BY c.rowid DESC LIMIT -1 OFFSET 1024
);

-- name: InsertOAuthCode :exec
INSERT INTO oauth_codes(code_hash,client_id,redirect,challenge,expires_at) VALUES(?,?,?,?,?);

-- name: PruneOAuthCodes :exec
DELETE FROM oauth_codes WHERE oauth_codes.expires_at<=? OR oauth_codes.code_hash IN (
 SELECT code_hash FROM oauth_codes ORDER BY rowid DESC LIMIT -1 OFFSET 1024
);

-- name: ConsumeOAuthCode :execrows
DELETE FROM oauth_codes WHERE code_hash=? AND client_id=? AND redirect=? AND challenge=? AND expires_at>sqlc.arg(now);

-- name: InsertOAuthTokens :exec
INSERT INTO oauth_tokens(refresh_hash,access_hash,key_id,client_id,access_expires_at,refresh_expires_at)
VALUES(?,?,?,?,?,?);

-- name: PruneOAuthTokens :exec
DELETE FROM oauth_tokens WHERE refresh_expires_at<=?;

-- name: GetOAuthRefresh :one
SELECT t.key_id,t.used_at FROM oauth_tokens t
JOIN oauth_clients c ON c.id=t.client_id JOIN api_keys k ON k.id=t.key_id
WHERE t.refresh_hash=? AND t.client_id=? AND c.resource=? AND t.refresh_expires_at>sqlc.arg(now) AND k.revoked_at=0;

-- name: UseOAuthRefresh :exec
UPDATE oauth_tokens SET used_at=? WHERE refresh_hash=?;

-- name: GetOAuthAccess :one
SELECT k.id,k.name,k.prefix FROM oauth_tokens t
JOIN oauth_clients c ON c.id=t.client_id JOIN api_keys k ON k.id=t.key_id
WHERE t.access_hash=? AND c.resource=? AND t.access_expires_at>sqlc.arg(now) AND k.revoked_at=0;
