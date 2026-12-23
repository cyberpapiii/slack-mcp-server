package limiter

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

// Retries is how many times a rate-limited read is tried again.
const Retries = 2

// Pacing is one session's lanes by method.
type Pacing map[string]*Lane

// Lane bounds the concurrent calls of one method. Contended callers queue on
// slots, including retries, which re-enter at the back after a 429.
type Lane struct {
	bucket *rate.Limiter
	slots  chan struct{}
	mu     sync.Mutex
	until  time.Time
}

func newLane(bucket *rate.Limiter) *Lane {
	return &Lane{bucket: bucket, slots: make(chan struct{}, 4)}
}

// policy is one read's token bucket: burst calls at once, then one every
// `every`. The zero policy has no bucket, so the read is not delayed; its lane
// still bounds concurrency and shares Slack's Retry-After across callers.
type policy struct {
	every time.Duration
	burst int
}

func (p policy) bucket() *rate.Limiter {
	if p.burst == 0 {
		return nil
	}
	return rate.NewLimiter(rate.Every(p.every), p.burst)
}

// reads is every Slack method that is paced and retried. A method missing here
// is treated as a write: one attempt, no pacing. Slack's Tier 2 is 20 calls a
// minute (one every 3s), Tier 3 is 50 (one every 1.2s).
var reads = map[string]policy{
	// Tier 2. Faster paging truncated the channel cache with 429s.
	"conversations.list": {every: 3 * time.Second, burst: 3},
	// Tier 3, shared by thread reads, activity_unreads' fan-out and
	// single-message fetches.
	"conversations.replies": {every: 1200 * time.Millisecond, burst: 8},
	// No bucket: a fixed delay would slow every unread scan.
	"conversations.history": {},
	// Tier 2, with a burst that covers an agent's usual run of queries. At a
	// burst of 3, 30% of field searches waited about 2.5s.
	"search.messages": {every: 3 * time.Second, burst: 10},
	// Paced like search.messages, for the same run of queries.
	"assistant.search.context": {every: 3 * time.Second, burst: 10},
	// Browser-session pagers behind the Enterprise channel cache, run faster
	// than Tier 2.
	"im.list":                 {every: 300 * time.Millisecond, burst: 5},
	"search.modules.channels": {every: 300 * time.Millisecond, burst: 5},
	// Tier 3 pagination.
	"saved.list": {every: 1200 * time.Millisecond, burst: 4},

	// No bucket: these are retried and share a cooldown, nothing more.
	"client.userBoot":             {},
	"client.counts":               {},
	"activity.feed":               {},
	"conversations.genericInfo":   {},
	"users.prefs.get":             {},
	"drafts.list":                 {},
	"users/search":                {},
	"canvases.getContent":         {},
	"canvases.sections.lookup":    {},
	"chat.scheduledMessages.list": {},
	"conversations.info":          {},
	"conversations.members":       {},
	"dnd.info":                    {},
	"emoji.list":                  {},
	"files.info":                  {},
	"files.list":                  {},
	"slackLists.items.info":       {},
	"slackLists.items.list":       {},
	"stars.list":                  {},
	"usergroups.list":             {},
	"usergroups.users.list":       {},
	"users.conversations":         {},
	"users.profile.get":           {},
}

// SlackPacing is a fresh set of lanes, one per read. Each session builds its
// own.
func SlackPacing() Pacing {
	p := Pacing{}
	for method, policy := range reads {
		p[method] = newLane(policy.bucket())
	}
	return p
}

// Paced runs fn as one call to method. It waits for the method's lane before
// each attempt; with none, only its own Retry-After holds it back. A read is
// retried up to Retries times after the Retry-After of a Slack rate limit; a
// write is never retried. Any other error returns at once. A non-nil logger
// records retries.
func Paced[T any](ctx context.Context, pacing Pacing, method string, logger *zap.Logger, fn func() (T, error)) (T, error) {
	retries := 0
	if _, read := reads[method]; read {
		retries = Retries
	}
	return retry(ctx, pacing[method], retries, logger, fn)
}
