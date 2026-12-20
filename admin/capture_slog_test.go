package admin

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"
)

// What captureSlog captures is the record's message and attributes, not the
// time it was logged. Tests search the capture for values that must not be
// logged, and the time's digits can spell one: a warning logged at
// hh:mm:07.25x read as the leaked cell "7.25", so
// TestTheUntypedWarningLogsNoCellValue failed about once in a thousand log
// lines (#431).
func TestCaptureSlogLeavesOutTheTime(t *testing.T) {
	logs := captureSlog(t)
	at := time.Date(2026, 12, 20, 2, 20, 7, 251_000_000, time.UTC)
	record := slog.NewRecord(at, slog.LevelWarn, "admin: a row cannot be read", 0)
	record.AddAttrs(slog.String("column", "published"))
	if err := slog.Default().Handler().Handle(context.Background(), record); err != nil {
		t.Fatal(err)
	}
	s := logs.String()
	if strings.Contains(s, "7.25") {
		t.Errorf("the capture holds the time, whose digits read as a logged value:\n%s", s)
	}
	if !strings.Contains(s, "column=published") {
		t.Errorf("the capture lost the record's attributes:\n%s", s)
	}
}
