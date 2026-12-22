package ratelimit

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/redis/go-redis/v9/logging"
	"github.com/redis/go-redis/v9/maintnotifications"
)

const (
	keyPrefix = "go-api:limit:"
	// keyHashLength is how many hex characters of the SHA-256 of a key are kept: 128 bits.
	keyHashLength = 32
	// redisTimeout bounds a whole call, and each network step of it.
	redisTimeout = 250 * time.Millisecond
)

// takeScript checks all buckets and takes one token of each, or of none. The value of a key is the
// time in µs when its bucket is full again; the key ends by itself at that time. The clock is the one
// of Redis, so replicas with different clocks agree. The answer is {0, 0}, or the longest wait in µs
// and the position of its limit.
//
// The keys of one call can be in different slots, so this needs a single Redis, not a cluster.
var takeScript = redis.NewScript(`
-- KEYS[i]: a bucket. ARGV[2i-1], ARGV[2i]: the refill time of one token and of the whole bucket, in µs.
local t = redis.call('TIME')
local now = t[1] * 1000000 + t[2]
local wait, refused, full = 0, 0, {}
for i, key in ipairs(KEYS) do
  full[i] = math.max(tonumber(redis.call('GET', key) or now), now) + ARGV[2 * i - 1]
  local w = full[i] - now - ARGV[2 * i]
  if w > wait then wait, refused = w, i end
end
if wait > 0 then return {wait, refused} end
for i, key in ipairs(KEYS) do
  -- Not tostring: it keeps only 14 digits.
  redis.call('SET', key, string.format('%.0f', full[i]), 'PX', math.ceil((full[i] - now) / 1000))
end
return {0, 0}
`)

// Redis is the limiter that all replicas share.
type Redis struct {
	client *redis.Client
}

// DialFunc opens a connection.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// NewRedis returns a limiter in the Redis at addr. It does not connect yet, so an address that cannot
// be reached is no error here. A nil dial is the one of the library; tests pass their own.
func NewRedis(addr string, dial DialFunc) *Redis {
	// The library prints plain text, which would stand between our JSON lines. Fallback reports the
	// state of Redis.
	redis.SetLogger(&logging.VoidLogger{})
	return &Redis{client: redis.NewClient(&redis.Options{
		Addr:   addr,
		Dialer: dial,
		// No retry: a repeated call could take a second token, and the local limiter is there.
		MaxRetries:            -1,
		DialerRetries:         1,
		DialTimeout:           redisTimeout,
		ReadTimeout:           redisTimeout,
		WriteTimeout:          redisTimeout,
		PoolTimeout:           redisTimeout,
		ContextTimeoutEnabled: true,
		// A feature of Redis Cloud and Enterprise; it can also make the timeouts longer.
		MaintNotificationsConfig: &maintnotifications.Config{Mode: maintnotifications.ModeDisabled},
	})}
}

// Close closes the connections.
func (r *Redis) Close() error {
	if err := r.client.Close(); err != nil {
		return fmt.Errorf("ratelimit: close redis: %w", err)
	}
	return nil
}

// Allow takes one token of every check, or none when one of them refuses. An error means that there
// is no decision. It can hold the address of Redis, but no key.
func (r *Redis) Allow(ctx context.Context, checks ...Check) (Decision, error) {
	keys := make([]string, len(checks))
	args := make([]any, 0, 2*len(checks))
	for i, check := range checks {
		keys[i] = redisKey(check)
		interval := check.Limit.interval().Microseconds()
		args = append(args, interval, interval*int64(check.Limit.Capacity))
	}
	reply, err := takeScript.Run(ctx, r.client, keys, args...).Int64Slice()
	if err != nil {
		return Decision{}, fmt.Errorf("ratelimit: redis: %w", err)
	}
	if len(reply) != 2 {
		return Decision{}, errors.New("ratelimit: redis: unexpected reply of the script")
	}
	wait, refused := reply[0], reply[1]
	if wait <= 0 {
		return Decision{OK: true}, nil
	}
	if refused < 1 || refused > int64(len(checks)) {
		return Decision{}, errors.New("ratelimit: redis: unexpected reply of the script")
	}
	return Decision{
		Limit:      checks[refused-1].Limit.Name,
		RetryAfter: time.Duration(wait) * time.Microsecond,
	}, nil
}

// redisKey holds only a hash of the key, so no IP or email is readable in Redis. That is not
// anonymous: an IPv4 address can be found by trying all of them.
func redisKey(check Check) string {
	sum := sha256.Sum256([]byte(check.Key))
	return keyPrefix + check.Limit.Name + ":" + hex.EncodeToString(sum[:])[:keyHashLength]
}
