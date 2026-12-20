package images_test

import (
	"context"
	"testing"

	"github.com/jimmitjoo/tjo/filesystems/memfs"
	"github.com/jimmitjoo/tjo/images"
	"github.com/jimmitjoo/tjo/jobs"
)

// Without WithQueue, a pipeline's jobs go to the job manager's default
// queue, which is the one its workers run (#588).
func TestAPipelineWithoutWithQueueUsesTheManagersDefaultQueue(t *testing.T) {
	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultQueue = "media"
	jm := jobs.NewJobManager(cfg)

	pipe, err := images.New(memfs.New(), jm, images.WithVariants(images.Variant{Name: "thumb", Width: 10, Format: images.FormatPNG}))
	if err != nil {
		t.Fatal(err)
	}
	if err := pipe.Enqueue(context.Background(), "uploads/a.png"); err != nil {
		t.Fatal(err)
	}

	stats := jm.GetQueueStats()
	if got := stats["media"].Size; got != 1 {
		t.Errorf("queue media holds %d jobs, want 1 (queues: %+v)", got, stats)
	}
	if _, ok := stats["default"]; ok {
		t.Errorf("the pipeline made a queue named default (queues: %+v)", stats)
	}
}

// WithQueue still wins over the manager's default.
func TestWithQueueStillPicksThePipelinesQueue(t *testing.T) {
	cfg := jobs.DefaultManagerConfig()
	cfg.DefaultQueue = "media"
	jm := jobs.NewJobManager(cfg)

	pipe, err := images.New(memfs.New(), jm, images.WithQueue("thumbs"), images.WithVariants(images.Variant{Name: "thumb", Width: 10, Format: images.FormatPNG}))
	if err != nil {
		t.Fatal(err)
	}
	if err := pipe.Enqueue(context.Background(), "uploads/a.png"); err != nil {
		t.Fatal(err)
	}
	if got := jm.GetQueueStats()["thumbs"].Size; got != 1 {
		t.Errorf("queue thumbs holds %d jobs, want 1", got)
	}
}
