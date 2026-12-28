package orchestrator

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"jawa/internal/orchestrator/db/sqlc"
)

func oauthLookupError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return errAPIKeyInvalid
	}
	return err
}

func (s *Store) registerOAuthClient(ctx context.Context, resource, name string, redirects []string) (string, error) {
	if resource == "" || len(redirects) == 0 || strings.ContainsRune(name, 0) {
		return "", errAPIKeyInvalid
	}
	data, err := json.Marshal(redirects)
	if err != nil {
		return "", err
	}
	tx, err := s.writeTx()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	q := sqlc.New(tx)
	now := time.Now().Unix()
	if err = q.PruneOAuthTokens(ctx, now); err != nil {
		return "", err
	}
	if err = q.PruneOAuthCodes(ctx, now); err != nil {
		return "", err
	}
	id := newOperationID()
	if err = q.InsertOAuthClient(ctx, sqlc.InsertOAuthClientParams{ID: id, Resource: resource, Name: name, Redirects: string(data)}); err != nil {
		return "", err
	}
	if err = q.PruneOAuthClients(ctx); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return id, nil
}

func (s *Store) oauthClient(ctx context.Context, resource, id string) (string, []string, error) {
	return lookupOAuthClient(ctx, sqlc.New(s.db), resource, id)
}

func lookupOAuthClient(ctx context.Context, q *sqlc.Queries, resource, id string) (string, []string, error) {
	row, err := q.GetOAuthClient(ctx, sqlc.GetOAuthClientParams{Resource: resource, ID: id})
	if err != nil {
		return "", nil, oauthLookupError(err)
	}
	var redirects []string
	if err = json.Unmarshal([]byte(row.Redirects), &redirects); err != nil {
		return "", nil, err
	}
	return row.Name, redirects, nil
}

func (s *Store) issueOAuthCode(ctx context.Context, resource, clientID, redirect, challenge string) (string, error) {
	tx, err := s.writeTx()
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	q := sqlc.New(tx)
	_, redirects, err := lookupOAuthClient(ctx, q, resource, clientID)
	if err != nil {
		return "", err
	}
	if challenge == "" || redirect == "" || !slices.Contains(redirects, redirect) {
		return "", errAPIKeyInvalid
	}
	code := newID()
	now := time.Now()
	err = q.InsertOAuthCode(ctx, sqlc.InsertOAuthCodeParams{CodeHash: tokenHash(code), ClientID: clientID, Redirect: redirect, Challenge: challenge, ExpiresAt: now.Add(2 * time.Minute).Unix()})
	if err != nil {
		return "", err
	}
	if err = q.PruneOAuthCodes(ctx, now.Unix()); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return code, nil
}

func redeemOAuthCode(ctx context.Context, q *sqlc.Queries, resource string, grant sqlc.ConsumeOAuthCodeParams) (string, error) {
	client, err := q.GetOAuthClient(ctx, sqlc.GetOAuthClientParams{Resource: resource, ID: grant.ClientID})
	if err != nil {
		return "", oauthLookupError(err)
	}
	n, err := q.ConsumeOAuthCode(ctx, grant)
	if err != nil {
		return "", err
	}
	if n != 1 {
		return "", errAPIKeyInvalid
	}
	id := newOperationID()
	label := []rune(strings.TrimSpace(client.Name))
	name := "OAuth " + string(label[:min(49, len(label))]) + " " + id[:8]
	// The operator is an audit/revocation anchor, not a usable personal key.
	err = q.InsertAPIKey(ctx, sqlc.InsertAPIKeyParams{ID: id, Name: name, Prefix: "OAuth", TokenHash: "oauth:" + id, CreatedAt: grant.Now})
	return id, err
}

func (s *Store) exchangeOAuth(ctx context.Context, resource, clientID, code, redirect, challenge, refresh string) (string, string, error) {
	if (code == "") == (refresh == "") {
		return "", "", errAPIKeyInvalid
	}
	tx, err := s.writeTx()
	if err != nil {
		return "", "", err
	}
	defer func() { _ = tx.Rollback() }()
	q := sqlc.New(tx)
	now := time.Now()
	var keyID string
	if code != "" {
		keyID, err = redeemOAuthCode(ctx, q, resource, sqlc.ConsumeOAuthCodeParams{CodeHash: tokenHash(code), ClientID: clientID, Redirect: redirect, Challenge: challenge, Now: now.Unix()})
		if err != nil {
			return "", "", err
		}
	} else {
		hash := tokenHash(refresh)
		row, err := q.GetOAuthRefresh(ctx, sqlc.GetOAuthRefreshParams{RefreshHash: hash, ClientID: clientID, Resource: resource, Now: now.Unix()})
		if err != nil {
			return "", "", oauthLookupError(err)
		}
		keyID = row.KeyID
		if row.UsedAt != 0 {
			// A replay must commit family revocation even though the exchange fails.
			if _, err = q.RevokeAPIKey(ctx, sqlc.RevokeAPIKeyParams{ID: keyID, Now: now.Unix()}); err != nil {
				return "", "", err
			}
			if err = tx.Commit(); err != nil {
				return "", "", err
			}
			return "", "", errAPIKeyInvalid
		}
		if err = q.UseOAuthRefresh(ctx, sqlc.UseOAuthRefreshParams{RefreshHash: hash, UsedAt: now.Unix()}); err != nil {
			return "", "", err
		}
	}
	access, next := newID(), newID()
	err = q.InsertOAuthTokens(ctx, sqlc.InsertOAuthTokensParams{AccessHash: tokenHash(access), RefreshHash: tokenHash(next), KeyID: keyID, ClientID: clientID, AccessExpiresAt: now.Add(time.Hour).Unix(), RefreshExpiresAt: now.Add(30 * 24 * time.Hour).Unix()})
	if err != nil {
		return "", "", err
	}
	if err = q.PruneOAuthTokens(ctx, now.Unix()); err != nil {
		return "", "", err
	}
	if err = tx.Commit(); err != nil {
		return "", "", err
	}
	return access, next, nil
}

func (s *Store) authenticateOAuth(ctx context.Context, resource, token string) (APIKey, error) {
	q := sqlc.New(s.db)
	now := time.Now()
	row, err := q.GetOAuthAccess(ctx, sqlc.GetOAuthAccessParams{Resource: resource, AccessHash: tokenHash(token), Now: now.Unix()})
	if err != nil {
		return APIKey{}, oauthLookupError(err)
	}
	_ = q.TouchAPIKey(ctx, sqlc.TouchAPIKeyParams{ID: row.ID, Now: now.Unix(), Before: now.Add(-time.Minute).Unix()})
	return APIKey{ID: row.ID, Name: row.Name, Prefix: row.Prefix}, nil
}
