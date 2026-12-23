package handler

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
)

type failingUsers struct {
	fakeSlack
	err     error
	singles int
}

func (f *failingUsers) PatchUsers(context.Context, []string) error { return f.err }

func (f *failingUsers) PatchUser(context.Context, string) (*slack.User, error) {
	f.singles++
	return nil, f.err
}

// Names are a courtesy: a rate limit on them must not become more calls into
// the same limit while the messages wait.
func TestUnitARateLimitOnNamesIsNotFollowedByMoreLookups(t *testing.T) {
	for _, tc := range []struct {
		err     error
		singles int
	}{
		{fmt.Errorf("users.info: %w", &slack.RateLimitedError{}), 0},
		{errors.New("bad batch"), 2},
	} {
		source := &failingUsers{err: tc.err}
		pipeline := source.pipeline()
		pipeline.source = source
		resolver := pipeline.newUserResolver(t.Context())
		resolver.prefetch([]string{"U1", "U2"})
		assert.Equal(t, "U1", resolver.label("U1"))
		assert.Equal(t, "U2", resolver.label("U2"))
		assert.Equal(t, tc.singles, source.singles, "%v", tc.err)
	}
}
