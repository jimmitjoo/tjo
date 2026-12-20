package database

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jimmitjoo/tjo/tenant"
)

// ErrNoTenant is returned, before any SQL runs, by a statement on a
// tenant-owned table when no tenant is in scope: not every tenant's rows.
var ErrNoTenant = errors.New("database: no tenant in scope for a tenant-owned table")

// ErrTenantMismatch is returned by an insert whose data names another tenant
// than the one in scope.
var ErrTenantMismatch = errors.New("database: the row names another tenant than the one in scope")

// ErrTenantColumn is returned by an update that sets the tenant column while
// scoped to a tenant: a row does not move to another tenant by accident.
var ErrTenantColumn = errors.New("database: an update scoped to a tenant cannot set the tenant column")

// TenantScope says which tables belong to a tenant, and by which column
// (#171). A table in Tables is owned by Column; Columns names tables owned by
// another column, and makes them tenant-owned without listing them twice.
type TenantScope struct {
	Column  string
	Tables  []string
	Columns map[string]string
}

// Validate reports why WithTenancy would refuse s for dialect d: a table or
// column that is not a valid identifier, or no table at all.
func (s TenantScope) Validate(d Dialect) error {
	_, err := newTenancy(d, s)
	return err
}

// ColumnFor is the tenant column of table, or "" when s owns no such table.
// It matches table as a scoped query does: without quotes, in any letter
// case, and by its last part when it is schema-qualified.
func (s TenantScope) ColumnFor(table string) string {
	t := &tenancy{owned: map[string]string{}}
	for _, name := range s.Tables {
		t.owned[normTable(name)] = s.Column
	}
	for name, column := range s.Columns {
		t.owned[normTable(name)] = column
	}
	return t.column(table)
}

// tenancy is a validated TenantScope, or the reason one was refused. It is
// never changed once made, so builders share it. A refused one travels with
// the builder like a valid one, so no builder made from it runs unscoped.
type tenancy struct {
	owned map[string]string // normalised table name -> column
	err   error             // why WithTenancy refused its TenantScope
}

// normTable is a table name without quotes, in lower case.
func normTable(name string) string {
	return strings.ToLower(strings.NewReplacer("`", "", `"`, "").Replace(name))
}

func newTenancy(d Dialect, s TenantScope) (*tenancy, error) {
	t := &tenancy{owned: map[string]string{}}
	add := func(table, column string) error {
		if !isValidIdentifierFor(d, table) {
			return fmt.Errorf("database: TenantScope: invalid table name %q", table)
		}
		if column == "" || !isValidIdentifierFor(d, column) || strings.Contains(column, ".") {
			return fmt.Errorf("database: TenantScope: invalid tenant column %q for table %q", column, table)
		}
		t.owned[normTable(table)] = column
		return nil
	}
	for _, table := range s.Tables {
		if err := add(table, s.Column); err != nil {
			return nil, err
		}
	}
	for table, column := range s.Columns {
		if err := add(table, column); err != nil {
			return nil, err
		}
	}
	if len(t.owned) == 0 {
		return nil, errors.New("database: TenantScope names no table")
	}
	return t, nil
}

// column is the tenant column of table, or "" for a table no tenant owns. A
// schema-qualified name matches its table too.
func (t *tenancy) column(table string) string {
	if t == nil {
		return ""
	}
	n := normTable(table)
	if c, ok := t.owned[n]; ok {
		return c
	}
	if i := strings.LastIndexByte(n, '.'); i >= 0 {
		return t.owned[n[i+1:]]
	}
	return ""
}

// tenantOverride is a statement's own scope, from ForTenant or AllTenants.
type tenantOverride struct {
	id     string
	all    bool
	reason string
}

// WithTenancy makes the tables in s tenant-owned for this builder and every
// builder made from it (Table, WithTx, Transaction, HasMany, BelongsTo). A
// statement on one of them is scoped to the tenant in its context, from
// tenant.With, and fails with ErrNoTenant without one. Set it on the builder
// the application makes for each query, never on one shared between
// requests: Table changes the builder it is called on.
func (qb *QueryBuilder) WithTenancy(s TenantScope) *QueryBuilder {
	t, err := newTenancy(qb.dialect, s)
	if err != nil {
		qb.err = err
		t = &tenancy{err: err}
	}
	qb.tenancy = t
	return qb
}

// ForTenant scopes this statement to id, whatever its context says.
func (qb *QueryBuilder) ForTenant(id string) *QueryBuilder {
	if !tenant.Valid(id) {
		qb.err = fmt.Errorf("database: ForTenant: invalid tenant ID %q", id)
		return qb
	}
	qb.override = &tenantOverride{id: id}
	return qb
}

// AllTenants lets this statement reach every tenant's rows, for work that is
// cross-tenant by nature. reason is required and is logged with every use.
// The next Table on this builder does not keep it.
func (qb *QueryBuilder) AllTenants(reason string) *QueryBuilder {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		qb.err = errors.New("database: AllTenants needs a reason")
		return qb
	}
	qb.override = &tenantOverride{all: true, reason: reason}
	return qb
}

// scopeMode is what a statement is scoped to.
type scopeMode struct {
	owned  bool   // the statement reaches a tenant-owned table
	id     string // the tenant, when scoped to one
	all    bool   // every tenant, by AllTenants or tenant.All
	reason string
}

// unionSide is qb's UNION side with qb's tenancy when it has none, so a side
// built without tenancy cannot reach around it.
func (qb *QueryBuilder) unionSide() *QueryBuilder {
	u := qb.unionQuery
	if u == nil || u.tenancy != nil || qb.tenancy == nil {
		return u
	}
	c := *u
	c.tenancy = qb.tenancy
	return &c
}

// ownsAny reports whether the statement reaches a tenant-owned table: its
// own, a joined one, or one in a UNION.
func (qb *QueryBuilder) ownsAny() bool {
	if qb.tenancy.column(qb.table) != "" {
		return true
	}
	for _, j := range qb.joins {
		if qb.tenancy.column(j.table) != "" {
			return true
		}
	}
	if u := qb.unionSide(); u != nil {
		return u.ownsAny()
	}
	return false
}

// tenancyErr is a refused tenancy anywhere in the statement.
func (qb *QueryBuilder) tenancyErr() error {
	for b := qb; b != nil; b = b.unionSide() {
		if b.tenancy != nil && b.tenancy.err != nil {
			return b.tenancy.err
		}
	}
	return nil
}

// mode is the statement's scope: its override, else its context's. It is
// the statement's, not its left side's: a builder without tenancy that
// UNIONs a tenant-owned side is scoped too.
func (qb *QueryBuilder) mode(ctx context.Context) (scopeMode, error) {
	if err := qb.tenancyErr(); err != nil {
		return scopeMode{}, err
	}
	if !qb.ownsAny() {
		return scopeMode{}, nil
	}
	m := scopeMode{owned: true}
	if o := qb.override; o != nil {
		m.id, m.all, m.reason = o.id, o.all, o.reason
	} else {
		m.id, m.all, m.reason = tenant.Scope(ctx)
	}
	if m.all {
		slog.Info("database: cross-tenant query", "table", qb.table, "reason", m.reason)
		return m, nil
	}
	if m.id == "" {
		return m, ErrNoTenant
	}
	return m, nil
}

// scoped is the statement to render for ctx: qb itself when nothing is
// tenant-owned or every tenant is in scope, otherwise a copy with the
// tenant's conditions.
func (qb *QueryBuilder) scoped(ctx context.Context) (*QueryBuilder, scopeMode, error) {
	if qb.err != nil {
		return nil, scopeMode{}, qb.err
	}
	m, err := qb.mode(ctx)
	if err != nil {
		return nil, m, err
	}
	if !m.owned || m.all {
		return qb, m, nil
	}
	return qb.withTenant(m.id), m, nil
}

// withTenant is a copy of qb scoped to id:
//   - its own table and any RIGHT or FULL joined table in the WHERE, with the
//     required conditions an OrWhere cannot widen: a RIGHT JOIN returns the
//     right table's rows whatever its ON says;
//   - an INNER or LEFT joined table in its ON, after the ON's own condition
//     in parentheses, so an OR in it cannot widen it and a LEFT JOIN keeps
//     its unmatched rows;
//   - the UNION side the same way.
func (qb *QueryBuilder) withTenant(id string) *QueryBuilder {
	c := qb.clone()
	if col := qb.tenancy.column(qb.table); col != "" {
		c.requiredConds = append(c.requiredConds, whereCondition{column: qb.table + "." + col, operator: "=", value: id, logic: "AND"})
	}
	c.joins = append([]joinClause(nil), qb.joins...)
	for i, j := range c.joins {
		col := qb.tenancy.column(j.table)
		if col == "" {
			continue
		}
		switch j.joinType {
		case "INNER", "LEFT":
			c.joins[i].on = "(" + j.on + ") AND " + j.table + "." + col + " = ?"
			c.joins[i].params = []interface{}{id}
		default:
			c.requiredConds = append(c.requiredConds, whereCondition{column: j.table + "." + col, operator: "=", value: id, logic: "AND"})
		}
	}
	if u := qb.unionSide(); u != nil && u.tenancy != nil && u.ownsAny() {
		c.unionQuery = u.withTenant(id)
	} else {
		c.unionQuery = u
	}
	return c
}

// tenantData is data for an insert into a tenant-owned table: a copy, never
// the caller's map, with the tenant's column set, or an error when data names
// another tenant. Across tenants the data must name one.
func (qb *QueryBuilder) tenantData(m scopeMode, data map[string]interface{}) (map[string]interface{}, error) {
	col := qb.tenancy.column(qb.table)
	if !m.owned || col == "" {
		return data, nil
	}
	// Every spelling of the column is checked: map order is random, so
	// checking the last one seen would pass a mismatch now and then.
	named := false
	for k, v := range data {
		if !strings.EqualFold(k, col) {
			continue
		}
		named = true
		switch {
		case m.all && (v == nil || fmt.Sprint(v) == ""):
			return nil, fmt.Errorf("%w: an insert across tenants must name %s", ErrNoTenant, col)
		case !m.all && (v == nil || fmt.Sprint(v) != m.id):
			return nil, ErrTenantMismatch
		}
	}
	if m.all && !named {
		return nil, fmt.Errorf("%w: an insert across tenants must name %s", ErrNoTenant, col)
	}
	if named {
		return data, nil
	}
	out := make(map[string]interface{}, len(data)+1)
	for k, v := range data {
		out[k] = v
	}
	out[col] = m.id
	return out, nil
}

// checkTenantUpdate refuses an update scoped to a tenant that sets the
// tenant column, in any letter case.
func (qb *QueryBuilder) checkTenantUpdate(m scopeMode, data map[string]interface{}) error {
	col := qb.tenancy.column(qb.table)
	if !m.owned || m.all || col == "" {
		return nil
	}
	for k := range data {
		if strings.EqualFold(k, col) {
			return ErrTenantColumn
		}
	}
	return nil
}
