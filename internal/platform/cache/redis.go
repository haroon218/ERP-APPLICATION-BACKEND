package cache

import (
	"bytes"
	"context"
	"encoding/gob"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// Register makes a value type storable in a shared cache (Redis). Values are encoded with gob, so
// only exported fields travel. Call it from an init function of the package that caches the type.
func Register(values ...any) {
	for _, v := range values {
		gob.Register(v)
	}
}

// Redis is a Cache shared by every API and worker instance (ADR-0030): a permission change seen by
// one instance is seen by all, and DeletePrefix reaches every copy. The cache is an optimisation,
// never the source of truth: when Redis cannot be reached, Get misses (the caller reads the
// database) and writes are dropped, with a warning at most once a minute.
type Redis struct {
	Client  redis.UniversalClient
	Prefix  string        // namespace of every key, default "erp:cache:"
	Timeout time.Duration // per call, default 250 ms
	Log     *slog.Logger

	mu       sync.Mutex
	lastWarn time.Time
}

// NewRedis wraps a client.
func NewRedis(c redis.UniversalClient) *Redis { return &Redis{Client: c} }

// DialRedis connects to a redis:// or rediss:// URL and checks the connection.
func DialRedis(ctx context.Context, url string) (*redis.Client, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("cache: redis url: %w", err)
	}
	c := redis.NewClient(opt)
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := c.Ping(pctx).Err(); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("cache: redis ping: %w", err)
	}
	return c, nil
}

func (r *Redis) key(k string) string {
	if r.Prefix == "" {
		return "erp:cache:" + k
	}
	return r.Prefix + k
}

func (r *Redis) ctx() (context.Context, context.CancelFunc) {
	t := r.Timeout
	if t <= 0 {
		t = 250 * time.Millisecond
	}
	return context.WithTimeout(context.Background(), t)
}

func (r *Redis) warn(op string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if time.Since(r.lastWarn) < time.Minute {
		return
	}
	r.lastWarn = time.Now()
	log := r.Log
	if log == nil {
		log = slog.Default()
	}
	log.Warn("cache: redis "+op+" failed; serving without the shared cache", "error", err)
}

// envelope carries the value as an interface, so gob records its concrete (registered) type.
type envelope struct{ V any }

// Get returns the value when present and not expired.
func (r *Redis) Get(key string) (any, bool) {
	ctx, cancel := r.ctx()
	defer cancel()
	b, err := r.Client.Get(ctx, r.key(key)).Bytes()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			r.warn("get", err)
		}
		return nil, false
	}
	var e envelope
	if err := gob.NewDecoder(bytes.NewReader(b)).Decode(&e); err != nil {
		r.warn("decode", err)
		return nil, false
	}
	return e.V, true
}

// Set stores value for ttl.
func (r *Redis) Set(key string, value any, ttl time.Duration) {
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(envelope{V: value}); err != nil {
		r.warn("encode", fmt.Errorf("%T (call cache.Register): %w", value, err))
		return
	}
	ctx, cancel := r.ctx()
	defer cancel()
	if err := r.Client.Set(ctx, r.key(key), buf.Bytes(), ttl).Err(); err != nil {
		r.warn("set", err)
	}
}

// Delete removes one key.
func (r *Redis) Delete(key string) {
	ctx, cancel := r.ctx()
	defer cancel()
	if err := r.Client.Del(ctx, r.key(key)).Err(); err != nil {
		r.warn("delete", err)
	}
}

// DeletePrefix removes every key with the prefix (SCAN, then DEL in batches).
func (r *Redis) DeletePrefix(prefix string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	match := globEscape(r.key(prefix)) + "*"
	var cursor uint64
	for {
		keys, next, err := r.Client.Scan(ctx, cursor, match, 500).Result()
		if err != nil {
			r.warn("scan", err)
			return
		}
		if len(keys) > 0 {
			if err := r.Client.Del(ctx, keys...).Err(); err != nil {
				r.warn("delete", err)
				return
			}
		}
		if cursor = next; cursor == 0 {
			return
		}
	}
}

// globEscape quotes the characters SCAN MATCH treats as a pattern.
func globEscape(s string) string {
	var b strings.Builder
	for _, c := range s {
		switch c {
		case '*', '?', '[', ']', '\\', '^', '-':
			b.WriteByte('\\')
		}
		b.WriteRune(c)
	}
	return b.String()
}
