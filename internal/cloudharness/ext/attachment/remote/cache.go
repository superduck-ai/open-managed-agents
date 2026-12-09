package remote

import (
	"container/list"
	"sync"
)

type cacheEntry[V any] struct {
	key   string
	value V
	size  int64
}

type ByteCache[V any] struct {
	mu       sync.Mutex
	maxBytes int64
	curBytes int64
	order    *list.List
	entries  map[string]*list.Element
}

func NewByteCache[V any](maxBytes int64) *ByteCache[V] {
	if maxBytes <= 0 {
		return nil
	}
	return &ByteCache[V]{
		maxBytes: maxBytes,
		order:    list.New(),
		entries:  make(map[string]*list.Element),
	}
}

func (c *ByteCache[V]) Get(key string) (V, bool) {
	var zero V
	if c == nil || key == "" {
		return zero, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return zero, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*cacheEntry[V]).value, true
}

func (c *ByteCache[V]) Put(key string, value V, size int64) {
	if c == nil || key == "" || size <= 0 || size > c.maxBytes/4 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		entry := elem.Value.(*cacheEntry[V])
		c.curBytes -= entry.size
		entry.value = value
		entry.size = size
		c.curBytes += size
		c.order.MoveToFront(elem)
	} else {
		elem := c.order.PushFront(&cacheEntry[V]{
			key:   key,
			value: value,
			size:  size,
		})
		c.entries[key] = elem
		c.curBytes += size
	}
	for c.curBytes > c.maxBytes {
		back := c.order.Back()
		if back == nil {
			break
		}
		entry := back.Value.(*cacheEntry[V])
		c.order.Remove(back)
		delete(c.entries, entry.key)
		c.curBytes -= entry.size
	}
}
