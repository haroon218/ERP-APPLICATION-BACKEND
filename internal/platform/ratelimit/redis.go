package ratelimit

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis keeps the buckets in Redis, so every API instance draws from the same bucket (ADR-0030).
// One Lua script refills and takes a token atomically. The clock is the caller's: instances need
// synchronised clocks (NTP), and a few milliseconds of skew only shifts a refill by as much.
type Redis struct {
	Client redis.UniversalClient
	Prefix string // default "erp:rl:"
	now    func() time.Time
}

// NewRedis returns a limiter on the client.
func NewRedis(c redis.UniversalClient) *Redis { return &Redis{Client: c, now: time.Now} }

// SetClock replaces the clock (tests).
func (l *Redis) SetClock(now func() time.Time) { l.now = now }

// KEYS[1] bucket; ARGV: rate (tokens per ms), burst, now (ms).
// Returns {allowed (0|1), tokens left as a string}: a Lua number reply would be truncated.
var takeScript = redis.NewScript(`
local rate, burst, now = tonumber(ARGV[1]), tonumber(ARGV[2]), tonumber(ARGV[3])
local b = redis.call('HMGET', KEYS[1], 't', 'at')
local tokens, at = tonumber(b[1]), tonumber(b[2])
if tokens == nil or at == nil then tokens, at = burst, now end
if now > at then
  tokens = math.min(burst, tokens + (now - at) * rate)
  at = now
end
local allowed = 0
if tokens >= 1 then
  tokens = tokens - 1
  allowed = 1
end
redis.call('HSET', KEYS[1], 't', tostring(tokens), 'at', tostring(at))
redis.call('PEXPIRE', KEYS[1], math.ceil((burst - tokens) / rate) + 1000)
return {allowed, tostring(tokens)}
`)

// Allow takes a token from the shared bucket.
func (l *Redis) Allow(ctx context.Context, key string, rule Rule) (Decision, error) {
	if rule.Off() {
		return Decision{Allowed: true}, nil
	}
	prefix := l.Prefix
	if prefix == "" {
		prefix = "erp:rl:"
	}
	now := l.now()
	perMS := rule.rate() / 1000
	res, err := takeScript.Run(ctx, l.Client, []string{prefix + rule.Name + "|" + key},
		strconv.FormatFloat(perMS, 'g', -1, 64), rule.burst(), now.UnixMilli()).Slice()
	if err != nil {
		return Decision{}, fmt.Errorf("ratelimit: redis: %w", err)
	}
	if len(res) != 2 {
		return Decision{}, fmt.Errorf("ratelimit: redis: unexpected reply %v", res)
	}
	allowed, _ := res[0].(int64)
	s, _ := res[1].(string)
	left, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return Decision{}, fmt.Errorf("ratelimit: redis: tokens %q: %w", s, err)
	}
	// decide works on the level before the take; the script already took the token.
	before := left
	if allowed == 1 {
		before++
	}
	d, _ := decide(rule, before)
	return d, nil
}
