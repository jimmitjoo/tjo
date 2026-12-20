package payments

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/jimmitjoo/tjo/internal/pglock"
	"github.com/jimmitjoo/tjo/internal/sqlerr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/jobs"
	"github.com/jimmitjoo/tjo/money"
)

const intentColumns = `id, provider, provider_id, provider_reference, idempotency_key, customer_id, reference, amount, currency, captured_amount, refunded_amount, reported_refunded_amount, confirm_attempted, capture_mode, status, client_secret, redirect_url, method_id, description, failure_code, failure_message, metadata, created_at, updated_at`

const refundColumns = `id, intent_id, provider, provider_refund_id, idempotency_key, amount, currency, reason, status, failure_message, provider_attempts, created_at, updated_at`

func (m *Manager) rebind(query string) string {
	if m.dialect != jobs.DialectPostgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			fmt.Fprintf(&b, "$%d", n)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

type ddlObject struct {
	name    string
	indexOn string
	ddl     string
}

// Migrate creates tjo_payment_intents, tjo_payment_refunds, tjo_payment_methods
// and their indexes when missing. It checks the database catalogue first so a
// rows-only production role starts cleanly once tables exist, and re-checks
// after an error so concurrent boots on a fresh database all succeed.
// paymentKeys are the MySQL key columns, as CREATE TABLE makes them: MODIFY
// restates a column whole, so each DEFAULT and NULL is here too.
var paymentKeys = func() []sqlkeys.Table {
	k := func(name string, size int) sqlkeys.Column { return sqlkeys.Column{Name: name, Size: size} }
	empty := func(name string) sqlkeys.Column { return sqlkeys.Column{Name: name, Size: 191, Default: "''"} }
	return []sqlkeys.Table{
		{Name: "tjo_payment_intents", Columns: []sqlkeys.Column{
			k("id", 191), k("provider", 64), k("provider_id", 191), empty("provider_reference"),
			k("idempotency_key", 191), empty("customer_id"), empty("reference"), empty("method_id")}},
		{Name: "tjo_payment_refunds", Columns: []sqlkeys.Column{
			k("id", 191), k("intent_id", 191), k("provider", 64),
			{Name: "provider_refund_id", Size: 191, Null: true}, k("idempotency_key", 191)}},
		{Name: "tjo_payment_methods", Columns: []sqlkeys.Column{
			k("id", 191), k("provider", 64), k("provider_method_id", 191), k("customer_id", 191)}},
	}
}()

func (m *Manager) Migrate(ctx context.Context) error {
	var objects []ddlObject
	var collation string

	switch m.dialect {
	case jobs.DialectPostgres:
		objects = []ddlObject{
			{
				name: "tjo_payment_intents",
				ddl: `CREATE TABLE tjo_payment_intents (
					id                       TEXT PRIMARY KEY,
					provider                 TEXT NOT NULL,
					provider_id              TEXT NOT NULL,
					provider_reference       TEXT NOT NULL DEFAULT '',
					idempotency_key          TEXT NOT NULL,
					customer_id              TEXT NOT NULL DEFAULT '',
					reference                TEXT NOT NULL DEFAULT '',
					amount                   BIGINT NOT NULL,
					currency                 CHAR(3) NOT NULL,
					captured_amount          BIGINT NOT NULL DEFAULT 0,
					refunded_amount          BIGINT NOT NULL DEFAULT 0,
					reported_refunded_amount BIGINT NOT NULL DEFAULT 0,
					confirm_attempted        INTEGER NOT NULL DEFAULT 0,
					capture_mode             TEXT NOT NULL,
					status                   TEXT NOT NULL,
					client_secret            TEXT NOT NULL DEFAULT '',
					redirect_url             TEXT NOT NULL DEFAULT '',
					method_id                TEXT NOT NULL DEFAULT '',
					description              TEXT NOT NULL DEFAULT '',
					failure_code             TEXT NOT NULL DEFAULT '',
					failure_message          TEXT NOT NULL DEFAULT '',
					metadata                 TEXT NOT NULL DEFAULT '{}',
					created_at               TIMESTAMPTZ NOT NULL,
					updated_at               TIMESTAMPTZ NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_intents_provider_uid",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_intents_provider_uid ON tjo_payment_intents (provider, provider_id)`,
			},
			{
				name:    "tjo_payment_intents_prov_ref_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_prov_ref_idx ON tjo_payment_intents (provider, provider_reference)`,
			},
			{
				name:    "tjo_payment_intents_idem_uid",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_intents_idem_uid ON tjo_payment_intents (provider, idempotency_key)`,
			},
			{
				name:    "tjo_payment_intents_customer_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_customer_idx ON tjo_payment_intents (customer_id, created_at)`,
			},
			{
				name:    "tjo_payment_intents_ref_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_ref_idx ON tjo_payment_intents (reference)`,
			},
			{
				name: "tjo_payment_refunds",
				ddl: `CREATE TABLE tjo_payment_refunds (
					id                 TEXT PRIMARY KEY,
					intent_id          TEXT NOT NULL,
					provider           TEXT NOT NULL,
					provider_refund_id TEXT,
					idempotency_key    TEXT NOT NULL,
					amount             BIGINT NOT NULL,
					currency           CHAR(3) NOT NULL,
					reason             TEXT NOT NULL DEFAULT '',
					status             TEXT NOT NULL,
					failure_message    TEXT NOT NULL DEFAULT '',
					provider_attempts  TEXT,
					created_at         TIMESTAMPTZ NOT NULL,
					updated_at         TIMESTAMPTZ NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_refunds_idem_uid",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_refunds_idem_uid ON tjo_payment_refunds (intent_id, idempotency_key)`,
			},
			{
				name:    "tjo_payment_refunds_prov_uid",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_refunds_prov_uid ON tjo_payment_refunds (provider, provider_refund_id)`,
			},
			{
				name:    "tjo_payment_refunds_intent_idx",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE INDEX tjo_payment_refunds_intent_idx ON tjo_payment_refunds (intent_id)`,
			},
			{
				name: "tjo_payment_methods",
				ddl: `CREATE TABLE tjo_payment_methods (
					id                 TEXT PRIMARY KEY,
					provider           TEXT NOT NULL,
					provider_method_id TEXT NOT NULL,
					customer_id        TEXT NOT NULL,
					type               TEXT NOT NULL DEFAULT '',
					brand              TEXT NOT NULL DEFAULT '',
					last4              TEXT NOT NULL DEFAULT '',
					exp_month          INTEGER NOT NULL DEFAULT 0,
					exp_year           INTEGER NOT NULL DEFAULT 0,
					created_at         TIMESTAMPTZ NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_methods_prov_uid",
				indexOn: "tjo_payment_methods",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_methods_prov_uid ON tjo_payment_methods (provider, provider_method_id)`,
			},
			{
				name:    "tjo_payment_methods_customer_idx",
				indexOn: "tjo_payment_methods",
				ddl:     `CREATE INDEX tjo_payment_methods_customer_idx ON tjo_payment_methods (customer_id)`,
			},
		}

	case jobs.DialectMySQL:
		// An exact collation on identifier and key columns prevents case-,
		// accent- or trailing-space-insensitive collisions (e.g. pi_AbC vs
		// pi_abc) on MySQL and MariaDB (#444).
		var err error
		if collation, err = sqlkeys.Collation(ctx, m.db); err != nil {
			return fmt.Errorf("payments: migrate: %w", err)
		}
		k64, k191 := sqlkeys.Type(collation, 64), sqlkeys.Type(collation, 191)
		objects = []ddlObject{
			{
				name: "tjo_payment_intents",
				ddl: `CREATE TABLE tjo_payment_intents (
					id                       ` + k191 + ` PRIMARY KEY,
					provider                 ` + k64 + ` NOT NULL,
					provider_id              ` + k191 + ` NOT NULL,
					provider_reference       ` + k191 + ` NOT NULL DEFAULT '',
					idempotency_key          ` + k191 + ` NOT NULL,
					customer_id              ` + k191 + ` NOT NULL DEFAULT '',
					reference                ` + k191 + ` NOT NULL DEFAULT '',
					amount                   BIGINT NOT NULL,
					currency                 CHAR(3) NOT NULL,
					captured_amount          BIGINT NOT NULL DEFAULT 0,
					refunded_amount          BIGINT NOT NULL DEFAULT 0,
					reported_refunded_amount BIGINT NOT NULL DEFAULT 0,
					confirm_attempted        TINYINT NOT NULL DEFAULT 0,
					capture_mode             VARCHAR(32) NOT NULL,
					status                   VARCHAR(32) NOT NULL,
					client_secret            TEXT NOT NULL,
					redirect_url             TEXT NOT NULL,
					method_id                ` + k191 + ` NOT NULL DEFAULT '',
					description              TEXT NOT NULL,
					failure_code             VARCHAR(128) NOT NULL DEFAULT '',
					failure_message          TEXT NOT NULL,
					metadata                 TEXT NOT NULL,
					created_at               DATETIME(6) NOT NULL,
					updated_at               DATETIME(6) NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_intents_provider_uid",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_intents_provider_uid ON tjo_payment_intents (provider, provider_id)`,
			},
			{
				name:    "tjo_payment_intents_prov_ref_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_prov_ref_idx ON tjo_payment_intents (provider, provider_reference)`,
			},
			{
				name:    "tjo_payment_intents_idem_uid",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_intents_idem_uid ON tjo_payment_intents (provider, idempotency_key)`,
			},
			{
				name:    "tjo_payment_intents_customer_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_customer_idx ON tjo_payment_intents (customer_id, created_at)`,
			},
			{
				name:    "tjo_payment_intents_ref_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_ref_idx ON tjo_payment_intents (reference)`,
			},
			{
				name: "tjo_payment_refunds",
				ddl: `CREATE TABLE tjo_payment_refunds (
					id                 ` + k191 + ` PRIMARY KEY,
					intent_id          ` + k191 + ` NOT NULL,
					provider           ` + k64 + ` NOT NULL,
					provider_refund_id ` + k191 + ` NULL,
					idempotency_key    ` + k191 + ` NOT NULL,
					amount             BIGINT NOT NULL,
					currency           CHAR(3) NOT NULL,
					reason             VARCHAR(191) NOT NULL DEFAULT '',
					status             VARCHAR(32) NOT NULL,
					failure_message    TEXT NOT NULL,
					provider_attempts  TEXT,
					created_at         DATETIME(6) NOT NULL,
					updated_at         DATETIME(6) NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_refunds_idem_uid",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_refunds_idem_uid ON tjo_payment_refunds (intent_id, idempotency_key)`,
			},
			{
				name:    "tjo_payment_refunds_prov_uid",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_refunds_prov_uid ON tjo_payment_refunds (provider, provider_refund_id)`,
			},
			{
				name:    "tjo_payment_refunds_intent_idx",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE INDEX tjo_payment_refunds_intent_idx ON tjo_payment_refunds (intent_id)`,
			},
			{
				name: "tjo_payment_methods",
				ddl: `CREATE TABLE tjo_payment_methods (
					id                 ` + k191 + ` PRIMARY KEY,
					provider           ` + k64 + ` NOT NULL,
					provider_method_id ` + k191 + ` NOT NULL,
					customer_id        ` + k191 + ` NOT NULL,
					type               VARCHAR(64) NOT NULL DEFAULT '',
					brand              VARCHAR(64) NOT NULL DEFAULT '',
					last4              VARCHAR(16) NOT NULL DEFAULT '',
					exp_month          INT NOT NULL DEFAULT 0,
					exp_year           INT NOT NULL DEFAULT 0,
					created_at         DATETIME(6) NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_methods_prov_uid",
				indexOn: "tjo_payment_methods",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_methods_prov_uid ON tjo_payment_methods (provider, provider_method_id)`,
			},
			{
				name:    "tjo_payment_methods_customer_idx",
				indexOn: "tjo_payment_methods",
				ddl:     `CREATE INDEX tjo_payment_methods_customer_idx ON tjo_payment_methods (customer_id)`,
			},
		}

	default: // SQLite
		objects = []ddlObject{
			{
				name: "tjo_payment_intents",
				ddl: `CREATE TABLE tjo_payment_intents (
					id                       TEXT PRIMARY KEY,
					provider                 TEXT NOT NULL,
					provider_id              TEXT NOT NULL,
					provider_reference       TEXT NOT NULL DEFAULT '',
					idempotency_key          TEXT NOT NULL,
					customer_id              TEXT NOT NULL DEFAULT '',
					reference                TEXT NOT NULL DEFAULT '',
					amount                   INTEGER NOT NULL,
					currency                 TEXT NOT NULL,
					captured_amount          INTEGER NOT NULL DEFAULT 0,
					refunded_amount          INTEGER NOT NULL DEFAULT 0,
					reported_refunded_amount INTEGER NOT NULL DEFAULT 0,
					confirm_attempted        INTEGER NOT NULL DEFAULT 0,
					capture_mode             TEXT NOT NULL,
					status                   TEXT NOT NULL,
					client_secret            TEXT NOT NULL DEFAULT '',
					redirect_url             TEXT NOT NULL DEFAULT '',
					method_id                TEXT NOT NULL DEFAULT '',
					description              TEXT NOT NULL DEFAULT '',
					failure_code             TEXT NOT NULL DEFAULT '',
					failure_message          TEXT NOT NULL DEFAULT '',
					metadata                 TEXT NOT NULL DEFAULT '{}',
					created_at               DATETIME NOT NULL,
					updated_at               DATETIME NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_intents_provider_uid",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_intents_provider_uid ON tjo_payment_intents (provider, provider_id)`,
			},
			{
				name:    "tjo_payment_intents_prov_ref_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_prov_ref_idx ON tjo_payment_intents (provider, provider_reference)`,
			},
			{
				name:    "tjo_payment_intents_idem_uid",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_intents_idem_uid ON tjo_payment_intents (provider, idempotency_key)`,
			},
			{
				name:    "tjo_payment_intents_customer_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_customer_idx ON tjo_payment_intents (customer_id, created_at)`,
			},
			{
				name:    "tjo_payment_intents_ref_idx",
				indexOn: "tjo_payment_intents",
				ddl:     `CREATE INDEX tjo_payment_intents_ref_idx ON tjo_payment_intents (reference)`,
			},
			{
				name: "tjo_payment_refunds",
				ddl: `CREATE TABLE tjo_payment_refunds (
					id                 TEXT PRIMARY KEY,
					intent_id          TEXT NOT NULL,
					provider           TEXT NOT NULL,
					provider_refund_id TEXT,
					idempotency_key    TEXT NOT NULL,
					amount             INTEGER NOT NULL,
					currency           TEXT NOT NULL,
					reason             TEXT NOT NULL DEFAULT '',
					status             TEXT NOT NULL,
					failure_message    TEXT NOT NULL DEFAULT '',
					provider_attempts  TEXT,
					created_at         DATETIME NOT NULL,
					updated_at         DATETIME NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_refunds_idem_uid",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_refunds_idem_uid ON tjo_payment_refunds (intent_id, idempotency_key)`,
			},
			{
				name:    "tjo_payment_refunds_prov_uid",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_refunds_prov_uid ON tjo_payment_refunds (provider, provider_refund_id)`,
			},
			{
				name:    "tjo_payment_refunds_intent_idx",
				indexOn: "tjo_payment_refunds",
				ddl:     `CREATE INDEX tjo_payment_refunds_intent_idx ON tjo_payment_refunds (intent_id)`,
			},
			{
				name: "tjo_payment_methods",
				ddl: `CREATE TABLE tjo_payment_methods (
					id                 TEXT PRIMARY KEY,
					provider           TEXT NOT NULL,
					provider_method_id TEXT NOT NULL,
					customer_id        TEXT NOT NULL,
					type               TEXT NOT NULL DEFAULT '',
					brand              TEXT NOT NULL DEFAULT '',
					last4              TEXT NOT NULL DEFAULT '',
					exp_month          INTEGER NOT NULL DEFAULT 0,
					exp_year           INTEGER NOT NULL DEFAULT 0,
					created_at         DATETIME NOT NULL
				)`,
			},
			{
				name:    "tjo_payment_methods_prov_uid",
				indexOn: "tjo_payment_methods",
				ddl:     `CREATE UNIQUE INDEX tjo_payment_methods_prov_uid ON tjo_payment_methods (provider, provider_method_id)`,
			},
			{
				name:    "tjo_payment_methods_customer_idx",
				indexOn: "tjo_payment_methods",
				ddl:     `CREATE INDEX tjo_payment_methods_customer_idx ON tjo_payment_methods (customer_id)`,
			},
		}
	}

	columns := []struct{ table, name, def string }{
		{"tjo_payment_intents", "confirm_attempted", "INTEGER NOT NULL DEFAULT 0"},
		{"tjo_payment_refunds", "provider_attempts", "TEXT"},
	}
	create := func(q pglock.Querier) error {
		for _, obj := range objects {
			// Looking and creating are tried again when they lose to another
			// instance's DDL: MySQL's 1213 (#508).
			if err := sqlerr.Ensure(ctx, q, obj.name, obj.ddl, func() (bool, error) { return m.objectExists(ctx, q, obj) }); err != nil {
				var look *sqlerr.LookError
				if errors.As(err, &look) {
					return fmt.Errorf("payments: check %s: %w", obj.name, look.Err)
				}
				return fmt.Errorf("payments: create %s: %w", obj.name, err)
			}
		}
		for _, c := range columns {
			if err := m.ensureColumn(ctx, q, c.table, c.name, c.def); err != nil {
				return err
			}
		}
		return nil
	}
	if m.dialect == jobs.DialectMySQL {
		if err := create(m.db); err != nil {
			return err
		}
		// Tables made before #444 are said how to convert, never converted.
		return sqlkeys.Advise(ctx, m.db, "payments", collation, paymentKeys...)
	}
	if m.dialect != jobs.DialectPostgres {
		return create(m.db)
	}
	// Looking again is not enough on PostgreSQL: the loser of the race failed
	// with 42710 and did not find the winner's table (#486). So what is
	// missing, a column added since included, is created one instance at a
	// time.
	return pglock.Ensure(ctx, m.db, pglock.PaymentsSchema, func(q pglock.Querier) bool {
		for _, obj := range objects {
			if ok, err := m.objectExists(ctx, q, obj); err != nil || !ok {
				return true
			}
		}
		for _, c := range columns {
			if ok, err := m.hasColumn(ctx, q, c.table, c.name); err != nil || !ok {
				return true
			}
		}
		return false
	}, create)
}

func (m *Manager) ensureColumn(ctx context.Context, q pglock.Querier, table, col, colDef string) error {
	// An upgrade on several instances at once races on the ALTER as on a
	// CREATE (#508).
	return sqlerr.Ensure(ctx, q, table+"."+col, fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, table, col, colDef),
		func() (bool, error) { return m.hasColumn(ctx, q, table, col) })
}

func (m *Manager) hasColumn(ctx context.Context, q pglock.Querier, table, col string) (bool, error) {
	var exists bool
	switch m.dialect {
	case jobs.DialectPostgres:
		var n int
		if err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1 AND column_name = $2`,
			table, col).Scan(&n); err != nil {
			return false, err
		}
		exists = n > 0
	case jobs.DialectMySQL:
		var n int
		if err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = ? AND column_name = ?`,
			table, col).Scan(&n); err != nil {
			return false, err
		}
		exists = n > 0
	default:
		rows, err := q.QueryContext(ctx, fmt.Sprintf(`PRAGMA table_info(%s)`, table))
		if err != nil {
			return false, err
		}
		defer rows.Close()
		for rows.Next() {
			var cid int
			var name, typ string
			var notNull int
			var dflt sql.NullString
			var pk int
			if err := rows.Scan(&cid, &name, &typ, &notNull, &dflt, &pk); err != nil {
				return false, err
			}
			if name == col {
				exists = true
			}
		}
		if err := rows.Err(); err != nil {
			return false, err
		}
	}
	return exists, nil
}

func (m *Manager) objectExists(ctx context.Context, q pglock.Querier, obj ddlObject) (bool, error) {
	var n int
	switch m.dialect {
	case jobs.DialectPostgres:
		if obj.indexOn == "" {
			err := q.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = $1`,
				obj.name).Scan(&n)
			return n > 0, err
		}
		err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM pg_indexes WHERE schemaname = current_schema() AND tablename = $1 AND indexname = $2`,
			obj.indexOn, obj.name).Scan(&n)
		return n > 0, err
	case jobs.DialectMySQL:
		if obj.indexOn == "" {
			err := q.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE() AND table_name = ?`,
				obj.name).Scan(&n)
			return n > 0, err
		}
		err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM information_schema.statistics WHERE table_schema = DATABASE() AND table_name = ? AND index_name = ?`,
			obj.indexOn, obj.name).Scan(&n)
		return n > 0, err
	default:
		kind := "table"
		if obj.indexOn != "" {
			kind = "index"
		}
		err := q.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM sqlite_master WHERE type = ? AND name = ?`,
			kind, obj.name).Scan(&n)
		return n > 0, err
	}
}

func (m *Manager) insertIntent(ctx context.Context, in *Intent) error {
	confirmAttempted := 0
	if in.confirmAttempted {
		confirmAttempted = 1
	}
	_, err := m.db.ExecContext(ctx, m.rebind(`
		INSERT INTO tjo_payment_intents
			(`+intentColumns+`)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		in.ID, in.Provider, in.ProviderID, in.ProviderReference, in.IdempotencyKey, in.CustomerID, in.Reference,
		in.Amount.Amount, in.Amount.Currency, in.CapturedAmount.Amount, in.RefundedAmount.Amount, confirmAttempted,
		string(in.CaptureMode), string(in.Status), in.ClientSecret, in.RedirectURL,
		in.MethodID, in.Description, in.FailureCode, in.FailureMessage,
		encodeMetadata(in.Metadata), in.CreatedAt, in.UpdatedAt,
	)
	return err
}

func (m *Manager) getIntentByIdempotencyKey(ctx context.Context, provider, key string) (*Intent, error) {
	return m.queryOneIntent(ctx,
		`SELECT `+intentColumns+` FROM tjo_payment_intents WHERE provider = ? AND idempotency_key = ?`,
		provider, key)
}

func (m *Manager) queryOneIntent(ctx context.Context, query string, args ...any) (*Intent, error) {
	row := m.db.QueryRowContext(ctx, m.rebind(query), args...)
	in, err := scanIntent(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return in, err
}

func (m *Manager) queryManyIntents(ctx context.Context, query string, args ...any) ([]Intent, error) {
	rows, err := m.db.QueryContext(ctx, m.rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Intent
	for rows.Next() {
		in, err := scanIntent(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *in)
	}
	return out, rows.Err()
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanIntent(s rowScanner) (*Intent, error) {
	var (
		in                                  Intent
		amt, capAmt, refAmt, reportedRefAmt int64
		confirmAttempted                    int
		currency, capMode, status           string
		metaJSON                            string
	)
	if err := s.Scan(
		&in.ID, &in.Provider, &in.ProviderID, &in.ProviderReference, &in.IdempotencyKey, &in.CustomerID, &in.Reference,
		&amt, &currency, &capAmt, &refAmt, &reportedRefAmt, &confirmAttempted, &capMode, &status,
		&in.ClientSecret, &in.RedirectURL, &in.MethodID, &in.Description,
		&in.FailureCode, &in.FailureMessage, &metaJSON, &in.CreatedAt, &in.UpdatedAt,
	); err != nil {
		return nil, err
	}
	_ = reportedRefAmt
	in.confirmAttempted = confirmAttempted != 0
	currency = strings.TrimSpace(currency)
	in.Amount = money.New(amt, currency)
	in.CapturedAmount = money.New(capAmt, currency)
	in.RefundedAmount = money.New(refAmt, currency)
	in.CaptureMode = CaptureMode(capMode)
	in.Status = Status(status)
	in.Metadata = decodeMetadata(metaJSON)
	return &in, nil
}

func encodeRefundAttempts(attempts []refundAttempt) string {
	if len(attempts) == 0 {
		return "[]"
	}
	b, err := json.Marshal(attempts)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func (m *Manager) decodeRefundAttempts(refundID string, raw sql.NullString) []refundAttempt {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var out []refundAttempt
	if err := json.Unmarshal([]byte(raw.String), &out); err != nil {
		if m != nil && m.logger != nil {
			m.logger.Warn("payments: ignoring corrupt provider_attempts JSON on refund row",
				"refund_id", refundID, "error", err)
		}
		return nil
	}
	return out
}

func (m *Manager) scanRefund(s rowScanner) (*Refund, error) {
	var (
		r                Refund
		provRefID        sql.NullString
		attemptsRaw      sql.NullString
		amt              int64
		currency, status string
	)
	if err := s.Scan(
		&r.ID, &r.IntentID, &r.Provider, &provRefID, &r.IdempotencyKey,
		&amt, &currency, &r.Reason, &status, &r.FailureMessage,
		&attemptsRaw, &r.CreatedAt, &r.UpdatedAt,
	); err != nil {
		return nil, err
	}
	r.ProviderRefundID = provRefID.String
	r.Amount = money.New(amt, strings.TrimSpace(currency))
	r.Status = RefundStatus(status)
	r.providerAttempts = m.decodeRefundAttempts(r.ID, attemptsRaw)
	return &r, nil
}

func (m *Manager) recordRefundAttempt(ctx context.Context, r *Refund, uuid string, at time.Time) error {
	for _, a := range r.providerAttempts {
		if a.ID == uuid {
			return nil
		}
	}
	updated := append(append([]refundAttempt(nil), r.providerAttempts...), refundAttempt{
		ID: uuid,
		At: at.UTC().UnixNano(),
	})
	encoded := encodeRefundAttempts(updated)
	if _, err := m.db.ExecContext(ctx, m.rebind(`
		UPDATE tjo_payment_refunds
		SET provider_attempts = ?, updated_at = ?
		WHERE id = ?`),
		encoded, at.UTC(), r.ID,
	); err != nil {
		return err
	}
	r.providerAttempts = updated
	return nil
}

func (m *Manager) getRefundByIdempotencyKey(ctx context.Context, intentID, key string) (*Refund, error) {
	row := m.db.QueryRowContext(ctx, m.rebind(`
		SELECT `+refundColumns+`
		FROM tjo_payment_refunds
		WHERE intent_id = ? AND idempotency_key = ?`), intentID, key)
	r, err := m.scanRefund(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (m *Manager) getRefundByIdempotencyKeyTx(ctx context.Context, tx *sql.Tx, intentID, key string) (*Refund, error) {
	row := tx.QueryRowContext(ctx, m.rebind(`
		SELECT `+refundColumns+`
		FROM tjo_payment_refunds
		WHERE intent_id = ? AND idempotency_key = ?`), intentID, key)
	r, err := m.scanRefund(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (m *Manager) getRefundByProviderID(ctx context.Context, provider, provRefundID string) (*Refund, error) {
	row := m.db.QueryRowContext(ctx, m.rebind(`
		SELECT `+refundColumns+`
		FROM tjo_payment_refunds
		WHERE provider = ? AND provider_refund_id = ?`), provider, provRefundID)
	r, err := m.scanRefund(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (m *Manager) getRefundByProviderIDTx(ctx context.Context, tx *sql.Tx, provider, provRefundID string) (*Refund, error) {
	row := tx.QueryRowContext(ctx, m.rebind(`
		SELECT `+refundColumns+`
		FROM tjo_payment_refunds
		WHERE provider = ? AND provider_refund_id = ?`), provider, provRefundID)
	r, err := m.scanRefund(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (m *Manager) getRefundByIDTx(ctx context.Context, tx *sql.Tx, id, intentID string) (*Refund, error) {
	row := tx.QueryRowContext(ctx, m.rebind(`
		SELECT `+refundColumns+`
		FROM tjo_payment_refunds
		WHERE id = ? AND intent_id = ?`), id, intentID)
	r, err := m.scanRefund(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// findRefundByProviderAttemptTx finds an unattached refund row (provider_refund_id
// IS NULL) whose persisted provider_attempts contains provRefundID. Filtering
// provider_refund_id IS NULL ensures that if two retry generations both executed
// at the provider, the second generation never collides with the row that already
// carries the first generation's provider_refund_id and instead inserts a distinct
// refund row so both payouts are accounted for.
func (m *Manager) findRefundByProviderAttemptTx(ctx context.Context, tx *sql.Tx, intentID, provRefundID string) (*Refund, error) {
	rows, err := tx.QueryContext(ctx, m.rebind(`
		SELECT `+refundColumns+`
		FROM tjo_payment_refunds
		WHERE intent_id = ? AND provider_refund_id IS NULL AND provider_attempts IS NOT NULL AND provider_attempts <> ''
		ORDER BY created_at ASC, id ASC`), intentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := m.scanRefund(rows)
		if err != nil {
			return nil, err
		}
		for _, a := range r.providerAttempts {
			if a.ID == provRefundID {
				return r, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return nil, ErrNotFound
}

func (m *Manager) findOrphanPendingRefundTx(ctx context.Context, tx *sql.Tx, intentID string, amount int64) (*Refund, error) {
	row := tx.QueryRowContext(ctx, m.rebind(`
		SELECT `+refundColumns+`
		FROM tjo_payment_refunds
		WHERE intent_id = ? AND provider_refund_id IS NULL AND status = 'pending' AND amount = ?
		ORDER BY created_at ASC, id ASC
		LIMIT 1`), intentID, amount)
	r, err := m.scanRefund(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

func (m *Manager) getMethod(ctx context.Context, id string) (*SavedMethod, error) {
	return m.queryOneMethod(ctx, `
		SELECT id, provider, provider_method_id, customer_id, type, brand, last4, exp_month, exp_year, created_at
		FROM tjo_payment_methods
		WHERE id = ?`, id)
}

func (m *Manager) getMethodByProviderID(ctx context.Context, provider, providerMethodID string) (*SavedMethod, error) {
	return m.queryOneMethod(ctx, `
		SELECT id, provider, provider_method_id, customer_id, type, brand, last4, exp_month, exp_year, created_at
		FROM tjo_payment_methods
		WHERE provider = ? AND provider_method_id = ?`, provider, providerMethodID)
}

func (m *Manager) queryOneMethod(ctx context.Context, query string, args ...any) (*SavedMethod, error) {
	var sm SavedMethod
	err := m.db.QueryRowContext(ctx, m.rebind(query), args...).Scan(
		&sm.ID, &sm.Provider, &sm.ProviderMethodID, &sm.CustomerID,
		&sm.Type, &sm.Brand, &sm.Last4, &sm.ExpMonth, &sm.ExpYear, &sm.CreatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &sm, nil
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var mysqlErr *mysql.MySQLError
	if errors.As(err, &mysqlErr) && mysqlErr.Number == 1062 {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") ||
		strings.Contains(msg, "duplicate key value violates unique constraint") ||
		strings.Contains(msg, "23505")
}
