package docs_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// TestAllGuidesWithGoExamplesAreCompiled enforces issue #180: every guide in
// docs/*.md that contains Go code examples must be compiled against the real
// framework packages so examples cannot rot when APIs change.
//
// Guides already compiled by TestDocGoExamplesCompile (admin.md, extending.md,
// modules.md) are listed in coveredByExamplesTest; every other guide with ```go
// blocks is extracted directly from its Markdown file and built here via
// `go build -overlay`.
func TestAllGuidesWithGoExamplesAreCompiled(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("go tool not on PATH")
	}
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	coveredByExamplesTest := map[string]bool{
		"admin.md":     true,
		"extending.md": true,
		"modules.md":   true,
	}

	// Build virtual files extracted from every remaining guide with Go blocks.
	tmp := t.TempDir()
	overlay := map[string]string{}
	writeVirtual := func(relRepoPath, content string) {
		t.Helper()
		local := filepath.Join(tmp, filepath.FromSlash(relRepoPath))
		if err := os.MkdirAll(filepath.Dir(local), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(local, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		overlay[filepath.Join(repoRoot, filepath.FromSlash(relRepoPath))] = local
	}

	compiledBlocks := map[string]map[int]bool{}
	nthGoBlock := func(file string, nth int) string {
		t.Helper()
		blocks := extractFencedBlocks(t, file)
		seen := 0
		for _, b := range blocks {
			if b.lang != "go" {
				continue
			}
			seen++
			if seen == nth {
				if compiledBlocks[file] == nil {
					compiledBlocks[file] = map[int]bool{}
				}
				compiledBlocks[file][nth] = true
				return b.code
			}
		}
		t.Fatalf("%s: expected at least %d ```go blocks, found %d", file, nth, seen)
		return ""
	}

	coveredHere := map[string]bool{}
	mark := func(name string) { coveredHere[name] = true }

	// Standalone package guides compiled verbatim (minus only test-package suffix).
	mark("getting-started.md")
	writeVirtual("docs/guidecheck/gettingstarted/main.go", nthGoBlock("getting-started.md", 1)+"\nfunc main() { _ = registerRoutes }\n")
	writeVirtual("docs/guidecheck/gettingstarted_testpkg/health.go",
		strings.Replace(nthGoBlock("getting-started.md", 2), "package myapp_test", "package gettingstarted_testpkg", 1)+"\n")

	mark("cache.md")
	writeVirtual("docs/guidecheck/cacheguide/cache.go",
		nthGoBlock("cache.md", 1)+"\n\n"+nthGoBlock("cache.md", 2)+"\n\n"+nthGoBlock("cache.md", 3)+"\n")

	mark("jobs.md")
	writeVirtual("docs/guidecheck/jobsguide/jobs.go",
		nthGoBlock("jobs.md", 1)+"\n\n"+nthGoBlock("jobs.md", 2)+"\n\n"+nthGoBlock("jobs.md", 3)+"\n\n"+nthGoBlock("jobs.md", 4)+"\n")

	mark("query-builder.md")
	qbBlocks := extractFencedBlocks(t, "query-builder.md")
	var qbComplete string
	qbIdx := 0
	for _, b := range qbBlocks {
		if b.lang != "go" {
			continue
		}
		qbIdx++
		if strings.HasPrefix(strings.TrimSpace(b.code), "package main") {
			qbComplete = nthGoBlock("query-builder.md", qbIdx)
			break
		}
	}
	if qbComplete == "" {
		t.Fatal("query-builder.md: missing Complete Example package main block")
	}
	writeVirtual("docs/guidecheck/querybuilder/main.go", qbComplete+"\n")

	// Two sections among the clause snippets are whole examples, and are
	// compiled: cursor pagination (#394) and eager loading (#393). The cursor
	// block starts with a line of setup and then declares a handler, so the
	// setup goes in a function and the handler stays at the top level.
	qbBlockWith := func(needle string) int {
		n := 0
		for _, b := range qbBlocks {
			if b.lang != "go" {
				continue
			}
			n++
			if strings.Contains(b.code, needle) {
				return n
			}
		}
		t.Fatalf("query-builder.md: no go block contains %q", needle)
		return 0
	}
	qbCursorIdx := qbBlockWith("database.CursorPaginate(")
	qbEagerIdx := qbBlockWith("database.LoadMany(")
	cursorSetup, cursorHandler, ok := strings.Cut(nthGoBlock("query-builder.md", qbCursorIdx), "\nfunc posts(")
	if !ok {
		t.Fatal("query-builder.md: the CursorPaginate block no longer declares func posts")
	}
	writeVirtual("docs/guidecheck/qbsections/sections.go", `package qbsections

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/database"
)

type Post struct {
	ID          int64
	PublishedAt time.Time
	AuthorID    sql.NullInt64
	Comments    []*Comment
	Author      *User
}

type Comment struct {
	ID     int64
	PostID int64
}

type User struct {
	ID int64
}

var (
	cursors *database.Cursors
	db      *sql.DB
	dialect database.Dialect
)

func qb() *database.QueryBuilder { return database.NewQueryBuilder(db) }

func render(http.ResponseWriter, any) {}

func setup(app *tjo.Tjo) error {
	var err error
`+strings.Replace(cursorSetup, "cursors, err :=", "cursors, err =", 1)+`
	return err
}

func eager(ctx context.Context) ([]*Post, error) {
`+nthGoBlock("query-builder.md", qbEagerIdx)+`
	return posts, err
}

func posts(`+cursorHandler+"\n\nvar _ = errors.Is\n")

	// The ListSpec section after the Complete Example (#395).
	qbListSpecIdx := 0
	qbIdx = 0
	for _, b := range qbBlocks {
		if b.lang != "go" {
			continue
		}
		qbIdx++
		if strings.HasPrefix(strings.TrimSpace(b.code), "list := database.ListSpec{") {
			qbListSpecIdx = qbIdx
			break
		}
	}
	if qbListSpecIdx == 0 {
		t.Fatal("query-builder.md: missing ListSpec block")
	}
	writeVirtual("docs/guidecheck/guides/query_builder_listspec.go", `package guides

import (
	"net/http"

	"github.com/jimmitjoo/tjo/database"
)

func docQueryBuilderListSpec(db *database.QueryBuilder, r *http.Request) {
`+nthGoBlock("query-builder.md", qbListSpecIdx)+"\n_, _ = qb, err\n}\n")

	mark("testing-the-framework.md")
	writeVirtual("docs/guidecheck/testingframework/example.go",
		nthGoBlock("testing-the-framework.md", 1)+"\n\n"+nthGoBlock("testing-the-framework.md", 2)+"\n\nfunc IsValidEmail(string) bool { return true }\n")

	// Shared placeholder domain types for snippet-based guides.
	writeVirtual("docs/guidecheck/guides/types.go", `package guides

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/auth"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/tjotest"
)

type Order struct {
	ID      string
	Number  string
	Email   string
	Name    string
	Total   string
	OwnerID string
	Public  bool
}

type Post struct {
	ID int
}

type User struct {
	ID     string
	Email  string
	Phone  string
	Locale string
}

type Customer struct {
	ID       int
	StripeID string
	Name     string
	Email    string
	VIP      bool
}

type Invoice struct {
	ID int
}

type NewInvoice struct {
	Total int
}

type SocialProvider struct {
	Name string
}

type OrderPaid struct {
	OrderID string
}

type OrderMoved struct {
	ID   string
	From string
	To   string
}

type Product struct {
	ID          string
	Title       string
	Description string
	Category    string
	TaxCategory string
	Published   bool
}

type Contact struct {
	ID int
}

type Team struct {
	ID   int64
	Name string
}

type Line struct {
	Price money.Money
	Total money.Money
}

type Handlers struct {
	App    *tjo.Tjo
	Models struct {
		Users any
	}
}

func (*Handlers) UpdateOrder(http.ResponseWriter, *http.Request)   {}
func (*Handlers) Webhook(http.ResponseWriter, *http.Request)       {}
func (*Handlers) CreateInvoice(http.ResponseWriter, *http.Request) {}
func (*Handlers) SocialProviders() []SocialProvider                { return nil }
func (*Handlers) search(string) []Contact                          { return nil }

type Orders struct{}

type orderRepo struct{}

func (orderRepo) FindByID(context.Context, string) (Order, error) { return Order{}, nil }

type productRepo struct{}

func (productRepo) Find(context.Context, string) (Product, error) { return Product{}, nil }

type modelSet struct {
	Products productRepo
}

type eventListeners struct{}

func (eventListeners) OnOrderPaid(context.Context, OrderPaid) error { return nil }
func (eventListeners) Receipt(context.Context, OrderPaid) error     { return nil }

type appWrapper struct {
	App *tjo.Tjo
}

func initApplication() *appWrapper { return &appWrapper{} }

type dataAccounts struct {
	Users any
}

func (dataAccounts) ByEmail(context.Context, string) (auth.Account, error) {
	return nil, nil
}

type ValidationHandlers struct {
	App *tjo.Tjo
}

type dataNamespace struct{}

type factoriesNamespace struct {
	Customers *tjotest.Factory[Customer]
}

var (
	listeners eventListeners
	models    modelSet
	orders    orderRepo
	factories factoriesNamespace
	soldOut   bool
	order     Order
)

func requireShippingAddress(context.Context, *sql.Tx, string) error { return nil }
func pruneExpiredSessions(context.Context, *sql.DB) error           { return nil }
func sendDigest(context.Context) error                              { return nil }
func validateOrder(Order) error                                     { return nil }
func handleStripeEvent(context.Context, string, []byte) error       { return nil }
func requireAuth(next http.Handler) http.Handler                    { return next }
func createOrder(http.ResponseWriter, *http.Request)                {}

type tracedHandler struct {
	app *tjo.Tjo
}

func (*tracedHandler) processPayment(context.Context, Order) error { return nil }

type userDB struct{}

func (userDB) FindUser(context.Context, string) (*User, error) { return nil, nil }
`)

	// activity.md (all 4 blocks)
	mark("activity.md")
	writeVirtual("docs/guidecheck/guides/activity.go", `package guides

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"os"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/redact"
)

func docActivity(ctx context.Context, db *sql.DB, r chi.Router, userID func(*http.Request) string, order Order, before, after map[string]any, p string, myHandler slog.Handler) error {
`+nthGoBlock("activity.md", 1)+"\n"+
		nthGoBlock("activity.md", 2)+"\n{\n"+
		nthGoBlock("activity.md", 4)+"\n_ = log\n}\n"+
		nthGoBlock("activity.md", 3)+"\n}\n")

	// feature-flags.md (all 5 blocks)
	mark("feature-flags.md")
	ffBlock3 := strings.Replace(nthGoBlock("feature-flags.md", 3), "{ ... }", "{}", 1)
	writeVirtual("docs/guidecheck/guides/feature_flags.go", `package guides

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/flags"
	"github.com/jimmitjoo/tjo/jobs"
)

func docFeatureFlags(ctx context.Context, db *sql.DB, app *tjo.Tjo, r chi.Router, newCheckout, oldCheckout http.HandlerFunc, userID string, panel *admin.Panel) error {
`+nthGoBlock("feature-flags.md", 1)+"\n_ = err\n"+
		nthGoBlock("feature-flags.md", 2)+"\n"+
		ffBlock3+"\n"+
		nthGoBlock("feature-flags.md", 4)+"\n"+
		nthGoBlock("feature-flags.md", 5)+"\nreturn nil\n}\n")

	// gdpr.md: every block, each in a scope of its own inside one function
	// whose parameters are the guide's placeholders, with what it declares
	// used, so a block added to the guide is compiled without a line here.
	mark("gdpr.md")
	var gdprBody strings.Builder
	gdprDecl := regexp.MustCompile(`(?m)^(?:var +)?([A-Za-z_]\w*(?:, *[A-Za-z_]\w*)*) *(?::=|= )`)
	gdprBlocks := 0
	for _, b := range extractFencedBlocks(t, "gdpr.md") {
		if b.lang == "go" {
			gdprBlocks++
		}
	}
	for i := 1; i <= gdprBlocks; i++ {
		code := nthGoBlock("gdpr.md", i)
		gdprBody.WriteString("{\n" + code + "\n")
		for _, m := range gdprDecl.FindAllStringSubmatch(code, -1) {
			for _, name := range strings.Split(m[1], ",") {
				if name = strings.TrimSpace(name); name != "_" {
					gdprBody.WriteString("_ = " + name + "\n")
				}
			}
		}
		gdprBody.WriteString("}\n")
	}
	writeVirtual("docs/guidecheck/gdprguide/gdpr.go", `package gdprguide

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"strconv"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/activity"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/auth"
	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/notify"
)

var (
	_ = strconv.Itoa
	_ = jobs.DialectPostgres
)

type user struct{ Email string }

type users struct{}

func (users) Get(context.Context, string) (user, error) { return user{}, nil }

var models struct{ Users users }

type application struct{ App *tjo.Tjo }

func docGDPR(ctx context.Context, db *sql.DB, app *tjo.Tjo, a *application, w io.Writer, r *http.Request, userID string,
	registry *gdpr.Registry, consents *gdpr.Consents, notifier *notify.Notifier, panel *admin.Panel, log *activity.Log,
	resets *auth.SQLResetStore, identities *auth.SQLIdentityStore, orgs *auth.SQLOrganizationStore, passkeys *auth.SQLPasskeyStore) error {
`+gdprBody.String()+"return nil\n}\n")

	// multi-tenancy.md (all 6 blocks)
	mark("multi-tenancy.md")
	mtBlock2 := nthGoBlock("multi-tenancy.md", 2)
	mtDecls, mtQuery, _ := strings.Cut(mtBlock2, "\norders, err :=")
	// Block 4 shows two alternatives, each with its own err :=; the second
	// becomes an assignment so both compile in one scope.
	mtBlock4 := nthGoBlock("multi-tenancy.md", 4)
	if i := strings.LastIndex(mtBlock4, "err := "); i > strings.Index(mtBlock4, "err := ") {
		mtBlock4 = mtBlock4[:i] + "err = " + mtBlock4[i+len("err := "):]
	}
	writeVirtual("docs/guidecheck/guides/multi_tenancy.go", `package guides

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/auth"
	"github.com/jimmitjoo/tjo/cache/tenantcache"
	"github.com/jimmitjoo/tjo/database"
	"github.com/jimmitjoo/tjo/filesystems/tenantfs"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/tenant"
)

type Models struct {
	db      *sql.DB
	dialect database.Dialect
}

`+mtDecls+`

func docMultiTenancy(ctx context.Context, r chi.Router, orgs auth.OrganizationStore, accountID func(*http.Request) (string, bool), m *Models, app *tjo.Tjo, tx *sql.Tx, payload map[string]interface{}) {
`+nthGoBlock("multi-tenancy.md", 1)+"\n{\norders, err :="+mtQuery+"\n_, _ = orders, err\n}\n{\n"+
		nthGoBlock("multi-tenancy.md", 3)+"\n_, _, _ = total, n, err\n}\n{\n"+
		mtBlock4+"\n_ = err\n}\n{\n"+
		nthGoBlock("multi-tenancy.md", 5)+"\n_, _ = c, files\n}\n{\nvar db *sql.DB\nvar staff, members admin.Authorizer\n"+
		nthGoBlock("multi-tenancy.md", 6)+"\n_, _ = operators, backOffice\n}\n}\n")

	// authorization.md
	mark("authorization.md")
	writeVirtual("docs/guidecheck/guides/authorization.go", `package guides

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/auth"
	"github.com/jimmitjoo/tjo/authz"
)

func docAuthorization(app *tjo.Tjo, r chi.Router, orgStore auth.OrganizationStore, h *Handlers, w http.ResponseWriter, req *http.Request, post Post) {
`+nthGoBlock("authorization.md", 1)+"\n"+
		nthGoBlock("authorization.md", 2)+"\n"+
		nthGoBlock("authorization.md", 3)+"\n"+
		"func(r *http.Request) {\n"+nthGoBlock("authorization.md", 4)+"\n}(req)\n"+
		nthGoBlock("authorization.md", 5)+"\n_ = panel\n}\n")

	// configuration.md (all 6 blocks)
	mark("configuration.md")
	cfgBlock4 := strings.Replace(nthGoBlock("configuration.md", 4), "//go:embed views all:migrations\n", "", 1)
	cfgBlock5 := strings.Replace(nthGoBlock("configuration.md", 5), "func main()", "func docConfigMain()", 1)
	writeVirtual("docs/guidecheck/guides/configuration.go", `package guides

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/config"
	"github.com/jimmitjoo/tjo/security"
)

`+cfgBlock5+`

func docConfiguration(app *tjo.Tjo, r chi.Router, h *Handlers, rootPath string) {
`+nthGoBlock("configuration.md", 1)+"\n"+
		nthGoBlock("configuration.md", 2)+"\n"+
		nthGoBlock("configuration.md", 3)+"\n{\n"+
		cfgBlock4+"\n_, _ = app, err\n}\n"+
		nthGoBlock("configuration.md", 6)+"\n}\n")

	// events.md (all 3 blocks)
	mark("events.md")
	evBlock1 := strings.Replace(nthGoBlock("events.md", 1), "type OrderPaid struct", "type DocOrderPaid struct", 1)
	evBlock2 := strings.TrimPrefix(strings.TrimSpace(nthGoBlock("events.md", 2)), `import tjoevents "github.com/jimmitjoo/tjo/events"`)
	evBlock2 = strings.ReplaceAll(evBlock2, "events.OrderPaid", "OrderPaid")
	evBlock3 := strings.ReplaceAll(nthGoBlock("events.md", 3), "events.OrderPaid", "OrderPaid")
	writeVirtual("docs/guidecheck/guides/events.go", `package guides

import (
	"context"
	"database/sql"

	"github.com/jimmitjoo/tjo"
	tjoevents "github.com/jimmitjoo/tjo/events"
)

`+evBlock1+`

func docEvents(ctx context.Context, app *tjo.Tjo, db *sql.DB, id string) {
`+evBlock2+"\n_ = err\n{\n"+evBlock3+"\n_ = err\n}\n}\n")

	// filesystems.md
	mark("filesystems.md")
	writeVirtual("docs/guidecheck/guides/filesystems.go", `package guides

import (
	"context"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/filesystems/localfs"
	"github.com/jimmitjoo/tjo/filesystems/memfs"
)

func docFilesystems(ctx context.Context, app *tjo.Tjo) {
`+nthGoBlock("filesystems.md", 2)+"\n_ = err\n{\n"+
		nthGoBlock("filesystems.md", 1)+"\n_, _ = files, err\n}\n{\n"+
		nthGoBlock("filesystems.md", 3)+"\n_, _ = link, err\n}\n{\n"+
		nthGoBlock("filesystems.md", 4)+"\n_, _ = receipt, keys\n}\n}\n")

	// frontend.md
	mark("frontend.md")
	writeVirtual("docs/guidecheck/guides/frontend.go", `package guides

import (
	"maps"
	"net/http"
	"os"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/htmx"
	"github.com/jimmitjoo/tjo/security"
	"github.com/jimmitjoo/tjo/vite"
)

func docFrontend(app *tjo.Tjo, w http.ResponseWriter, c Contact) error {
`+stripLeadingImports(nthGoBlock("frontend.md", 1))+"\n"+
		nthGoBlock("frontend.md", 2)+"\n"+
		nthGoBlock("frontend.md", 4)+"\nreturn nil\n}\n\n"+
		nthGoBlock("frontend.md", 3)+"\n")

	// http-client.md
	mark("http-client.md")
	writeVirtual("docs/guidecheck/otelhttp/stub.go", `package otelhttp
import "net/http"
func NewTransport(base http.RoundTripper) http.RoundTripper { return base }
`)
	writeVirtual("docs/guidecheck/guides/httpclient.go", `package guides

import (
	"net/http"

	"github.com/jimmitjoo/tjo/docs/guidecheck/otelhttp"
	"github.com/jimmitjoo/tjo/httpclient"
)

func docHTTPClient() {
	{
`+nthGoBlock("http-client.md", 1)+"\n_, _ = res, err\n\t}\n\t{\n"+
		nthGoBlock("http-client.md", 2)+"\n_ = client\n\t}\n\t{\n"+
		nthGoBlock("http-client.md", 3)+"\n_, _ = client, reqs\n\t}\n}\n")

	// i18n.md (all 5 blocks)
	mark("i18n.md")
	i18nBlock1 := strings.Replace(nthGoBlock("i18n.md", 1), "//go:embed locales/*.json\n", "", 1)
	writeVirtual("docs/guidecheck/guides/i18n.go", `package guides

import (
	"context"
	"embed"
	"net/http"
	"time"

	"github.com/alexedwards/scs/v2"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/i18n"
	"golang.org/x/text/language"
)

func docI18n(ctx context.Context, app *tjo.Tjo, session *scs.SessionManager, t time.Time) {
`+i18nBlock1+"\n"+
		nthGoBlock("i18n.md", 2)+"\n"+
		nthGoBlock("i18n.md", 4)+"\n"+
		nthGoBlock("i18n.md", 5)+"\n}\n\n"+
		nthGoBlock("i18n.md", 3)+"\n")

	// idempotency.md
	mark("idempotency.md")
	writeVirtual("docs/guidecheck/guides/idempotency.go", `package guides

import (
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/api"
)

func docIdempotency(app *tjo.Tjo, r chi.Router) error {
`+nthGoBlock("idempotency.md", 1)+"\nreturn nil\n}\n")

	// images.md
	mark("images.md")
	writeVirtual("docs/guidecheck/guides/images.go", `package guides

import (
	"html/template"
	"io"
	"maps"
	"mime/multipart"
	"net/http"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/images"
)

func docImages(app *tjo.Tjo, disk filesystems.FS, r *http.Request, productID string, header *multipart.FileHeader, file io.Reader) error {
`+nthGoBlock("images.md", 1)+"\n_, _ = res, err\n"+
		nthGoBlock("images.md", 2)+"\nreturn nil\n}\n")

	// inventory.md (all 6 blocks)
	mark("inventory.md")
	invBlock3 := strings.Replace(nthGoBlock("inventory.md", 3), "err := store.ReleaseTx", "err = store.ReleaseTx", 1)
	writeVirtual("docs/guidecheck/guides/inventory.go", `package guides

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/jimmitjoo/tjo"
	tjoevents "github.com/jimmitjoo/tjo/events"
	"github.com/jimmitjoo/tjo/inventory"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/scheduler"
	"github.com/jimmitjoo/tjo/statemachine"
)

func docInventory(ctx context.Context, app *tjo.Tjo, db *sql.DB, order Order, orderID string) error {
`+nthGoBlock("inventory.md", 1)+"\n{\n"+
		nthGoBlock("inventory.md", 2)+"\n{\n"+
		invBlock3+"\n_ = err\n}\n}\n"+
		nthGoBlock("inventory.md", 4)+"\n"+
		nthGoBlock("inventory.md", 5)+"\n{\n"+
		nthGoBlock("inventory.md", 6)+"\n}\n}\n")

	// mail.md
	mark("mail.md")
	mailBlock1 := nthGoBlock("mail.md", 1)
	mailFunc, mailCall, _ := strings.Cut(mailBlock1, "\nerr := app.SendMail")
	writeVirtual("docs/guidecheck/guides/mail.go", `package guides

import (
	"context"
	"errors"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/email"
)

`+mailFunc+`

func docMail(ctx context.Context, app *tjo.Tjo, o Order) {
	err := app.SendMail`+mailCall+`
	_ = `+nthGoBlock("mail.md", 2)+`
`+nthGoBlock("mail.md", 3)+"\n"+
		nthGoBlock("mail.md", 4)+"\n}\n")

	// migrating-from-jet.md (block 3 is the current post-v0.17 stdlib html/template handler)
	mark("migrating-from-jet.md")
	writeVirtual("docs/guidecheck/guides/migrating_from_jet.go", `package guides

import "net/http"

`+nthGoBlock("migrating-from-jet.md", 3)+"\n")

	// money.md
	mark("money.md")
	writeVirtual("docs/guidecheck/guides/money.go", `package guides

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/jimmitjoo/tjo/i18n"
	"github.com/jimmitjoo/tjo/money"
)

func docMoney(ctx context.Context, db *sql.DB, r *http.Request, lines []Line, discount money.Money, id int) error {
`+stripLeadingImports(nthGoBlock("money.md", 1))+"\n_ = err\n{\n"+
		nthGoBlock("money.md", 2)+"\n}\n"+
		nthGoBlock("money.md", 3)+"\n_ = parts\n"+
		nthGoBlock("money.md", 4)+"\n_, _ = shares, err\n"+
		nthGoBlock("money.md", 5)+"\n{\n"+
		nthGoBlock("money.md", 6)+"\n_, _ = m, err\n}\nreturn nil\n}\n")

	// notifications.md
	mark("notifications.md")
	writeVirtual("docs/guidecheck/guides/notifications.go", `package guides

import (
	"context"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/notify"
)

`+nthGoBlock("notifications.md", 1)+`

func docNotifications(ctx context.Context, app *tjo.Tjo, user User) {
`+nthGoBlock("notifications.md", 2)+"\n_ = err\n{\n"+
		nthGoBlock("notifications.md", 3)+"\n_ = n\n}\n}\n")

	// openapi.md
	mark("openapi.md")
	oaBlock1 := nthGoBlock("openapi.md", 1)
	oaDecls, oaRoute, _ := strings.Cut(oaBlock1, "\nr.Method(")
	writeVirtual("docs/guidecheck/guides/openapi.go", `package guides

import (
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/api"
)

`+oaDecls+`

func docOpenAPI(app *tjo.Tjo, r, router, mux chi.Router, h *Handlers, ordersH *Orders, t *testing.T, request *http.Request, createInvoiceOp api.Op, apiInfo api.Info) {
	func(h *Orders) {
		r.Method(`+oaRoute+`
	}(ordersH)
`+nthGoBlock("openapi.md", 2)+"\n"+
		nthGoBlock("openapi.md", 3)+"\n_, _ = body, err\n"+
		nthGoBlock("openapi.md", 6)+"\n"+
		nthGoBlock("openapi.md", 7)+"\n"+
		nthGoBlock("openapi.md", 8)+"\n}\n")

	// opentelemetry.md
	mark("opentelemetry.md")
	otelBlock2 := strings.ReplaceAll(stripLeadingImports(nthGoBlock("opentelemetry.md", 2)), "func (h *Handler)", "func (h *tracedHandler)")
	otelBlock6 := strings.ReplaceAll(stripLeadingImports(nthGoBlock("opentelemetry.md", 6)), "func (h *Handler)", "func (h *tracedHandler)")
	writeVirtual("docs/guidecheck/guides/opentelemetry.go", `package guides

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/otel"
	"go.opentelemetry.io/otel/trace"
)

var (
	orderID = "ord_1"
	items   = []string{"a"}
	total   = 10.0
	userID  = "usr_1"
	itemID  = "itm_1"
)

`+otelBlock2+"\n\n"+otelBlock6+`

func docOpenTelemetry(ctx context.Context, app *tjo.Tjo, path string, db userDB, sqlDB *sql.DB, h *tracedHandler, r *http.Request) {
	var err error
`+stripLeadingImports(nthGoBlock("opentelemetry.md", 1))+"\n_ = err\n{\n"+
		nthGoBlock("opentelemetry.md", 3)+"\n_, _ = user, err\n}\n{\n"+
		nthGoBlock("opentelemetry.md", 4)+"\n_ = ctx\n}\n{\n"+
		"db := sqlDB\n"+stripLeadingImports(nthGoBlock("opentelemetry.md", 5))+"\n_, _, _ = rows, tx, err\n}\n{\n"+
		nthGoBlock("opentelemetry.md", 7)+"\n}\n"+
		nthGoBlock("opentelemetry.md", 8)+"\n"+
		nthGoBlock("opentelemetry.md", 9)+"\n_, _ = traceID, spanID\n}\n")

	// payments.md
	mark("payments.md")
	writeVirtual("docs/guidecheck/guides/payments.go", `package guides

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"

	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/payments"
	"github.com/jimmitjoo/tjo/webhook"
)

func docPayments(ctx context.Context, db *sql.DB, r chi.Router, inbound *webhook.Inbound, customer Customer, order Order, user User, team Team, persistedTeamNonce, paymentMethodIDFromClient, notifToken, cbToken string, certPEM, keyPEM, caPEM []byte) error {
`+nthGoBlock("payments.md", 1)+"\n"+
		nthGoBlock("payments.md", 2)+"\n"+
		nthGoBlock("payments.md", 3)+"\n"+
		nthGoBlock("payments.md", 4)+"\n_ = captured\n"+
		nthGoBlock("payments.md", 5)+"\n_ = refund\n"+
		nthGoBlock("payments.md", 6)+"\n_ = cusID\n"+
		nthGoBlock("payments.md", 7)+"\n_, _ = methods, err\n"+
		nthGoBlock("payments.md", 8)+"\n_ = klarna\n"+
		nthGoBlock("payments.md", 9)+"\n_, _ = swish, err\nreturn nil\n}\n")

	// pdf.md
	mark("pdf.md")
	writeVirtual("docs/guidecheck/guides/pdf.go", `package guides

import (
	"context"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/filesystems"
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/pdf"
)

func docPDF(ctx context.Context, app *tjo.Tjo, disk filesystems.FS, order Order) error {
`+nthGoBlock("pdf.md", 1)+"\n"+
		nthGoBlock("pdf.md", 2)+"\n_, _ = key, err\n"+
		nthGoBlock("pdf.md", 3)+"\n}\n")

	// realtime.md
	mark("realtime.md")
	writeVirtual("docs/guidecheck/guides/realtime.go", `package guides

import (
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/pubsub"
	"github.com/jimmitjoo/tjo/sse"
	"github.com/jimmitjoo/tjo/websocket"
)

func docRealtime(app *tjo.Tjo) {
`+nthGoBlock("realtime.md", 1)+"\n_, _ = broker, hub\n}\n")

	// scheduling.md
	mark("scheduling.md")
	writeVirtual("docs/guidecheck/guides/scheduling.go", `package guides

import (
	"context"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/admin"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/ops"
	"github.com/jimmitjoo/tjo/scheduler"
)

func docScheduling(app *tjo.Tjo, panel *admin.Panel, payload map[string]any) error {
`+nthGoBlock("scheduling.md", 1)+"\n"+
		nthGoBlock("scheduling.md", 2)+"\n"+
		nthGoBlock("scheduling.md", 3)+"\n"+
		nthGoBlock("scheduling.md", 4)+"\n"+
		nthGoBlock("scheduling.md", 5)+"\nreturn nil\n}\n")

	// search.md
	mark("search.md")
	writeVirtual("docs/guidecheck/guides/search.go", `package guides

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/events"
	"github.com/jimmitjoo/tjo/search"
)

func docSearch(ctx context.Context, app *tjo.Tjo, tx *sql.Tx, bus *events.Dispatcher, product Product) error {
`+nthGoBlock("search.md", 1)+"\n{\n"+
		nthGoBlock("search.md", 2)+"\n_, _ = drv, err\n}\n{\n"+
		nthGoBlock("search.md", 3)+"\n_, _ = res, err\n}\n"+
		nthGoBlock("search.md", 4)+"\nreturn nil\n}\n")

	// social-login.md
	mark("social-login.md")
	slBlock1 := strings.ReplaceAll(nthGoBlock("social-login.md", 1), "data.Accounts{Users: h.Models.Users}", "dataAccounts{Users: h.Models.Users}")
	writeVirtual("docs/guidecheck/guides/social_login.go", `package guides

import (
	"context"
	"database/sql"

	"github.com/jimmitjoo/tjo/auth"
)

func docSocialLogin(ctx context.Context, db *sql.DB, h *Handlers, identity *auth.Identity, currentlySignedIn string, account auth.Account, otherCredentials int) {
`+nthGoBlock("social-login.md", 2)+"\n"+
		slBlock1+"\n_ = err\n{\n"+
		nthGoBlock("social-login.md", 3)+"\n_ = err\n}\n}\n")

	// tax.md
	mark("tax.md")
	taxBlock1 := stripLeadingImports(nthGoBlock("tax.md", 1))
	taxBlock1 = strings.ReplaceAll(taxBlock1, "\nb.Gross", "\n_ = b.Gross")
	taxBlock1 = strings.ReplaceAll(taxBlock1, "\nb.VAT", "\n_ = b.VAT")
	taxBlock1 = strings.ReplaceAll(taxBlock1, "\nb.Rates", "\n_ = b.Rates")
	writeVirtual("docs/guidecheck/guides/tax.go", `package guides

import (
	"github.com/jimmitjoo/tjo/money"
	"github.com/jimmitjoo/tjo/tax"
)

func docTax(customerCountry string, product Product) {
`+taxBlock1+"\n_ = err\n"+
		nthGoBlock("tax.md", 2)+"\n_, _ = rate, err\n}\n")

	// testing.md
	mark("testing.md")
	testingBlock1 := strings.TrimSpace(nthGoBlock("testing.md", 1))
	testingBlock1 = strings.TrimPrefix(testingBlock1, "func TestCheckout(t *testing.T) {")
	testingBlock1 = strings.TrimSuffix(testingBlock1, "}")
	testingBlock1 = strings.ReplaceAll(testingBlock1, "events.OrderPaid", "OrderPaid")
	testingBlock2 := strings.ReplaceAll(nthGoBlock("testing.md", 2), "data.Customer", "Customer")
	testingBlock3 := strings.ReplaceAll(nthGoBlock("testing.md", 3), "data.Customer", "Customer")
	writeVirtual("docs/guidecheck/guides/testing_guide.go", `package guides

import (
	"fmt"
	"io/fs"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/jimmitjoo/tjo/tjotest"
)

`+testingBlock2+`

func docTesting(t *testing.T, app *tjotest.App, migrations fs.FS, h *Handlers) {
	func() {
`+testingBlock1+`
		_, _, _, _, _ = res, mails, texts, jobs, paid
	}()
`+testingBlock3+"\n_, _ = c, all\n"+
		nthGoBlock("testing.md", 4)+"\n_ = now\n}\n")

	// tls.md
	mark("tls.md")
	writeVirtual("docs/guidecheck/guides/tls.go", `package guides

import "github.com/jimmitjoo/tjo"

func docTLS(app *tjo.Tjo) {
`+nthGoBlock("tls.md", 1)+"\n"+
		nthGoBlock("tls.md", 2)+"\n}\n")

	// validation.md
	mark("validation.md")
	valBlock1 := nthGoBlock("validation.md", 1)
	valBlock1 = strings.Replace(valBlock1, "func (h *Handlers) Checkout", "func (h *ValidationHandlers) Checkout", 1)
	valBlock1 = strings.Replace(valBlock1, "// form is valid here", "_ = form", 1)
	writeVirtual("docs/guidecheck/guides/validation.go", `package guides

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/api"
	"github.com/jimmitjoo/tjo/validate"
)

`+valBlock1+`

func docValidation(app *tjo.Tjo, db *sql.DB, w http.ResponseWriter, err error) {
	var invalid validate.Errors
`+nthGoBlock("validation.md", 2)+"\n"+
		nthGoBlock("validation.md", 3)+"\n}\n")

	// inertia.md (all 2 blocks)
	mark("inertia.md")
	writeVirtual("docs/guidecheck/guides/inertia.go", `package guides

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"net/http"
	"os"

	"github.com/alexedwards/scs/v2"
	"github.com/go-chi/chi/v5"
	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/inertia"
	"github.com/jimmitjoo/tjo/vite"
)

type inertiaTaskHandlers struct{}

func (inertiaTaskHandlers) ListTasks(http.ResponseWriter, *http.Request)  {}
func (inertiaTaskHandlers) CreateTask(http.ResponseWriter, *http.Request) {}
func (inertiaTaskHandlers) DeleteTask(http.ResponseWriter, *http.Request) {}

func popSessionErrors(*scs.SessionManager, context.Context) map[string]string { return nil }

func docInertia(app *tjo.Tjo, r chi.Router, handlers inertiaTaskHandlers) error {
`+nthGoBlock("inertia.md", 1)+"\n"+
		nthGoBlock("inertia.md", 2)+"\nreturn nil\n}\n")

	// webhooks.md
	mark("webhooks.md")
	writeVirtual("docs/guidecheck/guides/webhooks.go", `package guides

import (
	"context"
	"database/sql"
	"os"
	"time"

	"github.com/jimmitjoo/tjo"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/scheduler"
	"github.com/jimmitjoo/tjo/webhook"
)

func docWebhooks(ctx context.Context, app *tjo.Tjo, dialect jobs.Dialect, tx *sql.Tx, tenantID, id string) error {
`+nthGoBlock("webhooks.md", 1)+"\n"+
		nthGoBlock("webhooks.md", 2)+"\n"+
		nthGoBlock("webhooks.md", 3)+"\n_ = err\nreturn nil\n}\n")

	// Explicit skip list for non-standalone Go fragments (removed legacy
	// "before" signatures, deliberate anti-patterns, single struct fields,
	// or ellipsis placeholders). Any other ```go block added to a guide must
	// be compiled above or the per-block guard below fails CI.
	skippedBlocks := map[string]map[int]string{
		"images.md": {
			3: "illustrative ellipsis placeholder images.WithVariants(...)",
		},
		"migrating-from-jet.md": {
			1: "signature comparison showing removed pre-v0.17 Jet Render.Page",
			2: "removed pre-v0.17 Jet VarMap handler (before migration)",
		},
		"openapi.md": {
			4: "deliberate anti-pattern (r.With(api.Describe(op)) does not work)",
			5: "bare struct field lines showing Response option variants",
		},
		"tls.md": {
			3: "single struct field fragment (already compiled in block 1)",
		},
	}
	// query-builder.md has 49 short query-builder clause illustrations and a
	// security fragment, followed by the full standalone Complete Example and
	// the ListSpec section. The cursor pagination and eager loading sections
	// among the snippets, the Complete Example and ListSpec are compiled
	// above. The count is fixed, so a new block before the Complete Example
	// fails here rather than being skipped without a word.
	const qbSnippets = 49
	qbCompleteIdx := qbBlockWith("package main")
	qbSecurityIdx := qbBlockWith("// This is safe - values are parameterized")
	qbCompiled := map[int]bool{qbCursorIdx: true, qbEagerIdx: true}
	qbSkips := make(map[int]string, qbSnippets+1)
	for i := 1; i < qbCompleteIdx; i++ {
		switch {
		case qbCompiled[i]:
		case i == qbSecurityIdx:
			qbSkips[i] = "security fragment whose lines are meant to fail (invalid table, column and operator)"
		default:
			qbSkips[i] = "short query-builder clause illustration (Complete Example in block " + strconv.Itoa(qbCompleteIdx) + " is compiled)"
		}
	}
	if n := len(qbSkips) - 1; n != qbSnippets {
		t.Fatalf("query-builder.md: %d clause snippets before the Complete Example, want %d: compile a new block above, or raise qbSnippets if it really is a one-line clause", n, qbSnippets)
	}
	skippedBlocks["query-builder.md"] = qbSkips

	// Guard: every docs/*.md file containing ```go code must be compiled by
	// either TestDocGoExamplesCompile or this test, and every ```go block in
	// guides covered here must be compiled or explicitly justified in skippedBlocks.
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var uncovered []string
	var uncoveredBlocks []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		blocks := extractFencedBlocks(t, e.Name())
		goCount := 0
		for _, b := range blocks {
			if b.lang == "go" {
				goCount++
			}
		}
		if goCount == 0 || coveredByExamplesTest[e.Name()] {
			continue
		}
		if !coveredHere[e.Name()] {
			uncovered = append(uncovered, e.Name())
			continue
		}
		for idx := 1; idx <= goCount; idx++ {
			if compiledBlocks[e.Name()][idx] {
				continue
			}
			if skippedBlocks[e.Name()][idx] != "" {
				continue
			}
			uncoveredBlocks = append(uncoveredBlocks, e.Name()+" block "+strconv.Itoa(idx))
		}
	}
	sort.Strings(uncovered)
	if len(uncovered) > 0 {
		t.Fatalf("guides with ```go examples not compiled by tests: %v", uncovered)
	}
	if len(uncoveredBlocks) > 0 {
		t.Fatalf("guide ```go blocks neither compiled nor explicitly skipped: %v", uncoveredBlocks)
	}

	overlayFile := filepath.Join(tmp, "overlay.json")
	payload, err := json.Marshal(struct {
		Replace map[string]string
	}{Replace: overlay})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overlayFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(gobin, "build", "-overlay", overlayFile,
		"./docs/guidecheck/gettingstarted",
		"./docs/guidecheck/gettingstarted_testpkg",
		"./docs/guidecheck/cacheguide",
		"./docs/guidecheck/jobsguide",
		"./docs/guidecheck/querybuilder",
		"./docs/guidecheck/qbsections",
		"./docs/guidecheck/testingframework",
		"./docs/guidecheck/guides",
		"./docs/guidecheck/gdprguide",
	)
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("guide Go examples failed to compile:\n%s", out)
	}
}
