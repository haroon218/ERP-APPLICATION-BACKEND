package cache

import (
	"fmt"
	"testing"
	"time"
)

func TestMemory(t *testing.T) {
	m := NewMemory(10)
	now := time.Now()
	m.now = func() time.Time { return now }

	m.Set("perm:u1:c1", 1, time.Minute)
	m.Set("perm:u1:c2", 2, time.Minute)
	m.Set("other", 3, time.Second)
	if v, ok := m.Get("perm:u1:c1"); !ok || v.(int) != 1 {
		t.Fatalf("get = %v %v", v, ok)
	}

	now = now.Add(2 * time.Second)
	if _, ok := m.Get("other"); ok {
		t.Error("expired entry was returned")
	}

	m.DeletePrefix("perm:u1:")
	if _, ok := m.Get("perm:u1:c2"); ok {
		t.Error("DeletePrefix left an entry")
	}

	for i := 0; i < 50; i++ {
		m.Set(fmt.Sprint("k", i), i, time.Minute)
	}
	if len(m.items) > 10 {
		t.Errorf("cache grew to %d entries, max is 10", len(m.items))
	}
}
