package database

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/open-agentic-catalog/open-agentic-catalog/internal/catalog"
)

type benchmarkQueryObserver struct {
	calls     int
	operation string
}

func (o *benchmarkQueryObserver) ObserveDatabase(operation string, _ error, _ time.Duration) {
	o.calls++
	o.operation = operation
}

// BenchmarkQueryObserver measures one successful pgx callback pair without a
// database connection, metric aggregation or trace export.
func BenchmarkQueryObserver(b *testing.B) {
	_, page := catalogSearchStatements(catalog.SearchQuery{Text: "Performance"})
	for _, tc := range []struct{ name, sql, operation string }{
		{"ShortSelect", "SELECT 1", "select"},
		{"SearchPage", page, "with"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			observer := &benchmarkQueryObserver{}
			tracer := queryTracer{observer: observer, now: time.Now}
			parent := b.Context()
			start := pgx.TraceQueryStartData{SQL: tc.sql}
			b.ReportAllocs()
			for b.Loop() {
				ctx := tracer.TraceQueryStart(parent, nil, start)
				tracer.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})
			}
			if observer.calls != b.N || observer.operation != tc.operation {
				b.Fatalf("observed %d %q callbacks, want %d %q", observer.calls, observer.operation, b.N, tc.operation)
			}
			b.ReportMetric(float64(len(tc.sql)), "SQL-bytes")
		})
	}
}
