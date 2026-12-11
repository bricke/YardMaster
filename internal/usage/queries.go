package usage

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

// Filter narrows a usage query. Days counts UTC calendar days including today.
type Filter struct {
	Days     int
	UserName string // "" for everyone (admin only)
	TokenID  int64
}

// days is the period in days: Days, or 30 when it's out of range.
func (f Filter) days() int {
	if f.Days <= 0 || f.Days > 400 {
		return 30
	}
	return f.Days
}

func (f Filter) where() (string, []any) {
	today := time.Now().UTC().Truncate(24 * time.Hour)
	start := today.AddDate(0, 0, -(f.days() - 1)).Unix()
	w := []string{"created_at >= ?"}
	args := []any{start}
	if f.UserName != "" {
		w = append(w, "user_name = ?")
		args = append(args, f.UserName)
	}
	if f.TokenID != 0 {
		w = append(w, "token_id = ?")
		args = append(args, f.TokenID)
	}
	return " WHERE " + strings.Join(w, " AND "), args
}

// Totals sums a group of requests. Costs are known subtotals by currency.
type Totals struct {
	Key              string   `json:"key"`
	Label            string   `json:"label,omitempty"`
	Requests         int64    `json:"requests"`
	Errors           int64    `json:"errors"`
	PromptTokens     int64    `json:"prompt_tokens"`
	CachedTokens     int64    `json:"cached_tokens"`
	CompletionTokens int64    `json:"completion_tokens"`
	RoutingTokens    int64    `json:"routing_tokens"`
	Cost             *float64 `json:"cost"`
	Currency         string   `json:"currency,omitempty"`
	CostIncomplete   bool     `json:"cost_incomplete"`
	LastAt           int64    `json:"last_at,omitempty"`
}

const mixedCurrencies = `COALESCE(MAX(mixed_currency), 0) OR COUNT(DISTINCT NULLIF(currency, '')) > 1`

const totalsColumns = `COUNT(*), COALESCE(SUM(status >= 400), 0),
	COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(cached_tokens), 0),
	COALESCE(SUM(completion_tokens), 0), COALESCE(SUM(routing_tokens), 0),
	CASE WHEN ` + mixedCurrencies + ` THEN NULL ELSE SUM(cost) END,
    CASE WHEN ` + mixedCurrencies + ` THEN '' ELSE COALESCE(MAX(currency), '') END,
    COALESCE(MAX(cost_unknown), 0) OR (` + mixedCurrencies + `), COALESCE(MAX(created_at), 0)`

func scanTotals(row interface{ Scan(...any) error }, key *string) (Totals, error) {
	var t Totals
	var cost sql.NullFloat64
	dest := []any{&t.Requests, &t.Errors, &t.PromptTokens, &t.CachedTokens, &t.CompletionTokens,
		&t.RoutingTokens, &cost, &t.Currency, &t.CostIncomplete, &t.LastAt}
	if key != nil {
		dest = append([]any{key}, dest...)
	}
	if err := row.Scan(dest...); err != nil {
		return t, err
	}
	if cost.Valid {
		t.Cost = &cost.Float64
	}
	if key != nil {
		t.Key = *key
	}
	return t, nil
}

// Summary is the usage view for one person or everyone.
type Summary struct {
	Days     int            `json:"days"`
	Totals   Totals         `json:"totals"`
	ByDay    []Totals       `json:"by_day"`
	ByRoute  []Totals       `json:"by_route"`
	ByModel  []Totals       `json:"by_model"`
	ByTier   []Totals       `json:"by_tier"`
	ByTarget []TargetUsage  `json:"by_target"`
	Costs    []CurrencyCost `json:"costs"`
	// Tokens served by the weak tier on routes that have one: traffic kept off the
	// strong model.
	KeptOffStrong int64 `json:"kept_off_strong"`
}

// Summarize builds a Summary for the filter.
func (q *Ledger) Summarize(ctx context.Context, f Filter) (*Summary, error) {
	where, args := f.where()
	s := &Summary{Days: f.days()}
	row := q.db.QueryRowContext(ctx, `SELECT `+totalsColumns+` FROM usage_requests`+where, args...)
	var err error
	if s.Totals, err = scanTotals(row, nil); err != nil {
		return nil, err
	}
	if s.ByDay, err = q.grouped(ctx, `strftime('%Y-%m-%d', created_at, 'unixepoch')`, where, args, "1"); err != nil {
		return nil, err
	}
	if s.ByRoute, err = q.grouped(ctx, `route`, where, args, "2 DESC"); err != nil {
		return nil, err
	}
	if s.ByModel, err = q.grouped(ctx, `COALESCE(model, '')`, where, args, "2 DESC"); err != nil {
		return nil, err
	}
	if s.ByTier, err = q.grouped(ctx, `tier`, where+" AND tier != ''", args, "1"); err != nil {
		return nil, err
	}
	err = q.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(COALESCE(prompt_tokens,0) + COALESCE(completion_tokens,0)), 0)
		 FROM usage_requests`+where+` AND tier = 'weak'`, args...).Scan(&s.KeptOffStrong)
	if err != nil {
		return nil, err
	}
	if s.ByTarget, err = q.byTarget(ctx, where, args); err != nil {
		return nil, err
	}
	if s.Costs, err = q.currencyCosts(ctx, where, args); err != nil {
		return nil, err
	}
	s.ByDay = fillDays(s.ByDay, s.Days)
	return s, nil
}

type TargetUsage struct {
	Target           string `json:"target"`
	Attempts         int64  `json:"attempts"`
	Served           int64  `json:"served"`
	Failed           int64  `json:"failed"`
	PromptTokens     *int64 `json:"prompt_tokens"`
	CompletionTokens *int64 `json:"completion_tokens"`
}

func (q *Ledger) byTarget(ctx context.Context, where string, args []any) ([]TargetUsage, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT a.target, COUNT(*), SUM(a.served), SUM(a.outcome NOT IN ('success', 'incomplete')),
		       SUM(a.prompt_tokens), SUM(a.completion_tokens)
		FROM usage_attempts a
		JOIN (SELECT request_id FROM usage_requests`+where+`) r USING (request_id)
		GROUP BY a.target ORDER BY 2 DESC, a.target LIMIT 500`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TargetUsage{}
	for rows.Next() {
		var row TargetUsage
		if err := rows.Scan(&row.Target, &row.Attempts, &row.Served, &row.Failed,
			&row.PromptTokens, &row.CompletionTokens); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

type CurrencyCost struct {
	Currency string  `json:"currency"`
	Cost     float64 `json:"cost"`
}

func (q *Ledger) currencyCosts(ctx context.Context, where string, args []any) ([]CurrencyCost, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT c.currency, SUM(c.cost)
		FROM usage_request_costs c
		JOIN (SELECT request_id FROM usage_requests`+where+`) r USING (request_id)
		GROUP BY c.currency ORDER BY c.currency`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CurrencyCost{}
	for rows.Next() {
		var row CurrencyCost
		if err := rows.Scan(&row.Currency, &row.Cost); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// ByUser returns one row per person (admin view).
func (q *Ledger) ByUser(ctx context.Context, f Filter) ([]Totals, error) {
	where, args := f.where()
	return q.grouped(ctx, `user_name`, where, args, "2 DESC")
}

// ByToken returns one row per token of one user (the user's own view).
func (q *Ledger) ByToken(ctx context.Context, f Filter) ([]Totals, error) {
	where, args := f.where()
	return q.grouped(ctx, `COALESCE(token_id, 0)`, where, args, "2 DESC")
}

func (q *Ledger) grouped(ctx context.Context, key, where string, args []any, order string) ([]Totals, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT `+key+`, `+totalsColumns+` FROM usage_requests`+where+` GROUP BY 1 ORDER BY `+order+` LIMIT 500`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Totals{}
	for rows.Next() {
		var key string
		t, err := scanTotals(rows, &key)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// fillDays adds empty days so charts have one point per day.
func fillDays(rows []Totals, days int) []Totals {
	have := map[string]Totals{}
	for _, r := range rows {
		have[r.Key] = r
	}
	today := time.Now().UTC().Truncate(24 * time.Hour)
	out := make([]Totals, 0, days)
	for i := days - 1; i >= 0; i-- {
		key := today.AddDate(0, 0, -i).Format("2006-01-02")
		if r, ok := have[key]; ok {
			out = append(out, r)
		} else {
			out = append(out, Totals{Key: key})
		}
	}
	return out
}

// Request is one row, for the recent-requests and errors lists.
type Request struct {
	RequestID        string   `json:"request_id"`
	CreatedAt        int64    `json:"created_at"`
	UserName         string   `json:"user_name,omitempty"`
	TokenName        string   `json:"token_name"`
	Route            string   `json:"route"`
	Model            string   `json:"model"`
	Tier             string   `json:"tier"`
	PromptTokens     *int64   `json:"prompt_tokens"`
	CompletionTokens *int64   `json:"completion_tokens"`
	LatencyMS        *int64   `json:"latency_ms"`
	Status           *int64   `json:"status"`
	Error            string   `json:"error,omitempty"`
	Cost             *float64 `json:"cost"`
	Currency         string   `json:"currency,omitempty"`
	CostIncomplete   bool     `json:"cost_incomplete"`
}

// Recent lists the latest requests matching the filter; errorsOnly keeps failures.
func (q *Ledger) Recent(ctx context.Context, f Filter, errorsOnly bool, limit int) ([]Request, error) {
	where, args := f.where()
	if errorsOnly {
		where += " AND status >= 400"
	}
	rows, err := q.db.QueryContext(ctx,
		`SELECT request_id, created_at, user_name, token_name, route, COALESCE(model, ''), COALESCE(tier, ''), prompt_tokens,
		   completion_tokens, latency_ms, status, error,
		   cost, currency, cost_unknown OR mixed_currency
		 FROM usage_requests`+where+` ORDER BY created_at DESC, id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Request{}
	for rows.Next() {
		var r Request
		var prompt, completion, latency, status sql.NullInt64
		var cost sql.NullFloat64
		if err := rows.Scan(&r.RequestID, &r.CreatedAt, &r.UserName, &r.TokenName, &r.Route, &r.Model,
			&r.Tier, &prompt, &completion, &latency, &status, &r.Error, &cost, &r.Currency, &r.CostIncomplete); err != nil {
			return nil, err
		}
		r.PromptTokens, r.CompletionTokens = ptr(prompt), ptr(completion)
		r.LatencyMS, r.Status = ptr(latency), ptr(status)
		if cost.Valid {
			r.Cost = &cost.Float64
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Monthly returns per-month totals for one user or everyone, from both the monthly
// table (expired rows) and the live rows.
func (q *Ledger) Monthly(ctx context.Context, userName string) ([]Totals, error) {
	where, args := "", []any{}
	if userName != "" {
		where, args = " WHERE user_name = ?", []any{userName, userName}
	}
	rows, err := q.db.QueryContext(ctx,
		`SELECT month, SUM(requests), SUM(errors), SUM(prompt), SUM(cached), SUM(completion) FROM (
		   SELECT month, requests, errors, prompt_tokens AS prompt, cached_tokens AS cached,
		          completion_tokens AS completion FROM usage_monthly`+where+`
		   UNION ALL
		   SELECT strftime('%Y-%m', created_at, 'unixepoch'), COUNT(*), SUM(status >= 400),
		          COALESCE(SUM(prompt_tokens), 0), COALESCE(SUM(cached_tokens), 0),
		          COALESCE(SUM(completion_tokens), 0) FROM usage_requests`+where+` GROUP BY 1
		 ) GROUP BY month ORDER BY month DESC LIMIT 36`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Totals{}
	for rows.Next() {
		var t Totals
		var errs sql.NullInt64
		if err := rows.Scan(&t.Key, &t.Requests, &errs, &t.PromptTokens, &t.CachedTokens, &t.CompletionTokens); err != nil {
			return nil, err
		}
		t.Errors = errs.Int64
		out = append(out, t)
	}
	return out, rows.Err()
}

func ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}
