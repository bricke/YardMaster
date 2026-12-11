// Package usage stores per-request and per-attempt usage without request content.
package usage

import (
	"context"
	"log/slog"
	"time"

	"yardmaster/internal/store"
)

// GatewayEvent is what the gateway knows about a request.
type GatewayEvent struct {
	RequestID string
	At        time.Time
	UserID    int64
	UserName  string
	TokenID   int64
	TokenName string
	Route     string
	Status    int
	LatencyMS int64
	Error     string
}

// Ledger writes usage rows.
type Ledger struct {
	db     *store.DB
	prices *Prices
	queue  chan func(context.Context)
	// Users deleted recently, by ID, so requests they started before the deletion and
	// that finish after it are filed under their label too. Only the writer touches it.
	deleted map[int64]deletion
}

type deletion struct {
	label string
	at    time.Time
}

// keepDeleted is how long a deletion is remembered: longer than any request runs.
const keepDeleted = time.Hour

func NewLedger(db *store.DB, prices *Prices) *Ledger {
	return &Ledger{db: db, prices: prices, queue: make(chan func(context.Context), 4096),
		deleted: map[int64]deletion{}}
}

// Run writes queued rows until ctx ends, then drains what's left.
func (l *Ledger) Run(ctx context.Context) {
	for {
		select {
		case job := <-l.queue:
			job(context.WithoutCancel(ctx))
		case <-ctx.Done():
			for {
				select {
				case job := <-l.queue:
					job(context.WithoutCancel(ctx))
				default:
					return
				}
			}
		}
	}
}

func (l *Ledger) enqueue(job func(context.Context)) {
	select {
	case l.queue <- job:
	default:
		// The disk can't keep up. Dropping a usage row is better than stalling a
		// response; say so loudly.
		slog.Error("usage ledger queue full, dropping a usage row")
	}
}

// AddGateway queues one request and all its provider attempts for atomic storage.
func (l *Ledger) AddGateway(e GatewayEvent, attempts ...Attempt) {
	l.enqueue(func(ctx context.Context) {
		if d, ok := l.deleted[e.UserID]; ok && e.At.Before(d.at) {
			e.UserName = d.label
		}
		if err := l.write(ctx, e, attempts); err != nil {
			slog.Error("writing request accounting", "err", err)
		}
	})
}

func (l *Ledger) write(ctx context.Context, e GatewayEvent, attempts []Attempt) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	type pricedAttempt struct {
		cost     any
		currency string
		state    string
	}
	priced := make([]pricedAttempt, len(attempts))
	costs := map[string]float64{}
	var served Attempt
	var routingTokens *int64
	incomplete := false
	for i, attempt := range attempts {
		if attempt.Served {
			served = attempt
		}
		if attempt.Purpose == "judge" && (attempt.Tokens.Prompt != nil || attempt.Tokens.Completion != nil) {
			total := quantity(routingTokens) + quantity(attempt.Tokens.Prompt) + quantity(attempt.Tokens.Completion)
			routingTokens = &total
		}
		cost, known, currency := l.prices.Cost(attempt.Target, attempt.Tokens)
		state := "unknown"
		var amount any
		if known {
			costs[currency] += cost
			amount = cost
			state = "partial"
			if attempt.Usage == "final" {
				state = "complete"
			}
		}
		incomplete = incomplete || state != "complete"
		priced[i] = pricedAttempt{cost: amount, currency: currency, state: state}
	}
	var comparableCost any
	var currency string
	if len(costs) == 1 {
		for key, amount := range costs {
			comparableCost, currency = amount, key
		}
	} else if len(attempts) == 0 {
		comparableCost = float64(0)
	}
	result, err := tx.ExecContext(ctx, `
		INSERT INTO usage_requests (request_id, created_at, user_id, user_name, token_id, token_name,
			route, status, latency_ms, error, target, model, tier, prompt_tokens, cached_tokens,
			cache_creation_tokens, completion_tokens, reasoning_tokens, routing_tokens, cost, cost_unknown, mixed_currency, currency)
		VALUES (?, ?, NULLIF(?, 0), ?, NULLIF(?, 0), ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''),
			NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(request_id) DO NOTHING`,
		e.RequestID, e.At.Unix(), e.UserID, e.UserName, e.TokenID, e.TokenName, e.Route, e.Status,
		e.LatencyMS, e.Error, served.Target, served.Model, served.Tier, served.Tokens.Prompt, served.Tokens.Cached,
		served.Tokens.CacheCreation, served.Tokens.Completion, served.Tokens.Reasoning, routingTokens,
		comparableCost, incomplete, len(costs) > 1, currency)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil || rows == 0 {
		return err
	}
	for i, attempt := range attempts {
		price := priced[i]
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_attempts (request_id, seq, target, model, purpose, provider_status, outcome, disposition,
				served, prompt_tokens, cached_tokens, cache_creation_tokens, completion_tokens, reasoning_tokens,
				usage_state, cost, cost_state, currency)
			VALUES (?, ?, ?, ?, ?, NULLIF(?, 0), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.RequestID, attempt.Seq, attempt.Target, attempt.Model, attempt.Purpose, attempt.Status,
			attempt.Outcome, attempt.Disposition, attempt.Served, attempt.Tokens.Prompt, attempt.Tokens.Cached,
			attempt.Tokens.CacheCreation, attempt.Tokens.Completion, attempt.Tokens.Reasoning, attempt.Usage,
			price.cost, price.state, price.currency); err != nil {
			return err
		}
	}
	for currency, amount := range costs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO usage_request_costs (request_id, currency, cost) VALUES (?, ?, ?)`,
			e.RequestID, currency, amount); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RelabelUser moves the usage of a user deleted at the given time, per-request rows and
// monthly totals, from their name to label. The history stays readable under the label,
// and someone given the name later starts with none of it. It runs behind the writes
// already queued, so their last requests move too, and requests of theirs still running
// are filed under the label when they finish. It waits for room in the queue rather than
// being dropped.
func (l *Ledger) RelabelUser(userID int64, name, label string, at time.Time) {
	l.queue <- func(ctx context.Context) {
		for id, d := range l.deleted {
			if time.Since(d.at) > keepDeleted {
				delete(l.deleted, id)
			}
		}
		l.deleted[userID] = deletion{label: label, at: at}
		if err := l.relabel(ctx, name, label); err != nil {
			slog.Error("relabelling a deleted user's usage", "user", name, "err", err)
		}
	}
}

func (l *Ledger) relabel(ctx context.Context, name, label string) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, table := range []string{"usage_requests", "usage_monthly"} {
		if _, err := tx.ExecContext(ctx, `UPDATE `+table+` SET user_name = ? WHERE user_name = ?`, label, name); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE usage_monthly_costs SET label = ? WHERE dimension = 'user' AND label = ?`, label, name); err != nil {
		return err
	}
	return tx.Commit()
}

// Prune folds per-request rows older than the retention period into monthly per-user
// totals and deletes them.
func (l *Ledger) Prune(ctx context.Context, days int) error {
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx,
		`INSERT INTO usage_monthly (month, user_name, requests, errors, prompt_tokens, cached_tokens, completion_tokens, cost)
		 SELECT strftime('%Y-%m', created_at, 'unixepoch'), user_name, COUNT(*),
		        SUM(status >= 400), COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(cached_tokens), 0),
		        COALESCE(SUM(completion_tokens), 0),
		        CASE WHEN MAX(cost_unknown OR mixed_currency) = 1 OR COUNT(DISTINCT NULLIF(currency, '')) > 1 THEN NULL ELSE SUM(cost) END
		 FROM usage_requests WHERE created_at < ? GROUP BY 1, 2
		 ON CONFLICT(month, user_name) DO UPDATE SET
		   requests = requests + excluded.requests, errors = errors + excluded.errors,
		   prompt_tokens = prompt_tokens + excluded.prompt_tokens,
		   cached_tokens = cached_tokens + excluded.cached_tokens,
		   completion_tokens = completion_tokens + excluded.completion_tokens,
		   cost = CASE WHEN usage_monthly.cost IS NULL OR excluded.cost IS NULL THEN NULL
		               ELSE usage_monthly.cost + excluded.cost END`, cutoff)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO usage_monthly_targets
		SELECT strftime('%Y-%m', r.created_at, 'unixepoch'), a.target, COUNT(*), SUM(a.served),
		       SUM(a.prompt_tokens), SUM(a.completion_tokens)
		FROM usage_attempts a JOIN usage_requests r USING (request_id) WHERE r.created_at < ? GROUP BY 1, 2
		ON CONFLICT(month, target) DO UPDATE SET
		   attempts = attempts + excluded.attempts, served = served + excluded.served,
		   prompt_tokens = COALESCE(prompt_tokens + excluded.prompt_tokens, prompt_tokens, excluded.prompt_tokens),
		   completion_tokens = COALESCE(completion_tokens + excluded.completion_tokens, completion_tokens, excluded.completion_tokens)`, cutoff); err != nil {
		return err
	}
	for _, dimension := range []struct{ name, label, currency, cost, missing, join string }{
		{"user", "r.user_name", "COALESCE(c.currency, '')", "c.cost", "r.cost_unknown", "LEFT JOIN usage_request_costs c USING (request_id)"},
		{"target", "c.target", "c.currency", "c.cost", "c.cost_state != 'complete'", "JOIN usage_attempts c USING (request_id)"},
	} {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO usage_monthly_costs
			SELECT strftime('%Y-%m', r.created_at, 'unixepoch'), ?, `+dimension.label+`, `+dimension.currency+`,
			       SUM(`+dimension.cost+`), MAX(`+dimension.missing+`)
			FROM usage_requests r `+dimension.join+` WHERE r.created_at < ? GROUP BY 1, 2, 3, 4
			ON CONFLICT(month, dimension, label, currency) DO UPDATE SET
			   cost = COALESCE(cost + excluded.cost, cost, excluded.cost),
			   incomplete = incomplete OR excluded.incomplete`, dimension.name, cutoff)
		if err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM usage_requests WHERE created_at < ?`, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}
