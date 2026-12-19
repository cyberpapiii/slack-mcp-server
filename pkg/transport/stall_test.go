package transport

import (
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testStall = 150 * time.Millisecond

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func stallClient(next roundTripFunc) *http.Client {
	return &http.Client{Transport: stallTransport{next: next, stall: testStall}}
}

func TestStallTimeout(t *testing.T) {
	for _, phase := range []string{"headers", "body"} {
		t.Run(phase, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := stallClient(func(req *http.Request) (*http.Response, error) {
					ctx := req.Context()
					if phase == "headers" {
						<-ctx.Done()
						return nil, ctx.Err()
					}
					reader, writer := io.Pipe()
					go func() {
						<-ctx.Done()
						writer.CloseWithError(ctx.Err())
					}()
					return &http.Response{StatusCode: 200, Body: reader}, nil
				})
				start := time.Now()
				resp, err := client.Get("https://example.invalid")
				if phase == "body" {
					require.NoError(t, err)
					defer resp.Body.Close()
					_, err = io.ReadAll(resp.Body)
				}
				var netErr net.Error
				require.ErrorAs(t, err, &netErr)
				assert.True(t, netErr.Timeout())
				assert.ErrorContains(t, err, testStall.String())
				assert.Equal(t, testStall, time.Since(start))
			})
		})
	}
}

func slowBody() io.ReadCloser {
	reader, writer := io.Pipe()
	go func() {
		defer writer.Close()
		for range 6 {
			time.Sleep(testStall / 2)
			if _, err := io.WriteString(writer, "part"); err != nil {
				return
			}
		}
	}()
	return reader
}

func TestProgressInEitherDirectionExtendsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := stallClient(func(req *http.Request) (*http.Response, error) {
			defer req.Body.Close()
			data, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			assert.Equal(t, strings.Repeat("part", 6), string(data))
			if req.Context().Err() != nil {
				return nil, req.Context().Err()
			}
			reader := slowBody()
			go func() {
				<-req.Context().Done()
				reader.Close()
			}()
			return &http.Response{StatusCode: 200, Body: reader}, nil
		})
		resp, err := client.Post("https://example.invalid", "application/octet-stream", slowBody())
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		assert.Equal(t, strings.Repeat("part", 6), string(data))
	})
}
