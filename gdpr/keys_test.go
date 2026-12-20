package gdpr_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/internal/sqlkeys"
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
