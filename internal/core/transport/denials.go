package transport

import (
	"sync"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/clock"
)

// Audit records of denied requests: denialBurst at once, then one every
// denialEvery. At that rate denials need months to fill the audit log.
const (
	denialBurst = 100
	denialEvery = time.Minute
)

// denialBudget bounds the audit records that denied requests cost, all
// peers together: a limit per uid would not hold, since one user may own
// many (subordinate uids). Without it, denials would push the records of
// actions out of the log, which keeps a bounded number of bytes.
type denialBudget struct {
	clock clock.Clock

	mu      sync.Mutex
	bucket  bucket
	skipped int // denials not recorded since the last one that was
}

func newDenialBudget(c clock.Clock) *denialBudget {
	return &denialBudget{clock: c, bucket: bucket{tokens: denialBurst, at: c.Now()}}
}

// take reports whether a denial may be recorded now and, if so, how many
// were not since the last one.
func (b *denialBudget) take() (skipped int, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bucket.refill(b.clock.Now(), denialBurst, 1/denialEvery.Seconds())
	if b.bucket.tokens < 1 {
		b.skipped++
		return 0, false
	}
	b.bucket.tokens--
	skipped, b.skipped = b.skipped, 0
	return skipped, true
}

// lost counts n denials whose record failed, for the next one recorded. The
// token stays spent: a busy audit log must not be tried more often.
func (b *denialBudget) lost(n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.skipped += n
}
