package miniofilesystem

import (
	"context"
	"testing"

	"github.com/minio/minio-go/v7"
)

// removeRecorder records the options every RemoveObject was given.
type removeRecorder struct {
	MockMinioClient
	opts []minio.RemoveObjectOptions
}

func (r *removeRecorder) RemoveObject(ctx context.Context, bucket, object string, opts minio.RemoveObjectOptions) error {
	r.opts = append(r.opts, opts)
	return nil
}

// Delete asked for GovernanceBypass on every object, the explicit override of
// Object Lock retention, so with a key allowed to bypass (as admin keys are)
// an ordinary delete removed objects their owner had locked (#357). The S3
// driver never did.
func TestDeleteDoesNotBypassGovernanceRetention(t *testing.T) {
	client := &removeRecorder{}
	m := &Minio{Bucket: "records", Client: client}
	if err := m.Delete(context.Background(), []string{"2026/receipt-1.pdf", "2026/receipt-2.pdf"}); err != nil {
		t.Fatal(err)
	}
	if len(client.opts) != 2 {
		t.Fatalf("RemoveObject called %d times, want 2", len(client.opts))
	}
	for i, o := range client.opts {
		if o.GovernanceBypass {
			t.Errorf("delete %d asked to bypass governance retention", i+1)
		}
	}
}
