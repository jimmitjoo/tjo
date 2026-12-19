package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jimmitjoo/tjo/internal/sqlerr"
)

// linkConcurrently runs n LinkIdentity calls at once, the i-th linking
// account(i) to identity(i), and returns their errors.
func linkConcurrently(t *testing.T, s *SQLIdentityStore, n int, account func(int) string, identity func(int) *Identity) []error {
	t.Helper()
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = s.LinkIdentity(context.Background(), account(i), identity(i))
		}(i)
	}
	close(start)
	wg.Wait()
	var failed []error
	for _, err := range errs {
		if err != nil {
			failed = append(failed, err)
		}
	}
	return failed
}

func identityStore(t *testing.T, d authDB) *SQLIdentityStore {
	t.Helper()
	var db *sql.DB
	if d.name == "sqlite" {
		// As OpenDB opens SQLite: a writer waits for the lock, and a pool.
		var err error
		db, err = sql.Open("sqlite", filepath.Join(t.TempDir(), "identities.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
	} else {
		db = d.open(t, 0)
	}
	s := NewSQLIdentityStore(db, d.dialect)
	if err := s.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s
}

// The first social sign-in of many users at once: every link is new, so on
// InnoDB the deletes before the insert find nothing and take gap locks, and
// the inserts into those gaps deadlocked (1213), 15 of 16 (#377).
func TestConcurrentFirstLinksAllSucceed(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		s := identityStore(t, d)
		// The deadlock is avoided, not retried around: READ COMMITTED takes no
		// gap locks for the deletes that find nothing.
		var mu sync.Mutex
		var deadlocks []error
		onLinkRetry = func(err error) {
			if sqlerr.Transient(err) {
				mu.Lock()
				deadlocks = append(deadlocks, err)
				mu.Unlock()
			}
		}
		t.Cleanup(func() { onLinkRetry = nil })
		const n = 16
		failed := linkConcurrently(t, s, n,
			func(i int) string { return fmt.Sprintf("acct-%02d", i) },
			func(i int) *Identity { return &Identity{Provider: "google", Subject: fmt.Sprintf("sub-%02d", i)} })
		if len(failed) > 0 {
			t.Fatalf("%d of %d concurrent first links failed, first: %v", len(failed), n, failed[0])
		}
		if len(deadlocks) > 0 {
			t.Errorf("%d first links hit a transient error and were retried, first: %v", len(deadlocks), deadlocks[0])
		}
		for i := 0; i < n; i++ {
			ids, err := s.IdentitiesFor(context.Background(), fmt.Sprintf("acct-%02d", i))
			if err != nil {
				t.Fatal(err)
			}
			if len(ids) != 1 || ids[0].Subject != fmt.Sprintf("sub-%02d", i) {
				t.Errorf("acct-%02d has %+v, want its one google identity", i, ids)
			}
		}
	})
}

// One subject linked to several accounts at once ends as it would one after
// another: every call succeeds, and the subject belongs to exactly one of
// the accounts, the others keep no google identity.
func TestConcurrentLinksOfOneSubjectLeaveOneOwner(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		s := identityStore(t, d)
		const n = 8
		failed := linkConcurrently(t, s, n,
			func(i int) string { return fmt.Sprintf("acct-%02d", i) },
			func(int) *Identity { return &Identity{Provider: "google", Subject: "shared"} })
		if len(failed) > 0 {
			t.Fatalf("%d of %d concurrent links of one subject failed, first: %v", len(failed), n, failed[0])
		}
		owners := 0
		for i := 0; i < n; i++ {
			ids, err := s.IdentitiesFor(context.Background(), fmt.Sprintf("acct-%02d", i))
			if err != nil {
				t.Fatal(err)
			}
			owners += len(ids)
		}
		if owners != 1 {
			t.Errorf("the subject is linked %d times, want once", owners)
		}
	})
}

// A double-submitted OAuth callback links the same account to the same
// subject twice at once: both calls succeed, and one row is left.
func TestConcurrentRepeatsOfOneLinkLeaveOneRow(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		s := identityStore(t, d)
		const n = 8
		failed := linkConcurrently(t, s, n,
			func(int) string { return "acct-1" },
			func(int) *Identity { return &Identity{Provider: "google", Subject: "sub-1"} })
		if len(failed) > 0 {
			t.Fatalf("%d of %d repeats of one link failed, first: %v", len(failed), n, failed[0])
		}
		ids, err := s.IdentitiesFor(context.Background(), "acct-1")
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 {
			t.Errorf("acct-1 has %d identities, want 1", len(ids))
		}
	})
}

// Only a deadlock or a key taken meanwhile is tried again: a missing table
// comes back as it is, and a cancelled context is not waited out.
func TestLinkIdentityDoesNotRetryOtherErrors(t *testing.T) {
	eachAuthDatabase(t, func(t *testing.T, d authDB) {
		s := identityStore(t, d).WithTable("tjo_identities_missing")
		err := s.LinkIdentity(context.Background(), "acct-1", &Identity{Provider: "google", Subject: "sub-1"})
		if err == nil {
			t.Fatal("linking into a missing table succeeded")
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err = identityStore(t, d).LinkIdentity(ctx, "acct-1", &Identity{Provider: "google", Subject: "sub-1"})
		if !errors.Is(err, context.Canceled) {
			t.Errorf("a link with a cancelled context = %v, want context.Canceled", err)
		}
	})
}
