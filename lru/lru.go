// Package lru is a small generic LRU cache with optional per-entry expiry.
package lru

import "container/list"
import "time"

// Cache is an LRU cache. It does no locking of its own, and Get modifies it,
// so callers must serialise every call.
type Cache[K comparable, V any] struct {
    capacity int
    items    map[K]*list.Element
    lru      *list.List
}

// entry is one cached value. expires is zero for an entry that never expires.
type entry[K comparable, V any] struct {
    key     K
    value   V
    expires time.Time
}

func New[K comparable, V any](capacity int) *Cache[K, V] {
    return &Cache[K, V]{
        capacity: capacity,
        items:    make(map[K]*list.Element),
        lru:      list.New(),
    }
}

// Get returns the value under key. An expired entry is a miss and is dropped.
func (c *Cache[K, V]) Get(key K) (V, bool) {
    if el, ok := c.items[key]; ok {
        var e = el.Value.(*entry[K, V])
        if e.expires.IsZero() || time.Now().Before(e.expires) {
            c.lru.MoveToFront(el)
            return e.value, true
        }
        c.lru.Remove(el)
        delete(c.items, key)
    }
    var zero V
    return zero, false
}

// Put stores an entry that stays until it is evicted, deleted or replaced.
func (c *Cache[K, V]) Put(key K, value V) { c.put(key, value, time.Time{}) }

// PutTTL stores an entry that Get stops returning once ttl has passed.
func (c *Cache[K, V]) PutTTL(key K, value V, ttl time.Duration) {
    c.put(key, value, time.Now().Add(ttl))
}

func (c *Cache[K, V]) put(key K, value V, expires time.Time) {
    if el, ok := c.items[key]; ok {
        c.lru.MoveToFront(el)
        var e = el.Value.(*entry[K, V])
        e.value, e.expires = value, expires
        return
    }
    var el = c.lru.PushFront(&entry[K, V]{key, value, expires})
    c.items[key] = el
    if c.lru.Len() > c.capacity {
        var oldest = c.lru.Back()
        if oldest != nil {
            c.lru.Remove(oldest)
            delete(c.items, oldest.Value.(*entry[K, V]).key)
        }
    }
}

// Delete drops one entry.
func (c *Cache[K, V]) Delete(key K) {
    if el, ok := c.items[key]; ok {
        c.lru.Remove(el)
        delete(c.items, key)
    }
}

// Clear drops every entry.
func (c *Cache[K, V]) Clear() {
    c.items = make(map[K]*list.Element)
    c.lru.Init()
}
