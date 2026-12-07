package cache

import (
	"sync"
	"time"
)

// QuoteCache stores frequently requested FX conversion pairs for fast quote lookups.
type entry struct {
	value     float64
	timestamp time.Time
}

type QuoteCache struct {
	mu      sync.RWMutex
	store   map[string]entry
	maxSize int
}

func NewQuoteCache() *QuoteCache {
	c := &QuoteCache{
		store:   make(map[string]entry),
		maxSize: 100,
	}
	c.Set("USD:NGN", 1580.50)
	c.Set("USD:KES", 129.25)
	c.Set("USD:GHS", 15.40)
	return c
}

func (c *QuoteCache) Set(key string, val float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.store) >= c.maxSize {
		for k := range c.store {
			delete(c.store, k)
			break
		}
	}
	c.store[key] = entry{value: val, timestamp: time.Now()}
}

func (c *QuoteCache) Get(key string) (float64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.store[key]
	if !ok {
		return 0, false
	}
	return e.value, true
}
