package hybrid

import (
	"sync"

	lru "github.com/hashicorp/golang-lru"
)

// KeySet is a bounded, goroutine-safe set of record identity keys. It backs
// the exactly-once guarantee across shard retries and the backfill/live
// overlap window.
type KeySet struct {
	mu  sync.Mutex
	lru *lru.Cache
}

func NewKeySet(size int) *KeySet {
	if size <= 0 {
		size = 65536
	}
	cache, err := lru.New(size)
	if err != nil {
		// lru.New only errors when size <= 0, which we handled.
		cache, _ = lru.New(65536)
	}
	return &KeySet{lru: cache}
}

// Contains reports whether key was already seen.
func (k *KeySet) Contains(key string) bool {
	if key == "" || k == nil || k.lru == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	_, ok := k.lru.Get(key)
	return ok
}

// Add records key. It returns true if the key was already present.
func (k *KeySet) Add(key string) bool {
	if key == "" || k == nil || k.lru == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if _, ok := k.lru.Get(key); ok {
		return true
	}
	k.lru.Add(key, struct{}{})
	return false
}
