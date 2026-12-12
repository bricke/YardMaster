package usage

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"yardmaster/internal/store"
)

func setup(t *testing.T) (*Ledger, *Prices, context.Context) {
	ctx := context.Background()
	db := store.OpenTest(t)
	prices, err := NewPrices(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	return NewLedger(db, prices), prices, ctx
}

// drain runs queued writes synchronously.
func drain(l *Ledger) {
	for {
		select {
		case job := <-l.queue:
			job(context.Background())
		default:
			return
		}
	}
}

func intPointer(v int64) *int64 { return &v }

func TestWriteRequestAndAttempts(t *testing.T) {
	l, prices, ctx := setup(t)
	prices.Set(ctx, Price{Target: "weak", Currency: "usd", Input: 1, Cached: 0.5, Output: 2})
	l.AddGateway(GatewayEvent{RequestID: "req-1", At: time.Now(), UserID: 7, UserName: "alice", TokenID: 3,
		TokenName: "laptop", Route: "smart", Status: 200, LatencyMS: 900},
		Attempt{Seq: 1, Purpose: "judge", Target: "weak", Model: "small", Usage: "final",
			Tokens: Tokens{Prompt: intPointer(100), Completion: intPointer(10)}},
		Attempt{Seq: 2, Purpose: "answer", Target: "weak", Model: "small", Tier: "weak", Served: true, Usage: "final",
			Tokens: Tokens{Prompt: intPointer(1000), Cached: intPointer(400), Completion: intPointer(200)}})
	drain(l)

	rows, err := l.Recent(ctx, Filter{Days: 1, UserName: "alice"}, false, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %v %v", rows, err)
	}
	r := rows[0]
	if r.Model != "small" || r.Tier != "weak" || r.TokenName != "laptop" || *r.Status != 200 || *r.PromptTokens != 1000 {
		t.Fatalf("joined row %+v", r)
	}
	// 600 fresh × 1 + 400 cached × 0.5 + 200 out × 2, plus the judge call 100 × 1 + 10 × 2, per million.
	want := (600 + 200 + 400 + 100 + 20) / 1e6
	if r.Cost == nil || abs(*r.Cost-want) > 1e-12 || r.Currency != "USD" {
		t.Fatalf("cost %v %s, want %v USD", r.Cost, r.Currency, want)
	}
	s, _ := l.Summarize(ctx, Filter{Days: 1})
	if s.Totals.RoutingTokens != 110 || s.KeptOffStrong != 1200 {
		t.Fatalf("totals %+v kept %d", s.Totals, s.KeptOffStrong)
	}
}

func TestUnknownCostPreservesKnownSubtotal(t *testing.T) {
	l, prices, ctx := setup(t)
	prices.Set(ctx, Price{Target: "weak", Currency: "USD", Input: 1, Output: 1})
	l.AddGateway(GatewayEvent{RequestID: "mixed", At: time.Now(), UserName: "bob", Status: 200},
		Attempt{Seq: 1, Target: "weak", Usage: "final", Tokens: Tokens{Prompt: intPointer(10)}},
		Attempt{Seq: 2, Target: "strong", Usage: "unknown"})
	drain(l)
	summary, err := l.Summarize(ctx, Filter{Days: 1, UserName: "bob"})
	if err != nil || summary.Totals.Cost == nil || *summary.Totals.Cost != 10.0/1e6 {
		t.Fatalf("expected the known subtotal, got %v (%v)", summary, err)
	}
}

func TestPruneKeepsMonthlyTotals(t *testing.T) {
	l, _, ctx := setup(t)
	old := time.Now().AddDate(0, 0, -120)
	l.AddGateway(GatewayEvent{RequestID: "old", At: old, UserName: "carol", Status: 200},
		Attempt{Seq: 1, Served: true, Target: "weak", Model: "small", Usage: "final",
			Tokens: Tokens{Prompt: intPointer(50), Completion: intPointer(5)}})
	l.AddGateway(GatewayEvent{RequestID: "new", At: time.Now(), UserName: "carol", Status: 500})
	drain(l)
	if err := l.Prune(ctx, 90); err != nil {
		t.Fatal(err)
	}
	var n int
	l.db.QueryRow(`SELECT COUNT(*) FROM usage_requests`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d rows left, want 1", n)
	}
	months, _ := l.Monthly(ctx, "carol")
	var total, prompt int64
	for _, m := range months {
		total += m.Requests
		prompt += m.PromptTokens
	}
	if total != 2 || prompt != 50 {
		t.Fatalf("monthly totals lost data: requests %d prompt %d", total, prompt)
	}
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func TestSummaryDaysMatchTheQuery(t *testing.T) {
	l, _, ctx := setup(t)
	for _, c := range []struct{ asked, want int }{{7, 7}, {0, 30}, {-3, 30}, {1000, 30}} {
		s, err := l.Summarize(ctx, Filter{Days: c.asked})
		if err != nil {
			t.Fatal(err)
		}
		if s.Days != c.want || len(s.ByDay) != c.want {
			t.Errorf("days=%d: summary covers %d days with %d chart points, want %d", c.asked, s.Days, len(s.ByDay), c.want)
		}
	}
}

func TestRelabelUserMovesAllTheirUsage(t *testing.T) {
	l, _, ctx := setup(t)
	old := time.Now().AddDate(0, 0, -120)
	l.AddGateway(GatewayEvent{RequestID: "old", At: old, UserName: "bob", Status: 200})
	l.AddGateway(GatewayEvent{RequestID: "new", At: time.Now(), UserName: "bob", Status: 200})
	l.AddGateway(GatewayEvent{RequestID: "other", At: time.Now(), UserName: "bobby", Status: 200})
	drain(l)
	if err := l.Prune(ctx, 90); err != nil {
		t.Fatal(err)
	}
	deletedAt := time.Now()
	l.RelabelUser(7, "bob", "bob (deleted)", deletedAt)
	drain(l)
	// A request bob started before the deletion finishes after it; a new bob, given the
	// same name and, as SQLite may, the same ID, starts one after it.
	l.AddGateway(GatewayEvent{RequestID: "in-flight", At: deletedAt.Add(-time.Minute), UserID: 7, UserName: "bob", Status: 200})
	l.AddGateway(GatewayEvent{RequestID: "new-bob", At: deletedAt.Add(time.Second), UserID: 7, UserName: "bob", Status: 200})
	drain(l)

	// Someone given the name later sees none of it, neither recent nor monthly.
	if rows, _ := l.Recent(ctx, Filter{Days: 30, UserName: "bob"}, false, 10); len(rows) != 1 || rows[0].RequestID != "new-bob" {
		t.Errorf("under the name: %+v, want only the new bob's request", rows)
	}
	if m, _ := l.Monthly(ctx, "bob"); len(m) != 1 || m[0].Requests != 1 {
		t.Errorf("monthly totals under the name: %+v, want only the new bob's request", m)
	}
	var archived int
	if err := l.db.QueryRow(`SELECT COUNT(*) FROM usage_monthly_costs WHERE dimension='user' AND label='bob (deleted)'`).Scan(&archived); err != nil || archived != 1 {
		t.Error("archived currency row was not relabelled", err)
	}
	// The history stays readable under the label, and nobody else's moves.
	var total int64
	m, _ := l.Monthly(ctx, "bob (deleted)")
	for _, row := range m {
		total += row.Requests
	}
	if total != 3 {
		t.Errorf("%d requests under the label, want 3", total)
	}
	if s, _ := l.Summarize(ctx, Filter{Days: 30, UserName: "bobby"}); s.Totals.Requests != 1 {
		t.Errorf("another user's usage moved: %d left", s.Totals.Requests)
	}
}

func TestUpgradeVersionOneAndWriteAttempts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	raw, err := os.ReadFile("../store/migrations/001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { old.Close() })
	if _, err := old.Exec(string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`
		CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY);
		INSERT INTO schema_migrations VALUES (1);
		INSERT INTO settings VALUES ('keep.me', 'true');
		INSERT INTO usage_monthly (month,user_name,requests) VALUES ('2026-01','fixture',31);
 INSERT INTO usage_events (request_id, created_at) VALUES ('old', 1);`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prices, err := NewPrices(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	ledger := NewLedger(db, prices)
	if err := ledger.write(t.Context(), GatewayEvent{RequestID: "new", At: time.Now(), Status: 200},
		[]Attempt{{Seq: 1, Target: "judge"}, {Seq: 2, Target: "answer", Served: true}}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_attempts WHERE request_id = 'new'`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("attempt count %d, error %v", count, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM usage_requests`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("request count %d, error %v", count, err)
	}
	if err := db.QueryRow(`SELECT requests FROM usage_monthly WHERE month='2026-01' AND user_name='fixture'`).Scan(&count); err != nil || count != 31 {
		t.Fatal("lost monthly history", err)
	}
	var retained bool
	if ok, err := db.GetSetting(t.Context(), "keep.me", &retained); err != nil || !ok || !retained {
		t.Fatal("upgrade lost a setting unrelated to usage")
	}
}

func TestCostCompletenessAndAttemptRetention(t *testing.T) {
	l, prices, ctx := setup(t)
	for _, price := range []Price{{Target: "usd", Currency: "USD", Input: 1}, {Target: "eur", Currency: "EUR", Input: 2}} {
		if err := prices.Set(ctx, price); err != nil {
			t.Fatal(err)
		}
	}
	attempt := func(seq int, target string) Attempt {
		return Attempt{Seq: seq, Target: target, Outcome: "success", Usage: "final",
			Tokens: Tokens{Prompt: intPointer(10), Completion: intPointer(0)}}
	}
	for _, tc := range []struct {
		id       string
		attempts []Attempt
	}{
		{"none", nil}, {"unpriced", []Attempt{attempt(1, "missing")}},
		{"mixed", []Attempt{attempt(1, "usd"), attempt(2, "eur")}},
	} {
		if err := l.write(ctx, GatewayEvent{RequestID: tc.id, At: time.Now().Add(-48 * time.Hour),
			UserName: "fixture", Status: 200}, tc.attempts); err != nil {
			t.Fatal(err)
		}
	}
	costs := map[string]struct{ valid, incomplete bool }{}
	rows, err := l.Recent(ctx, Filter{Days: 7}, false, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		costs[row.RequestID] = struct{ valid, incomplete bool }{row.Cost != nil, row.CostIncomplete}
		if row.RequestID == "none" && (row.Cost == nil || *row.Cost != 0) {
			t.Fatal("zero dispatches should carry a complete zero cost")
		}
	}
	if len(costs) != 3 || costs["unpriced"].valid || !costs["unpriced"].incomplete || costs["mixed"].valid || !costs["mixed"].incomplete {
		t.Fatalf("incorrect cost availability: %+v", costs)
	}
	summary, err := l.Summarize(ctx, Filter{Days: 7})
	if err != nil || len(summary.Costs) != 2 || len(summary.ByTarget) != 3 {
		t.Fatalf("missing target or currency subtotals: %v", err)
	}
	if err := l.Prune(ctx, 1); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]int{
		"SELECT COUNT(*) FROM usage_requests":                                       0,
		"SELECT COUNT(*) FROM usage_attempts":                                       0,
		"SELECT COUNT(*) FROM usage_request_costs":                                  0,
		"SELECT SUM(attempts) FROM usage_monthly_targets":                           3,
		"SELECT COUNT(*) FROM usage_monthly_costs WHERE currency IN ('USD', 'EUR')": 4,
	} {
		var got int
		if err := l.db.QueryRow(query).Scan(&got); err != nil || got != want {
			t.Errorf("%s returned %d, want %d (%v)", query, got, want, err)
		}
	}
}

func TestMixedCurrencyGroup(t *testing.T) {
	l, prices, ctx := setup(t)
	for _, c := range []string{"USD", "EUR"} {
		if err := prices.Set(ctx, Price{Target: c, Currency: c, Input: 1}); err != nil {
			t.Fatal(err)
		}
	}
	answer := Attempt{Seq: 2, Purpose: "answer", Target: "USD", Served: true, Usage: "final", Tokens: Tokens{Prompt: intPointer(10), Completion: intPointer(1)}}
	judge := answer
	judge.Seq, judge.Purpose, judge.Target, judge.Served = 1, "judge", "EUR", false
	event := GatewayEvent{RequestID: "mixed", At: time.Now(), UserName: "alice", TokenID: 1, Route: "r"}
	l.AddGateway(event, judge, answer)
	event.RequestID = "single"
	l.AddGateway(event, answer)
	drain(l)
	byUser, err := l.ByUser(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	byToken, err := l.ByToken(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	s, err := l.Summarize(ctx, Filter{})
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range [][]Totals{byUser, byToken, s.ByRoute} {
		if len(group) != 1 || group[0].Cost != nil || !group[0].CostIncomplete || group[0].Currency != "" {
			t.Error("mixed currencies appeared comparable")
		}
	}
}
