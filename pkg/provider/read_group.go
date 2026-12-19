package provider

import (
	"context"
	"errors"
	"sync"

	clone "github.com/huandu/go-clone/generic"

	"github.com/korotovsky/slack-mcp-server/pkg/limiter"
	"github.com/korotovsky/slack-mcp-server/pkg/telemetry"
	"github.com/slack-go/slack"
)

// Groups live on one session. The client pointer distinguishes OAuth
// replacements even while a prior generation still has HTTP calls in flight.
type readKey[K comparable] struct {
	client *slack.Client
	params K
}

type readGroup[K comparable, T any] struct {
	mu     sync.Mutex
	active map[readKey[K]]*flight[T]
}

type flight[T any] struct {
	done       chan struct{}
	cancel     context.CancelFunc
	waiters    int
	shared     bool
	value      T
	err        error
	panicValue any
}

var errReadRotated = errors.New("read client replaced before dispatch")

func (g *readGroup[K, T]) do(ctx context.Context, c *WebClient, method string, params K, call func(context.Context, *slack.Client) (T, error)) (T, error) {
	for {
		result, err := g.join(ctx, c, method, params, call)
		if err != errReadRotated {
			return result, err
		}
		// Rejoin outside the lane, where a newer caller may already be waiting.
	}
}

// A caller owns only its wait. Dropping the final waiter cancels the
// underlying request and removes it before another caller can join it.
func (g *readGroup[K, T]) join(ctx context.Context, c *WebClient, method string, params K, call func(context.Context, *slack.Client) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	key := readKey[K]{c.resolve(), params}
	g.mu.Lock()
	if g.active == nil {
		g.active = make(map[readKey[K]]*flight[T])
	}
	f := g.active[key]
	if f == nil {
		work, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &flight[T]{done: make(chan struct{}), cancel: cancel}
		g.active[key] = f
		go func() {
			defer func() {
				f.panicValue = recover()
				cancel()
				g.mu.Lock()
				if g.active[key] == f {
					delete(g.active, key)
				}
				close(f.done)
				g.mu.Unlock()
			}()
			f.value, f.err = limiter.Paced(work, c.client.pacing, method, nil, func() (T, error) {
				if c.resolve() != key.client {
					return zero, errReadRotated
				}
				return call(work, key.client)
			})
		}()
	} else {
		telemetry.Coalesced(ctx)
		f.shared = true
	}
	f.waiters++
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		g.mu.Lock()
		f.waiters--
		if f.waiters == 0 && g.active[key] == f {
			delete(g.active, key)
			f.cancel()
		}
		g.mu.Unlock()
		return zero, ctx.Err()
	case <-f.done:
		if f.panicValue != nil {
			panic(f.panicValue)
		}
		if f.shared && f.err == nil {
			return clone.Clone(f.value), nil
		}
		return f.value, f.err
	}
}
