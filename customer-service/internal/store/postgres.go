package store

import (
	"context"
	_ "embed"
	"fmt"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// migrationsSQL is the embedded schema (webhook_customers, CONTRACT.md §A.1),
// applied idempotently at construction time.
//
//go:embed migrations.sql
var migrationsSQL string

// Postgres is the production Store backend: its own pgxpool over
// webhook_customers, independent from the event-handler's pool (PRD §4, the
// two-DB refinement).
type Postgres struct {
	pool *pgxpool.Pool
}

// NewPostgres connects to dsn, runs migrations.sql (idempotent, safe on
// boot), and returns a ready Postgres store.
func NewPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("store: connect postgres: %w", err)
	}

	if _, err := pool.Exec(ctx, migrationsSQL); err != nil {
		pool.Close()
		return nil, fmt.Errorf("store: run migrations: %w", err)
	}

	return &Postgres{pool: pool}, nil
}

// UpsertCustomer creates or updates a customer's credentials.
func (p *Postgres) UpsertCustomer(ctx context.Context, id, passwordHash string) error {
	const q = `
		INSERT INTO customers (id, password_hash)
		VALUES ($1, $2)
		ON CONFLICT (id) DO UPDATE SET password_hash = EXCLUDED.password_hash`
	_, err := p.pool.Exec(ctx, q, id, passwordHash)
	if err != nil {
		return fmt.Errorf("store: upsert customer: %w", err)
	}
	return nil
}

// GetCustomer returns the customer, or (nil, nil) if not found.
func (p *Postgres) GetCustomer(ctx context.Context, id string) (*model.Customer, error) {
	const q = `SELECT id, password_hash, created_at FROM customers WHERE id = $1`
	row := p.pool.QueryRow(ctx, q, id)

	var c model.Customer
	if err := row.Scan(&c.ID, &c.PasswordHash, &c.CreatedAt); err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("store: get customer: %w", err)
	}
	return &c, nil
}

// UpsertEndpoint creates or replaces one (customer, event_type) row. It sets
// Subscribed/URL/Deliver and clears DisabledReason when Deliver is true.
func (p *Postgres) UpsertEndpoint(ctx context.Context, customerID string, e model.Endpoint) error {
	disabledReason := e.DisabledReason
	if e.Deliver {
		disabledReason = ""
	}

	const q = `
		INSERT INTO endpoints (customer_id, event_type, subscribed, url, deliver, disabled_reason, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, now())
		ON CONFLICT (customer_id, event_type) DO UPDATE SET
			subscribed      = EXCLUDED.subscribed,
			url             = EXCLUDED.url,
			deliver         = EXCLUDED.deliver,
			disabled_reason = EXCLUDED.disabled_reason,
			updated_at      = now()`
	_, err := p.pool.Exec(ctx, q, customerID, e.EventType, e.Subscribed, e.URL, e.Deliver, disabledReason)
	if err != nil {
		return fmt.Errorf("store: upsert endpoint: %w", err)
	}
	return nil
}

// SetDeliver flips the deliver flag for one (customer, event_type) and sets
// disabledReason (empty string clears it on re-enable).
func (p *Postgres) SetDeliver(ctx context.Context, customerID, eventType string, deliver bool, disabledReason string) error {
	const q = `
		INSERT INTO endpoints (customer_id, event_type, deliver, disabled_reason, updated_at)
		VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (customer_id, event_type) DO UPDATE SET
			deliver         = EXCLUDED.deliver,
			disabled_reason = EXCLUDED.disabled_reason,
			updated_at      = now()`
	_, err := p.pool.Exec(ctx, q, customerID, eventType, deliver, disabledReason)
	if err != nil {
		return fmt.Errorf("store: set deliver: %w", err)
	}
	return nil
}

// ListEndpoints returns a customer's endpoint rows (one per configured type).
func (p *Postgres) ListEndpoints(ctx context.Context, customerID string) ([]model.Endpoint, error) {
	const q = `
		SELECT event_type, subscribed, url, deliver, disabled_reason, updated_at
		FROM endpoints WHERE customer_id = $1`
	rows, err := p.pool.Query(ctx, q, customerID)
	if err != nil {
		return nil, fmt.Errorf("store: list endpoints: %w", err)
	}
	defer rows.Close()

	out := []model.Endpoint{}
	for rows.Next() {
		var e model.Endpoint
		if err := rows.Scan(&e.EventType, &e.Subscribed, &e.URL, &e.Deliver, &e.DisabledReason, &e.UpdatedAt); err != nil {
			return nil, fmt.Errorf("store: scan endpoint: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list endpoints: %w", err)
	}
	return out, nil
}

// AllConfig returns every customer's delivery-relevant config, for a full
// cache refresh (D-001).
func (p *Postgres) AllConfig(ctx context.Context) ([]model.CustomerConfig, error) {
	const custQ = `SELECT id FROM customers`
	custRows, err := p.pool.Query(ctx, custQ)
	if err != nil {
		return nil, fmt.Errorf("store: all config: list customers: %w", err)
	}
	var ids []string
	for custRows.Next() {
		var id string
		if err := custRows.Scan(&id); err != nil {
			custRows.Close()
			return nil, fmt.Errorf("store: all config: scan customer: %w", err)
		}
		ids = append(ids, id)
	}
	custRows.Close()
	if err := custRows.Err(); err != nil {
		return nil, fmt.Errorf("store: all config: %w", err)
	}

	out := make([]model.CustomerConfig, 0, len(ids))
	for _, id := range ids {
		eps, err := p.ListEndpoints(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, model.CustomerConfig{ID: id, Endpoints: eps})
	}
	return out, nil
}

// Close closes the connection pool.
func (p *Postgres) Close() {
	p.pool.Close()
}
