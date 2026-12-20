package gdpr_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/gdpr"
	"github.com/jimmitjoo/tjo/jobs"
)

// An app that names its own default queue runs only workers for that queue,
// so a request queued on "default" would wait for ever (#588).
func TestARequestGoesToTheManagersDefaultQueue(t *testing.T) {
	eachJobs(t, func(t *testing.T, s setup) {
		cfg := jobs.DefaultManagerConfig()
		cfg.DefaultQueue = "privacy"
		jm := jobs.NewJobManager(cfg)

		if _, err := s.jobs.Request(context.Background(), jm, gdpr.KindExport, "u1"); err != nil {
			t.Fatal(err)
		}

		stats := jm.GetQueueStats()
		if got := stats["privacy"].Size; got != 1 {
			t.Errorf("queue privacy holds %d jobs, want 1 (queues: %+v)", got, stats)
		}
		if _, ok := stats["default"]; ok {
			t.Errorf("the request made a queue named default (queues: %+v)", stats)
		}
	})
}
