// Package telemetry counts work per call without retaining caller data.
package telemetry

import (
	"context"
	"sync/atomic"
	"time"
)

type key struct{}
type Stats struct{ Attempts, Retries, Joined, WaitNS atomic.Int64 }

func Start(ctx context.Context) (context.Context, *Stats) {
	s := new(Stats)
	return context.WithValue(ctx, key{}, s), s
}
func get(ctx context.Context) *Stats { s, _ := ctx.Value(key{}).(*Stats); return s }
func Attempt(ctx context.Context) {
	if s := get(ctx); s != nil {
		s.Attempts.Add(1)
	}
}
func Retry(ctx context.Context) {
	if s := get(ctx); s != nil {
		s.Retries.Add(1)
	}
}
func Coalesced(ctx context.Context) {
	if s := get(ctx); s != nil {
		s.Joined.Add(1)
	}
}
func Wait(ctx context.Context, d time.Duration) {
	if s := get(ctx); s != nil {
		s.WaitNS.Add(int64(d))
	}
}
