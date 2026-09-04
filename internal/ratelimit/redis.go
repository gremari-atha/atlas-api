package ratelimit

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"atlas-api/internal/response"
	"github.com/redis/go-redis/v9"
)

type Policy struct {
	Limit    int
	Window   time.Duration
	FailOpen bool
	Prefix   string
}
type RedisLimiter struct{ client redis.Cmdable }

var fixedWindowScript = redis.NewScript(`
local count = redis.call('INCR', KEYS[1])
if count == 1 then
  redis.call('PEXPIRE', KEYS[1], ARGV[1])
end
local ttl = redis.call('PTTL', KEYS[1])
return {count, ttl}
`)

func NewRedis(client redis.Cmdable) *RedisLimiter { return &RedisLimiter{client: client} }

func (l *RedisLimiter) Allow(ctx context.Context, policy Policy, key string) (bool, time.Duration) {
	full := "ratelimit:" + policy.Prefix + ":" + key
	result, err := fixedWindowScript.Run(ctx, l.client, []string{full}, policy.Window.Milliseconds()).Slice()
	if err != nil {
		slog.Error("redis rate limiter failed", "err", err)
		return policy.FailOpen, 0
	}
	if len(result) != 2 {
		slog.Error("redis rate limiter returned invalid result")
		return policy.FailOpen, 0
	}
	count, countOK := result[0].(int64)
	ttlMillis, ttlOK := result[1].(int64)
	if !countOK || !ttlOK {
		slog.Error("redis rate limiter returned invalid values")
		return policy.FailOpen, 0
	}
	remaining := time.Duration(ttlMillis) * time.Millisecond
	if remaining <= 0 {
		remaining = policy.Window
	}
	return count <= int64(policy.Limit), remaining
}

func (l *RedisLimiter) Middleware(policy Policy, keyFn func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ok, retry := l.Allow(r.Context(), policy, keyFn(r))
			w.Header().Set("X-RateLimit-Limit", strconv.Itoa(policy.Limit))
			if !ok {
				w.Header().Set("Retry-After", strconv.Itoa(max(1, int(retry.Seconds()))))
				response.Error(w, 429, "otp rate limit exceeded")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
