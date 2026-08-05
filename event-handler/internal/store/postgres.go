package store

import (
	"context"
	_ "embed"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/giantbeaver9/st6-practice/event-handler/internal/model"
)

// migrationsSQL is the webhook_events schema (CONTRACT.md §B.1). It is
// idempotent (CREATE TABLE/INDEX IF NOT EXISTS), so running it on every
// construct is safe.
//
//go:embed migrations.sql
var migrationsSQL string

// Postgres is the production Store backend: its own pgxpool over the
// webhook_events database, independent from any other module's pool
// (CONTRACT.md, "isolated connection pools").
type Postgres struct {
	pool *pgxpool.Pool
}

// NewPostgres connects to dsn, runs migrations.sql (idempotent), and returns
// a ready Postgres Store.
func NewPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, err
	}

	// pgx v5 uses the simple protocol for an argument-less Exec, so the
	// multi-statement migrations.sql script runs as-is.
	if _, err := pool.Exec(ctx, migrationsSQL); err != nil {
		pool.Close()
		return nil, err
	}

	return &Postgres{pool: pool}, nil
}

// InsertEvent inserts ev if ev.ID is not already present (dedupe-on-id,
// D-007), via ON CONFLICT (id) DO NOTHING. inserted reflects whether the
// INSERT actually wrote a row.
func (p *Postgres) InsertEvent(ctx context.Context, ev *model.Event) (bool, error) {
	tag, err := p.pool.Exec(ctx, `
		INSERT INTO events (id, customer_id, event_type, payload, status, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (id) DO NOTHING
	`, ev.ID, ev.CustomerID, ev.EventType, ev.Payload, ev.Status, ev.CreatedAt, ev.UpdatedAt)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// GetEvent returns the event, or (nil, nil) if not found.
func (p *Postgres) GetEvent(ctx context.Context, id string) (*model.Event, error) {
	row := p.pool.QueryRow(ctx, `
		SELECT id, customer_id, event_type, payload, status, created_at, updated_at
		FROM events WHERE id = $1
	`, id)

	var ev model.Event
	err := row.Scan(&ev.ID, &ev.CustomerID, &ev.EventType, &ev.Payload, &ev.Status, &ev.CreatedAt, &ev.UpdatedAt)
	if err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &ev, nil
}

// UpdateEventStatus sets the delivery state and bumps updated_at.
func (p *Postgres) UpdateEventStatus(ctx context.Context, id string, status model.EventStatus) error {
	_, err := p.pool.Exec(ctx, `
		UPDATE events SET status = $1, updated_at = $2 WHERE id = $3
	`, status, time.Now().UTC(), id)
	return err
}

// AddAttempt appends a delivery attempt record.
func (p *Postgres) AddAttempt(ctx context.Context, a *model.Attempt) error {
	return p.pool.QueryRow(ctx, `
		INSERT INTO attempts (event_id, attempt_no, success, status_code, response_snippet, error, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		RETURNING id
	`, a.EventID, a.AttemptNo, a.Success, a.StatusCode, a.ResponseSnippet, a.Error, a.At).Scan(&a.ID)
}

// ListEvents returns a customer's events newest-first, with an attempt
// rollup (AttemptCount, LastStatusCode, LastError from the latest attempt),
// capped at limit (limit<=0 => defaultListLimit).
func (p *Postgres) ListEvents(ctx context.Context, customerID string, limit int) ([]model.EventSummary, error) {
	if limit <= 0 {
		limit = defaultListLimit
	}

	rows, err := p.pool.Query(ctx, `
		SELECT e.id, e.customer_id, e.event_type, e.payload, e.status, e.created_at, e.updated_at,
		       COALESCE(r.attempt_count, 0), COALESCE(r.last_status_code, 0), COALESCE(r.last_error, '')
		FROM events e
		LEFT JOIN LATERAL (
			SELECT COUNT(*) AS attempt_count,
			       (ARRAY_AGG(status_code ORDER BY attempt_no DESC))[1] AS last_status_code,
			       (ARRAY_AGG(error ORDER BY attempt_no DESC))[1] AS last_error
			FROM attempts
			WHERE attempts.event_id = e.id
		) r ON true
		WHERE e.customer_id = $1
		ORDER BY e.created_at DESC, e.id DESC
		LIMIT $2
	`, customerID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.EventSummary
	for rows.Next() {
		var s model.EventSummary
		if err := rows.Scan(&s.ID, &s.CustomerID, &s.EventType, &s.Payload, &s.Status, &s.CreatedAt, &s.UpdatedAt,
			&s.AttemptCount, &s.LastStatusCode, &s.LastError); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListAttempts returns all attempts for an event, oldest-first.
func (p *Postgres) ListAttempts(ctx context.Context, eventID string) ([]model.Attempt, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, event_id, attempt_no, success, status_code, response_snippet, error, at
		FROM attempts WHERE event_id = $1 ORDER BY attempt_no ASC
	`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.Attempt
	for rows.Next() {
		var a model.Attempt
		if err := rows.Scan(&a.ID, &a.EventID, &a.AttemptNo, &a.Success, &a.StatusCode, &a.ResponseSnippet, &a.Error, &a.At); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// LoadPendingEvents returns all StatusPending events, oldest-first, so the
// router can re-enqueue them on startup (crash-safety).
func (p *Postgres) LoadPendingEvents(ctx context.Context) ([]*model.Event, error) {
	rows, err := p.pool.Query(ctx, `
		SELECT id, customer_id, event_type, payload, status, created_at, updated_at
		FROM events WHERE status = $1 ORDER BY created_at ASC
	`, model.StatusPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []*model.Event
	for rows.Next() {
		var ev model.Event
		if err := rows.Scan(&ev.ID, &ev.CustomerID, &ev.EventType, &ev.Payload, &ev.Status, &ev.CreatedAt, &ev.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, &ev)
	}
	return out, rows.Err()
}

// Close releases the connection pool.
func (p *Postgres) Close() {
	p.pool.Close()
}
