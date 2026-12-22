package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// DefaultMaxMessages is the question limit of a session whose site sets none (spec §9.2).
const DefaultMaxMessages = 50

var (
	// ErrSiteNotFound means that no site has the key, or that its workspace is deleted.
	ErrSiteNotFound = errors.New("store: site not found")
	// ErrSessionNotFound means that no session has the token hash or the ID.
	ErrSessionNotFound = errors.New("store: session not found")
)

// NewSession is a session that CreateSession returned.
type NewSession struct {
	ID        uuid.UUID
	ExpiresAt time.Time
	// MaxMessages is the question limit of the site.
	MaxMessages int64
}

// Session is the guest session of a token.
type Session struct {
	ID          uuid.UUID
	WorkspaceID uuid.UUID
	SiteID      uuid.UUID
	Expired     bool
}

// AllowedOrigins returns app.sites.allowed_origins of the site as stored, not validated. A NULL
// entry comes back as an empty string, so one broken entry does not close the site.
func (s *Store) AllowedOrigins(ctx context.Context, siteKey string) ([]string, error) {
	var origins []string
	err := s.pool.QueryRow(ctx, `
		SELECT array_replace(s.allowed_origins, NULL, '')
		FROM app.sites s
		JOIN app.workspaces w ON w.id = s.workspace_id
		WHERE s.site_key = $1 AND w.deleted_at IS NULL`,
		siteKey,
	).Scan(&origins)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSiteNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: allowed origins: %w", err)
	}
	return origins, nil
}

// SiteID returns the ID of the site with the key.
func (s *Store) SiteID(ctx context.Context, siteKey string) (uuid.UUID, error) {
	var id uuid.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT s.id
		FROM app.sites s
		JOIN app.workspaces w ON w.id = s.workspace_id
		WHERE s.site_key = $1 AND w.deleted_at IS NULL`,
		siteKey,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrSiteNotFound
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("store: site id: %w", err)
	}
	return id, nil
}

// CreateSession creates a session of the site for ttl. The table gets only the hash of the
// token. ip_hash stays NULL: the rate limits do not need it, and a hash worth storing needs a
// secret, because all IPv4 addresses can be tried.
func (s *Store) CreateSession(ctx context.Context, siteKey string, tokenHash []byte, ttl time.Duration,
) (NewSession, error) {
	created := NewSession{ID: newID()}
	var limits []byte
	err := s.pool.QueryRow(ctx, `
		WITH site AS (
			SELECT s.id, s.workspace_id, s.session_limits
			FROM app.sites s
			JOIN app.workspaces w ON w.id = s.workspace_id
			WHERE s.site_key = $2 AND w.deleted_at IS NULL
		), session AS (
			INSERT INTO app.visitor_sessions (id, workspace_id, site_id, token_hash, expires_at)
			SELECT $1::uuid, site.workspace_id, site.id, $3::bytea,
				now() + make_interval(secs => $4::double precision)
			FROM site
			RETURNING expires_at
		)
		SELECT session.expires_at, site.session_limits FROM session CROSS JOIN site`,
		created.ID, siteKey, tokenHash, seconds(ttl),
	).Scan(&created.ExpiresAt, &limits)
	if errors.Is(err, pgx.ErrNoRows) {
		return NewSession{}, ErrSiteNotFound
	}
	if err != nil {
		return NewSession{}, fmt.Errorf("store: create session: %w", err)
	}
	created.MaxMessages = maxMessages(limits)
	return created, nil
}

// SessionByTokenHash returns the session whose token has the hash, also an expired one.
func (s *Store) SessionByTokenHash(ctx context.Context, tokenHash []byte) (Session, error) {
	var session Session
	err := s.pool.QueryRow(ctx, `
		SELECT id, workspace_id, site_id, expires_at <= now()
		FROM app.visitor_sessions
		WHERE token_hash = $1`,
		tokenHash,
	).Scan(&session.ID, &session.WorkspaceID, &session.SiteID, &session.Expired)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrSessionNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("store: session by token: %w", err)
	}
	return session, nil
}

// maxMessages reads max_messages of app.sites.session_limits: an integer of at least 1.
// Anything else means the default, so a broken setting never closes or opens a site.
func maxMessages(limits []byte) int64 {
	var parsed struct {
		MaxMessages int64 `json:"max_messages"`
	}
	if err := json.Unmarshal(limits, &parsed); err != nil || parsed.MaxMessages < 1 {
		return DefaultMaxMessages
	}
	return parsed.MaxMessages
}
