package cache

import (
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

type cachedPerms struct {
	Active bool
	Perms  map[string]bool
	IDs    [][16]byte
}

func init() { Register(cachedPerms{}) }

func TestRedis(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	// Two instances sharing one Redis see each other's writes and invalidations.
	a, b := NewRedis(client), NewRedis(redis.NewClient(&redis.Options{Addr: mr.Addr()}))

	v := cachedPerms{Active: true, Perms: map[string]bool{"sales.invoice.view": true}, IDs: [][16]byte{{1, 2, 3}}}
	a.Set("authz:t1:u1:c1", v, time.Minute)
	a.Set("authz:t1:u1:c2", v, time.Minute)
	a.Set("authz:t1:u2:c1", v, time.Minute)
	a.Set("authz:t1-x:u1:c1", v, time.Minute) // must survive DeletePrefix("authz:t1:")
	a.Set("n", 42, time.Second)

	got, ok := b.Get("authz:t1:u1:c1")
	if !ok {
		t.Fatal("miss after set")
	}
	p, ok := got.(cachedPerms)
	if !ok || !p.Active || !p.Perms["sales.invoice.view"] || p.IDs[0][2] != 3 {
		t.Fatalf("round trip: %#v", got)
	}
	if n, ok := b.Get("n"); !ok || n.(int) != 42 {
		t.Fatalf("int round trip: %v %v", n, ok)
	}
	if !mr.Exists("erp:cache:n") {
		t.Fatal("keys are not namespaced")
	}
	mr.FastForward(2 * time.Second)
	if _, ok := b.Get("n"); ok {
		t.Fatal("expired entry returned")
	}

	b.DeletePrefix("authz:t1:u1:")
	if _, ok := a.Get("authz:t1:u1:c2"); ok {
		t.Fatal("DeletePrefix left an entry")
	}
	if _, ok := a.Get("authz:t1:u2:c1"); !ok {
		t.Fatal("DeletePrefix removed another user")
	}
	b.DeletePrefix("authz:t1:")
	if _, ok := a.Get("authz:t1:u2:c1"); ok {
		t.Fatal("DeletePrefix(tenant) left an entry")
	}
	if _, ok := a.Get("authz:t1-x:u1:c1"); !ok {
		t.Fatal("DeletePrefix matched past the prefix")
	}
	a.Delete("authz:t1-x:u1:c1")
	if _, ok := b.Get("authz:t1-x:u1:c1"); ok {
		t.Fatal("Delete left the entry")
	}

	// An unregistered type is not cached; a value that is not gob is a miss, not a panic.
	type unregistered struct{ X int }
	a.Set("u", unregistered{1}, time.Minute)
	if _, ok := a.Get("u"); ok {
		t.Fatal("unregistered type cached")
	}
	_ = mr.Set("erp:cache:junk", "not gob")
	if _, ok := a.Get("junk"); ok {
		t.Fatal("junk decoded")
	}

	// Redis down: misses and dropped writes, never an error or a hang.
	mr.Close()
	start := time.Now()
	a.Set("k", 1, time.Minute)
	if _, ok := a.Get("k"); ok {
		t.Fatal("hit with Redis down")
	}
	a.DeletePrefix("authz:")
	if time.Since(start) > 10*time.Second {
		t.Fatal("calls hang while Redis is down")
	}
}
