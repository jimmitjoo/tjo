package badgercache

import (
	"os"
	"testing"

	"github.com/dgraph-io/badger/v4"
)

var testCache Cache

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "tjo_badger_test")
	if err != nil {
		panic(err)
	}

	db, err := badger.Open(badger.DefaultOptions(dir).WithLogger(nil))
	if err != nil {
		panic(err)
	}
	testCache.Conn = db

	code := m.Run()

	db.Close()
	os.RemoveAll(dir)
	os.Exit(code)
}
