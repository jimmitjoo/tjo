package tjo

import (
	"io"

	"github.com/jimmitjoo/tjo/logging"
)

// createTestLogger creates a quiet structured logger for testing.
func createTestLogger() *logging.Logger {
	return logging.New(logging.Config{
		Level:      logging.InfoLevel,
		Writer:     io.Discard,
		Service:    "test",
		EnableJSON: true,
	})
}
