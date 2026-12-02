package repo

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	randomOrderTTL        = time.Minute
	randomOrderMaxBytes   = 4 << 20
	randomOrderMaxEntries = 64
)

type randomOrderKey struct {
	seed, kind, keyword, derivativeVersion string
	revision                               int64
	requireHomeDerivative                  bool
}

type randomOrder struct {
	ids        []uuid.UUID
	photoCount int
	expires    time.Time
	bytes      int
}

type randomOrderCache struct {
	mu     sync.Mutex
	orders map[randomOrderKey]randomOrder
	bytes  int
}

func (c *randomOrderCache) get(key randomOrderKey) (randomOrder, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	order, ok := c.orders[key]
	if ok && !time.Now().Before(order.expires) {
		delete(c.orders, key)
		c.bytes -= order.bytes
		return randomOrder{}, false
	}
	return order, ok
}

func (c *randomOrderCache) put(key randomOrderKey, ids []uuid.UUID, photoCount int) bool {
	// 计算切片实际占用的容量和键值开销,避免大图库或大量种子挤占进程内存。
	size := cap(ids)*len(uuid.UUID{}) + 256 + len(key.seed) + len(key.kind) + len(key.keyword) + len(key.derivativeVersion)
	if size > randomOrderMaxBytes {
		return false
	}

	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.orders == nil {
		c.orders = make(map[randomOrderKey]randomOrder)
	}
	for k, order := range c.orders {
		if k == key || !now.Before(order.expires) {
			delete(c.orders, k)
			c.bytes -= order.bytes
		}
	}
	for c.bytes+size > randomOrderMaxBytes || len(c.orders) >= randomOrderMaxEntries {
		var oldestKey randomOrderKey
		var oldest time.Time
		for k, order := range c.orders {
			if oldest.IsZero() || order.expires.Before(oldest) {
				oldestKey, oldest = k, order.expires
			}
		}
		c.bytes -= c.orders[oldestKey].bytes
		delete(c.orders, oldestKey)
	}
	c.orders[key] = randomOrder{ids: ids, photoCount: photoCount, expires: now.Add(randomOrderTTL), bytes: size}
	c.bytes += size
	return true
}
