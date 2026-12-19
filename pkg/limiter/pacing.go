package limiter

import (
	"context"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

const Retries = 2

// Each session owns a separate lane per method. Contended callers queue on
// slots, including retries, which re-enter at the back after a 429.
type Pacing map[string]*Lane

type Lane struct {
	bucket *rate.Limiter
	slots  chan struct{}
	mu     sync.Mutex
	until  time.Time
}

func NewLane(bucket *rate.Limiter) *Lane {
	return &Lane{bucket: bucket, slots: make(chan struct{}, 4)}
}

// Only known reads are eligible for automatic retries. A nil bucket still
// bounds concurrency and shares Slack's Retry-After across callers.
var reads = map[string]*rate.Limiter{
	"conversations.list":        Tier2,
	"conversations.replies":     ConversationsReplies,
	"conversations.history":     nil, // cap concurrency and honor 429s without delaying unread scans
	"search.messages":           SearchMessages,
	"assistant.search.context":  SearchMessages,
	"im.list":                   Tier2boost,
	"search.modules.channels":   Tier2boost,
	"saved.list":                Tier3,
	"client.userBoot":           nil,
	"client.counts":             nil,
	"activity.feed":             nil,
	"conversations.genericInfo": nil,
	"users.prefs.get":           nil,
	"drafts.list":               nil,
	"users/search":              nil,
}

func SlackPacing() Pacing {
	p := Pacing{}
	for method, policy := range reads {
		var bucket *rate.Limiter
		if policy != nil {
			bucket = rate.NewLimiter(policy.Limit(), policy.Burst())
		}
		p[method] = NewLane(bucket)
	}
	return p
}

func Paced[T any](ctx context.Context, pacing Pacing, method string, logger *zap.Logger, fn func() (T, error)) (T, error) {
	retries := 0
	if _, read := reads[method]; read {
		retries = Retries
	}
	return retry(ctx, pacing[method], retries, logger, fn)
}
