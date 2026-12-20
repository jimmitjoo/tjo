package gdpr_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
	"github.com/jimmitjoo/tjo/internal/testdb"
	"github.com/jimmitjoo/tjo/jobs"
)

// On MySQL and MariaDB a request's keys are exact, as everywhere else: an id
// with a trailing space is not the request, and the table's key columns are
// in a NO PAD collation (#444).
func TestARequestIDWithATrailingSpaceIsNotTheRequest(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		ctx := context.Background()
		id, err := s.jobs.Request(ctx, s.q, gdpr.KindExport, "u1")
		if err != nil {
			t.Fatal(err)
		}
		if r, err := s.req.Get(ctx, id+" "); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("Get(%q) = %+v, %v; want sql.ErrNoRows", id+" ", r, err)
		}
		if s.dialect != jobs.DialectMySQL {
			return
		}
		if bad, err := sqlkeys.Inexact(ctx, s.db, "tjo_gdpr_requests", "id", "subject_id"); err != nil || len(bad) != 0 {
			t.Errorf("tjo_gdpr_requests has inexact keys %v (%v)", bad, err)
		}
	})
}

// One person's consent is not another's whose ID differs by a trailing space
// (#444).
func TestAConsentIsNotGivenForASubjectATrailingSpaceAway(t *testing.T) {
	testdb.ForEach(t, func(t *testing.T, e testdb.Engine) {
		ctx := context.Background()
		db := e.Open(t)
		c, err := gdpr.NewConsents(db, dialects[e.Kind])
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Migrate(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.Record(ctx, "u1", "marketing", 1, true, "banner"); err != nil {
			t.Fatal(err)
		}
		if given, err := c.Given(ctx, "u1 ", "marketing", 1); err != nil || given {
			t.Fatalf("Given(%q) = %v, %v; want false", "u1 ", given, err)
		}
		if e.Kind != testdb.KindMySQL {
			return
		}
		if bad, err := sqlkeys.Inexact(ctx, db, "tjo_consents", "subject_id", "purpose", "source"); err != nil || len(bad) != 0 {
			t.Errorf("tjo_consents has inexact keys %v (%v)", bad, err)
		}
	})
}
