package badgercache

import (
	"os"
	"testing"

	"github.com/dgraph-io/badger/v4"
)

var testBadgerCache Cache

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "badgercache")
	if err != nil {
		panic(err)
	}

	db, err := badger.Open(badger.DefaultOptions(dir).WithLogger(nil))
	if err != nil {
		panic(err)
	}
	testBadgerCache.Conn = db

	code := m.Run()
	db.Close()
	os.RemoveAll(dir)
	os.Exit(code)
}
