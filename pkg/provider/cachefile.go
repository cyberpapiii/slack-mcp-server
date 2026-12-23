package provider

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
)

const defaultCacheTTL = 24 * time.Hour
const defaultMinRefreshInterval = 30 * time.Second

// Atomic rename via CreateTemp; unpredictable name avoids symlink races.
func atomicWriteFile(path string, data []byte, perm os.FileMode) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".cache_*.tmp")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmpPath)
		}
	}()

	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("writing temp file: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		return fmt.Errorf("setting file permissions: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("syncing temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("closing temp file: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("renaming temp file: %w", err)
	}
	return nil
}

func cacheScope(team, user string, mode CredentialMode) string {
	if team == "" || user == "" {
		return uuid.NewString()
	}
	sum := sha256.Sum256(fmt.Appendf(nil, "%q/%q/%d", team, user, mode))
	return fmt.Sprintf("%x", sum[:16])
}

func cachePath(cacheDir, scope, filename string) string {
	return filepath.Join(cacheDir, scope+"_"+filename)
}

// cacheConfig is the cache environment, read once by New. An empty path means
// the per-workspace, user and credential-mode file in the user cache directory.
type cacheConfig struct {
	usersPath          string        // SLACK_MCP_USERS_CACHE
	channelsPath       string        // SLACK_MCP_CHANNELS_CACHE
	ttl                time.Duration // SLACK_MCP_CACHE_TTL; 0 never expires
	minRefreshInterval time.Duration // SLACK_MCP_MIN_REFRESH_INTERVAL; 0 disables the limit
}

func cacheConfigFromEnv(logger *zap.Logger) cacheConfig {
	return cacheConfig{
		usersPath:          os.Getenv("SLACK_MCP_USERS_CACHE"),
		channelsPath:       os.Getenv("SLACK_MCP_CHANNELS_CACHE"),
		ttl:                envDuration("SLACK_MCP_CACHE_TTL", defaultCacheTTL, logger),
		minRefreshInterval: envDuration("SLACK_MCP_MIN_REFRESH_INTERVAL", defaultMinRefreshInterval, logger),
	}
}

// envDuration reads a Go duration or integer seconds. Unset means def; a
// negative or unparseable value is logged and means def too.
func envDuration(key string, def time.Duration, logger *zap.Logger) time.Duration {
	raw := os.Getenv(key)
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		secs, secsErr := strconv.ParseInt(raw, 10, 64)
		if secsErr != nil {
			logger.Warn(key+" is not a duration or a number of seconds; using the default",
				zap.String("value", raw), zap.Duration("default", def))
			return def
		}
		d = time.Duration(secs) * time.Second
	}
	if d < 0 {
		logger.Warn(key+" is negative; using the default", zap.String("value", raw), zap.Duration("default", def))
		return def
	}
	return d
}

// cacheFile is a cache on disk. FetchedAt is when Slack answered, which the
// file's modification time stops telling once something copies or restores it.
type cacheFile[T any] struct {
	FetchedAt time.Time `json:"fetched_at"`
	Items     []T       `json:"items"`
}

// loadCacheFile reads a cache file. ok is false when it is missing, corrupt or
// empty, so the caller refetches. Files from before fetched_at are a bare JSON
// list, dated by their modification time.
func loadCacheFile[T any](path string, logger *zap.Logger) (file cacheFile[T], ok bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return cacheFile[T]{}, false
	}
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && trimmed[0] == '[' {
		err = json.Unmarshal(data, &file.Items)
		if info, statErr := os.Stat(path); statErr == nil {
			file.FetchedAt = info.ModTime()
		}
	} else {
		err = json.Unmarshal(data, &file)
	}
	if err != nil {
		logger.Warn("Failed to unmarshal cache file, will refetch",
			zap.String("cache_file", path),
			zap.Error(err))
		return cacheFile[T]{}, false
	}
	if len(file.Items) == 0 {
		logger.Warn("Cache file contains zero entries, treating as cache miss",
			zap.String("cache_file", path))
		return cacheFile[T]{}, false
	}
	logger.Info("Loaded cache file",
		zap.Int("count", len(file.Items)),
		zap.Time("fetched_at", file.FetchedAt),
		zap.String("cache_file", path))
	return file, true
}

// fetchTime is when Slack answered with the snapshot in service; zero before
// there is one.
type fetchTime struct{ unixNano atomic.Int64 }

func (f *fetchTime) set(at time.Time) { f.unixNano.Store(at.UnixNano()) }

// expired reports whether the snapshot is older than ttl; a ttl of 0 never
// expires. A time still to come means the clock was wrong once, so it counts
// as expired too.
func (f *fetchTime) expired(ttl time.Duration) bool {
	age := time.Since(time.Unix(0, f.unixNano.Load()))
	return ttl > 0 && (age > ttl || age < 0)
}

// writeCacheFile persists items as compact JSON. Failures are logged rather
// than returned because the in-memory snapshot is already live.
func writeCacheFile[T any](path string, items []T, fetchedAt time.Time, logger *zap.Logger) {
	data, err := json.Marshal(cacheFile[T]{FetchedAt: fetchedAt, Items: items})
	if err != nil {
		logger.Error("Failed to marshal cache", zap.String("cache_file", path), zap.Error(err))
		return
	}
	if err := atomicWriteFile(path, data, 0600); err != nil {
		logger.Error("Failed to write cache file",
			zap.String("cache_file", path),
			zap.Error(err))
		return
	}
	logger.Debug("Wrote cache file",
		zap.Int("count", len(items)),
		zap.String("cache_file", path))
}
