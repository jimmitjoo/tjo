package main

import (
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jimmitjoo/tjo/internal/testdb"
)

// tenancyProject is a generated project's data package and the bootstrap line
// that hands it to the models, for tjo make model to work on (#171).
func tenancyProject(t *testing.T, dbType, dsn string) string {
	t.Helper()
	root := setupColumnTestProject(t, dbType, dsn)
	dbTest, err := skeletonFS.ReadFile("skeleton/data/db_test.go.txt")
	if err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, root, "data/db_test.go", string(dbTest))
	writeProjectFile(t, root, "bootstrap.go", `package main

import (
	"database/sql"

	"app/data"
)

func models(pool *sql.DB, dbType string) (data.Models, error) {
	return data.New(data.NewDB(pool, dbType))
}

func main() { _, _ = models(nil, "sqlite") }
`)
	return root
}

func writeProjectFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readProjectFile(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// tenancyTables is the Tables list of data/tenancy.go, in order.
func tenancyTables(t *testing.T, root string) []string {
	t.Helper()
	src := readProjectFile(t, root, "data/tenancy.go")
	block := regexp.MustCompile(`(?s)Tables:\s*\[\]string\{(.*?)\}`).FindStringSubmatch(src)
	if block == nil {
		t.Fatalf("data/tenancy.go has no Tables list:\n%s", src)
	}
	var out []string
	for _, m := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(block[1], -1) {
		out = append(out, m[1])
	}
	return out
}

// The first --tenant makes the app multi-tenant: data/tenancy.go, the line
// in bootstrap.go that hands it to the models, and a model whose table is
// scoped. After that a model is a tenant's unless --shared, so a forgotten
// flag gives a table that refuses unscoped queries, never one that leaks.
func TestMakeModelTenantMakesTheAppMultiTenant(t *testing.T) {
	root := tenancyProject(t, "sqlite", "")

	if err := doMake("model", "Invoice", "--tenant"); err != nil {
		t.Fatalf("make model Invoice --tenant: %v", err)
	}
	if got := tenancyTables(t, root); !slices.Equal(got, []string{"invoices"}) {
		t.Errorf("Tables = %v, want [invoices]", got)
	}
	if src := readProjectFile(t, root, "data/tenancy.go"); !strings.Contains(src, `Column: "tenant_id"`) {
		t.Errorf("data/tenancy.go does not name the column:\n%s", src)
	}
	if src := readProjectFile(t, root, "bootstrap.go"); !strings.Contains(src, "data.NewDB(pool, dbType).WithTenancy(data.Tenancy)") {
		t.Errorf("bootstrap.go does not hand Tenancy to the models:\n%s", src)
	}
	invoice := readProjectFile(t, root, "data/invoice.go")
	for _, want := range []string{"TenantID", `db:"tenant_id,omitempty"`, "delete(values, InvoiceTenantID)"} {
		if !strings.Contains(invoice, want) {
			t.Errorf("data/invoice.go lacks %q:\n%s", want, invoice)
		}
	}
	ups, _ := filepath.Glob(filepath.Join(root, "migrations", "*_create_invoices_table.sqlite.up.sql"))
	if len(ups) != 1 {
		t.Fatalf("%d up migrations for invoices, want 1", len(ups))
	}
	if up := readProjectFile(t, root, filepath.Join("migrations", filepath.Base(ups[0]))); !strings.Contains(up, "tenant_id") || !strings.Contains(up, "CREATE INDEX invoices_tenant_id ON invoices (tenant_id, id)") {
		t.Errorf("the migration has no tenant column and index:\n%s", up)
	}

	// No flag, in a multi-tenant app: the tenant's.
	if err := doMake("model", "Payment"); err != nil {
		t.Fatalf("make model Payment: %v", err)
	}
	// --shared: nobody's.
	if err := doMake("model", "Country", "--shared"); err != nil {
		t.Fatalf("make model Country --shared: %v", err)
	}
	if got := tenancyTables(t, root); !slices.Equal(got, []string{"invoices", "payments"}) {
		t.Errorf("Tables = %v, want [invoices payments]", got)
	}
	if !strings.Contains(readProjectFile(t, root, "data/payment.go"), "TenantID") {
		t.Error("Payment, made without a flag in a multi-tenant app, has no tenant")
	}
	if strings.Contains(readProjectFile(t, root, "data/country.go"), "TenantID") {
		t.Error("Country, made --shared, has a tenant")
	}
	if n := strings.Count(readProjectFile(t, root, "bootstrap.go"), "WithTenancy"); n != 1 {
		t.Errorf("bootstrap.go hands Tenancy over %d times, want 1", n)
	}

	// The generated code builds and scopes: unscoped is ErrNoTenant, each
	// tenant sees its own rows, and an update does not move a row.
	writeProjectFile(t, root, "data/tenancy_test.go", `package data

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/tenant"
	_ "modernc.org/sqlite"
)

func TestGeneratedModelsAreScoped(t *testing.T) {
	pool, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	defer pool.Close()
	for _, ddl := range []string{
		"CREATE TABLE invoices (id INTEGER PRIMARY KEY AUTOINCREMENT, tenant_id TEXT NOT NULL, created_at TIMESTAMP NOT NULL, updated_at TIMESTAMP NOT NULL)",
		"CREATE TABLE countries (id INTEGER PRIMARY KEY AUTOINCREMENT, created_at TIMESTAMP NOT NULL, updated_at TIMESTAMP NOT NULL)",
	} {
		if _, err := pool.Exec(ddl); err != nil {
			t.Fatal(err)
		}
	}
	m, err := New(NewDB(pool, "sqlite").WithTenancy(Tenancy))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := m.Invoices.All(ctx); !errors.Is(err, database.ErrNoTenant) {
		t.Fatalf("All without a tenant: %v, want ErrNoTenant", err)
	}
	a, b := tenant.With(ctx, "a"), tenant.With(ctx, "b")
	idA, err := m.Invoices.Create(a, Invoice{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Invoices.Create(b, Invoice{}); err != nil {
		t.Fatal(err)
	}
	rows, err := m.Invoices.All(a)
	if err != nil || len(rows) != 1 || rows[0].TenantID != "a" {
		t.Fatalf("a's invoices: %+v (%v), want one of a's", rows, err)
	}
	if _, err := m.Invoices.Find(b, idA); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("b found a's invoice: %v", err)
	}
	row := rows[0]
	row.TenantID = "b"
	if err := m.Invoices.Update(a, *row); err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got, err := m.Invoices.Find(a, idA); err != nil || got.TenantID != "a" {
		t.Fatalf("after Update the invoice is %+v (%v), want still a's", got, err)
	}
	if _, err := m.Countries.All(ctx); err != nil {
		t.Fatalf("a shared table needs no tenant: %v", err)
	}
}
`)
	goBuildAndVet(t, root)
	cmd := exec.Command("go", "test", goTestTimeout(t), "-count=1", "./data/")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "GOPROXY=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the generated models' test failed: %v\n%s", err, out)
	}
}

// A misread flag would make the wrong kind of table, so make model refuses
// what it does not know, before it writes anything.
func TestMakeModelRefusesFlagsItCannotHonour(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		want string
	}{
		"both":         {[]string{"Invoice", "--tenant", "--shared"}, "cannot both"},
		"unknown":      {[]string{"Invoice", "--tenat"}, "unknown flag --tenat"},
		"unknown only": {[]string{"--tenat", "Invoice"}, "unknown flag --tenat"},
		"two names":    {[]string{"Invoice", "Payment"}, "one model at a time"},
	} {
		t.Run(name, func(t *testing.T) {
			root := tenancyProject(t, "sqlite", "")
			if err := doMake("model", c.args...); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want one that says %q", err, c.want)
			}
			for _, rel := range []string{"data/invoice.go", "data/tenancy.go"} {
				if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
					t.Errorf("%s was written", rel)
				}
			}
		})
	}
}

// An app that named its tenant column gets models scoped by that column, and
// a table it listed already is not listed twice.
func TestMakeModelUsesTheAppsTenantColumn(t *testing.T) {
	root := tenancyProject(t, "sqlite", "")
	writeProjectFile(t, root, "data/tenancy.go", `package data

import "github.com/jimmitjoo/tjo/database"

var Tenancy = database.TenantScope{
	Column: "organization_id",
	Tables: []string{
		"projects",
		"invoices",
	},
}
`)
	src := readProjectFile(t, root, "bootstrap.go")
	writeProjectFile(t, root, "bootstrap.go", strings.Replace(src, "data.NewDB(pool, dbType)", "data.NewDB(pool, dbType).WithTenancy(data.Tenancy)", 1))

	if err := doMake("model", "Invoice"); err != nil {
		t.Fatal(err)
	}
	if got := tenancyTables(t, root); !slices.Equal(got, []string{"projects", "invoices"}) {
		t.Errorf("Tables = %v, want [projects invoices]", got)
	}
	if invoice := readProjectFile(t, root, "data/invoice.go"); !strings.Contains(invoice, `db:"organization_id,omitempty"`) || strings.Contains(invoice, "tenant_id") {
		t.Errorf("data/invoice.go is not scoped by organization_id:\n%s", invoice)
	}
	goBuildAndVet(t, root)
}

// A tenant-owned model needs a DB that scopes and a bootstrap that hands it
// the scope; without either its table would be queried unscoped, so make
// model stops before writing anything and says what to add.
func TestMakeModelTenantRefusesAnAppThatCannotScope(t *testing.T) {
	t.Run("data/db.go from before #171", func(t *testing.T) {
		root := tenancyProject(t, "sqlite", "")
		writeProjectFile(t, root, "data/db.go", `package data

import (
	"database/sql"

	"github.com/jimmitjoo/tjo/database"
)

type DB struct {
	pool    *sql.DB
	dialect database.Dialect
}

func NewDB(pool *sql.DB, databaseType string) DB {
	return DB{pool: pool, dialect: database.DialectFor(databaseType)}
}

func (db DB) Table(name string) *database.QueryBuilder {
	return database.NewQueryBuilder(db.pool).WithDialect(db.dialect).Table(name)
}
`)
		err := doMake("model", "Invoice", "--tenant")
		if err == nil || !strings.Contains(err.Error(), "WithTenancy") {
			t.Fatalf("err = %v, want one that names WithTenancy", err)
		}
		for _, rel := range []string{"data/invoice.go", "data/tenancy.go"} {
			if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
				t.Errorf("%s was written", rel)
			}
		}
	})
	t.Run("no data.NewDB in bootstrap.go", func(t *testing.T) {
		root := tenancyProject(t, "sqlite", "")
		writeProjectFile(t, root, "bootstrap.go", "package main\n\nfunc main() {}\n")
		err := doMake("model", "Invoice", "--tenant")
		if err == nil || !strings.Contains(err.Error(), ".WithTenancy(data.Tenancy)") {
			t.Fatalf("err = %v, want one that gives the line to add", err)
		}
		for _, rel := range []string{"data/invoice.go", "data/tenancy.go"} {
			if _, err := os.Stat(filepath.Join(root, rel)); err == nil {
				t.Errorf("%s was written", rel)
			}
		}
	})
}

// A model read from an existing table is a tenant's only if the table has
// the tenant column; one without it stops, unless --shared (#396, #171).
func TestMakeModelTenantFromAnExistingTable(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		if strings.HasSuffix(e.Name, "-foundrows") {
			return
		}
		dsn := e.DSN(t)
		db, err := sql.Open(e.Driver, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		for _, ddl := range []string{
			"CREATE TABLE notes (id INTEGER PRIMARY KEY, title VARCHAR(100) NOT NULL)",
			"CREATE TABLE tasks (id INTEGER PRIMARY KEY, tenant_id VARCHAR(191) NOT NULL, title VARCHAR(100) NOT NULL)",
		} {
			if _, err := db.Exec(ddl); err != nil {
				t.Fatal(err)
			}
		}
		dbType := map[string]string{"sqlite": "sqlite", "pgx": "postgres", "mysql": "mysql"}[e.Driver]
		root := tenancyProject(t, dbType, dsn)

		if err := doMake("model", "notes", "--tenant"); err == nil || !strings.Contains(err.Error(), "tenant_id") || !strings.Contains(err.Error(), "--shared") {
			t.Fatalf("err = %v, want a refusal that names tenant_id and --shared", err)
		}
		if _, err := os.Stat(filepath.Join(root, "data", "note.go")); err == nil {
			t.Error("data/note.go was written")
		}
		if err := doMake("model", "tasks", "--tenant"); err != nil {
			t.Fatal(err)
		}
		if task := readProjectFile(t, root, "data/task.go"); !strings.Contains(task, `db:"tenant_id,omitempty"`) || !strings.Contains(task, "delete(values, TaskTenantID)") {
			t.Errorf("data/task.go is not scoped:\n%s", task)
		}
		if err := doMake("model", "notes", "--shared"); err != nil {
			t.Fatal(err)
		}
		if got := tenancyTables(t, root); !slices.Equal(got, []string{"tasks"}) {
			t.Errorf("Tables = %v, want [tasks]", got)
		}
		goBuildAndVet(t, root)
	})
}

// main hands make everything after the subcommand, so the flags reach it.
func TestMakeArgsKeepTheFlags(t *testing.T) {
	sub, rest := makeArgs([]string{"tjo", "make", "model", "invoice", "--tenant"})
	if sub != "model" || !slices.Equal(rest, []string{"invoice", "--tenant"}) {
		t.Errorf("makeArgs = %q %v", sub, rest)
	}
	if sub, rest := makeArgs([]string{"tjo", "make"}); sub != "" || len(rest) != 0 {
		t.Errorf("makeArgs with no subcommand = %q %v", sub, rest)
	}
}
