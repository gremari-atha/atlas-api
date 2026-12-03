package checkout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

var ErrRateLimited = errors.New("checkout rate limited")
var ErrLimiterUnavailable = errors.New("checkout limiter unavailable")

type Limiter struct {
	redis                 *redis.Client
	browserLimit, ipLimit int
}

func NewLimiter(client *redis.Client, browserLimit, ipLimit int) *Limiter {
	if client != nil {
		client = client.WithTimeout(time.Second)
	}
	return &Limiter{client, browserLimit, ipLimit}
}

var limitScript = redis.NewScript(`
local t=redis.call('TIME')
local now=tonumber(t[1])*1000+math.floor(tonumber(t[2])/1000)
local window=600000
for i=1,2 do redis.call('ZREMRANGEBYSCORE',KEYS[i],'-inf',now-window) end
if redis.call('ZSCORE',KEYS[1],ARGV[3]) then return 1 end
if redis.call('ZCARD',KEYS[1])>=tonumber(ARGV[1]) or redis.call('ZCARD',KEYS[2])>=tonumber(ARGV[2]) then return 0 end
for i=1,2 do
 redis.call('ZADD',KEYS[i],now,ARGV[3])
 redis.call('PEXPIRE',KEYS[i],window)
end
return 1
`)

// Allow atomically consumes both rolling limits for one new payment intent.
// Same intent is idempotent; failed/denied checks never increment the other key.
// Existing checkout resume must be looked up before calling this method.
func (l *Limiter) Allow(ctx context.Context, portal, browser uuid.UUID, ip string, intent uuid.UUID) error {
	if l == nil || l.redis == nil || l.browserLimit < 1 || l.browserLimit > 1000 || l.ipLimit < 1 || l.ipLimit > 10000 || portal == uuid.Nil || browser == uuid.Nil || intent == uuid.Nil || ip == "" {
		return ErrLimiterUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ipHash := sha256.Sum256([]byte(ip))
	prefix := "atlas:portal:checkout:{" + portal.String() + "}:"
	allowed, err := limitScript.Run(ctx, l.redis, []string{prefix + "browser:" + browser.String(), prefix + "ip:" + hex.EncodeToString(ipHash[:])}, l.browserLimit, l.ipLimit, intent.String()).Int()
	if err != nil {
		return ErrLimiterUnavailable
	}
	if allowed != 1 {
		return ErrRateLimited
	}
	return nil
}
