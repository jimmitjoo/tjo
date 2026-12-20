package database

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// healthName is the DatabaseType the health checker reports for e. MariaDB
// speaks MySQL's SQL, but it is a server of its own and is reported as one.
func healthName(e testdb.Engine) string {
	switch {
	case e.Kind == testdb.KindSQLite:
		return "SQLite"
	case e.Kind == testdb.KindPostgres:
		return "PostgreSQL"
	case strings.HasPrefix(e.Name, "mariadb"):
		return "MariaDB"
	default:
		return "MySQL"
	}
}

// The query builder, the health checker and the seeder on every engine, each
// in a database of the test's own: a fixed /tmp/test_tjo.db was shared by
// every run on the machine, and two at once counted each other's seeded rows
// (#283).
func TestIntegrationOnEveryDatabase(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		integrationOn(t, e, e.Open(t))
	})
}

func integrationOn(t *testing.T, e testdb.Engine, db *sql.DB) {
	kind := e.Kind
	t.Run("query builder", func(t *testing.T) {
		_, err := db.Exec(`
			CREATE TABLE users (
				id ` + autoID(kind) + `,
				name TEXT NOT NULL,
				email TEXT NOT NULL,
				age INTEGER,
				created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
			)
		`)
		require.NoError(t, err)

		qb := NewQueryBuilder(db).WithDialect(qbDialect(kind))

		// Test insert, through InsertGetID: the PostgreSQL drivers do not
		// implement LastInsertId.
		id, err := qb.Table("users").
			InsertGetID(context.Background(), map[string]interface{}{
				"name":  "John Doe",
				"email": "john@example.com",
				"age":   30,
			})
		require.NoError(t, err)
		assert.Greater(t, id, int64(0))

		// Test select
		rows, err := qb.Table("users").
			Where("email", "=", "john@example.com").
			Get(context.Background())
		require.NoError(t, err)
		defer rows.Close()

		var users []map[string]interface{}
		columns, err := rows.Columns()
		require.NoError(t, err)

		for rows.Next() {
			user := make(map[string]interface{})
			values := make([]interface{}, len(columns))
			pointers := make([]interface{}, len(columns))
			for i := range values {
				pointers[i] = &values[i]
			}

			err = rows.Scan(pointers...)
			require.NoError(t, err)

			for i, col := range columns {
				user[col] = values[i]
			}
			users = append(users, user)
		}

		assert.Len(t, users, 1)
		nameValue := users[0]["name"]
		var name string
		if b, ok := nameValue.([]byte); ok {
			name = string(b)
		} else if s, ok := nameValue.(string); ok {
			name = s
		}
		assert.Equal(t, "John Doe", name)

		// Test update
		result, err := qb.Table("users").
			Where("email", "=", "john@example.com").
			Update(context.Background(), map[string]interface{}{
				"age": 31,
			})
		require.NoError(t, err)

		rowsAffected, err := result.RowsAffected()
		require.NoError(t, err)
		assert.Equal(t, int64(1), rowsAffected)
	})

	t.Run("health checker", func(t *testing.T) {
		hc := NewHealthChecker(db, 5*time.Second)

		ctx := context.Background()
		status := hc.Check(ctx)

		assert.Equal(t, "healthy", status.Status)
		assert.Empty(t, status.Errors)
		assert.Equal(t, healthName(e), status.DatabaseType)
		assert.NotEmpty(t, status.Version)
		assert.Equal(t, "passed", status.Checks["ping"])
		assert.Equal(t, "passed", status.Checks["query_execution"])
		assert.Equal(t, "passed", status.Checks["database_info"])
	})

	t.Run("seeder", func(t *testing.T) {
		if kind == testdb.KindPostgres {
			t.Skip("BulkInsert writes ? placeholders, which PostgreSQL refuses (#473)")
		}
		_, err := db.Exec(`
			CREATE TABLE test_products (
				id ` + autoID(kind) + `,
				name TEXT NOT NULL,
				price DECIMAL(10,2),
				category TEXT,
				in_stock BOOLEAN DEFAULT TRUE
			)
		`)
		require.NoError(t, err)

		// Create a seeder for products
		seeder := &BaseSeeder{TableName: "test_products"}

		// Test bulk insert with SQLite
		testData := []map[string]interface{}{
			{"name": "Laptop", "price": 999.99, "category": "Electronics", "in_stock": true},
			{"name": "Mouse", "price": 29.99, "category": "Electronics", "in_stock": true},
			{"name": "Desk", "price": 299.99, "category": "Furniture", "in_stock": false},
		}

		err = seeder.BulkInsert(db, testData)
		require.NoError(t, err)

		// Verify data was inserted
		var count int
		err = db.QueryRow("SELECT COUNT(*) FROM test_products").Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 3, count)

		// Test with factory
		factory := NewFactory()
		faker := NewFaker()

		template := map[string]interface{}{
			"name":     faker.Sequence("Product-%d"),
			"price":    faker.RandomInt(10, 1000),
			"category": "Generated",
			"in_stock": faker.Boolean(),
		}

		factory.Create(5, template)
		factoryData := factory.GetData()

		err = seeder.BulkInsert(db, factoryData)
		require.NoError(t, err)

		// Verify total count
		err = db.QueryRow("SELECT COUNT(*) FROM test_products").Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 8, count) // 3 manual + 5 generated
	})

}

func TestSQLiteInMemory(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()

	// Create test table
	_, err = db.Exec(`
		CREATE TABLE memory_test (
			id INTEGER PRIMARY KEY,
			data TEXT
		)
	`)
	require.NoError(t, err)

	qb := NewQueryBuilder(db)

	// Test insert and select
	_, err = qb.Table("memory_test").
		Insert(context.Background(), map[string]interface{}{
			"data": "test data",
		})
	require.NoError(t, err)

	rows, err := qb.Table("memory_test").Get(context.Background())
	require.NoError(t, err)
	defer rows.Close()

	var results []map[string]interface{}
	columns, err := rows.Columns()
	require.NoError(t, err)

	for rows.Next() {
		result := make(map[string]interface{})
		values := make([]interface{}, len(columns))
		pointers := make([]interface{}, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}

		err = rows.Scan(pointers...)
		require.NoError(t, err)

		for i, col := range columns {
			result[col] = values[i]
		}
		results = append(results, result)
	}

	assert.Len(t, results, 1)
	dataValue := results[0]["data"]
	var data string
	if b, ok := dataValue.([]byte); ok {
		data = string(b)
	} else if s, ok := dataValue.(string); ok {
		data = s
	}
	assert.Equal(t, "test data", data)

	// Test health check on in-memory DB
	hc := NewHealthChecker(db, 5*time.Second)
	ctx := context.Background()
	status := hc.Check(ctx)

	assert.Equal(t, "healthy", status.Status)
	assert.Equal(t, "SQLite", status.DatabaseType)
}

// modernc.org/sqlite defaults to a 0ms busy timeout, so concurrent writers
// across pooled connections immediately fail with SQLITE_BUSY unless WAL and
// a busy timeout pragma are configured, as testdb configures them.
func TestConnectionPoolingOnEveryDatabase(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		poolingOn(t, e.Kind, e.Open(t))
	})
}

func poolingOn(t *testing.T, kind testdb.Kind, db *sql.DB) {

	// Configure connection pool
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(time.Hour)

	t.Run("connection pool stats", func(t *testing.T) {
		cm := NewConnectionMonitor(db, 10, 0.8)
		stats := cm.GetConnectionStats()

		assert.GreaterOrEqual(t, stats.MaxOpenConnections, 0)
		assert.GreaterOrEqual(t, stats.OpenConnections, 0)
		assert.LessOrEqual(t, stats.UtilizationPercent, 100.0)
	})

	t.Run("concurrent operations", func(t *testing.T) {
		// Create test table
		_, err := db.Exec(`
			CREATE TABLE concurrent_test (
				id ` + autoID(kind) + `,
				thread_id INTEGER,
				data TEXT,
				created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
			)
		`)
		require.NoError(t, err)

		// Run concurrent inserts
		done := make(chan bool, 5)
		for i := 0; i < 5; i++ {
			go func(threadID int) {
				qb := NewQueryBuilder(db).WithDialect(qbDialect(kind))
				_, err := qb.Table("concurrent_test").
					Insert(context.Background(), map[string]interface{}{
						"thread_id": threadID,
						"data":      "concurrent data",
					})
				assert.NoError(t, err)
				done <- true
			}(i)
		}

		// Wait for all goroutines to complete
		for i := 0; i < 5; i++ {
			<-done
		}

		// Verify all inserts completed
		var count int
		err = db.QueryRow("SELECT COUNT(*) FROM concurrent_test").Scan(&count)
		require.NoError(t, err)
		assert.Equal(t, 5, count)
	})
}
