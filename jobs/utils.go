package jobs

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	mathrand "math/rand"
	"time"
)

func generateJobID() string {
	bytes := make([]byte, 12)
	if _, err := rand.Read(bytes); err != nil {
		return fmt.Sprintf("job_%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(bytes)
}

// calculateBackoffDelay is baseDelay doubled for every attempt after the
// first, at most maxDelay, plus up to a tenth of jitter.
//
// In integers, compared before shifting, so it saturates at the cap instead
// of overflowing. It used float64 and math.Pow and then mathrand.Int63n of a
// tenth of the result: at the 31st attempt 5s*2^30 overflowed to a negative
// Duration, and a zero cap or base made the tenth zero, and Int63n panics on
// both, after the handler and past its recover (#350). A cap of zero or less
// is the default cap, not "retry at once forever"; a base below zero is zero.
func calculateBackoffDelay(attempt int, baseDelay time.Duration, maxDelay time.Duration) time.Duration {
	if maxDelay <= 0 {
		maxDelay = DefaultRetryConfig().MaxDelay
	}
	baseDelay = max(baseDelay, 0)
	if attempt <= 0 {
		return min(baseDelay, maxDelay)
	}

	delay := maxDelay
	if shift := uint(attempt - 1); baseDelay <= maxDelay>>shift {
		delay = baseDelay << shift
	}
	if jitter := int64(delay / 10); jitter > 0 && delay <= math.MaxInt64-time.Duration(jitter) {
		delay += time.Duration(mathrand.Int63n(jitter))
	}
	return delay
}

func calculateNextRetryAt(attempt int, baseDelay time.Duration, maxDelay time.Duration) time.Time {
	delay := calculateBackoffDelay(attempt, baseDelay, maxDelay)
	return time.Now().Add(delay)
}

func getQueuePriority(priority Priority) int {
	switch priority {
	case PriorityCritical:
		return 1000
	case PriorityHigh:
		return 100
	case PriorityNormal:
		return 10
	case PriorityLow:
		return 1
	default:
		return 10
	}
}

func jsonMarshal(v interface{}) ([]byte, error) {
	if v == nil {
		return []byte("null"), nil
	}
	return json.Marshal(v)
}
