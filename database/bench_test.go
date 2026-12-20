package database_test

import (
	"testing"

	"github.com/jimmitjoo/tjo/database"
)

// BenchmarkTjoQueryBuilderSelect measures building a parameterized SELECT query
// with join, filters, WhereIn, ordering, limit, and offset.
func BenchmarkTjoQueryBuilderSelect(b *testing.B) {
	statuses := []any{"paid", "shipped", "fulfilled"}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sqlStr, args, err := database.NewQueryBuilder(nil).
			WithDialect(database.DialectDollar).
			Table("orders").
			Select("orders.id", "orders.total", "orders.status", "customers.email").
			Join("customers", "customers.id = orders.customer_id").
			Where("orders.tenant_id", "=", 42).
			WhereIn("orders.status", statuses).
			OrderBy("orders.created_at", "DESC").
			Limit(25).
			Offset(50).
			ToSQL()
		if err != nil || sqlStr == "" || len(args) != 4 {
			b.Fatalf("ToSQL: sql=%q args=%d err=%v", sqlStr, len(args), err)
		}
	}
}
