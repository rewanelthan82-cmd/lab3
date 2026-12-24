package store

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// PhotoCache wraps the dedicated Redis photo object cache.
// Values are stored as compact raw binary: [1B ct_len][ct UTF-8][raw photo bytes].
type PhotoCache struct {
	client     *redis.Client
	addr       string
	ttl        time.Duration
	maxObjSize int
	hits       atomic.Int64
	misses     atomic.Int64
}

func NewPhotoCache(cfg Config) *PhotoCache {
	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.RedisAddr,
		DB:           cfg.RedisDB,
		DialTimeout:  1500 * time.Millisecond,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	return &PhotoCache{
		client:     rdb,
		addr:       cfg.RedisAddr,
		ttl:        cfg.CacheTTL,
		maxObjSize: cfg.MaxCacheObjectBytes,
	}
}

func photoCacheKey(volumeID int, cookie, photoID uint64) string {
	return fmt.Sprintf("haystack:photo:%d:%d:%d", volumeID, cookie, photoID)
}

func encodePhotoValue(contentType string, data []byte) []byte {
	ct := []byte(contentType)
	if len(ct) > 255 {
		ct = ct[:255]
	}
	out := make([]byte, 1+len(ct)+len(data))
	out[0] = byte(len(ct))
	copy(out[1:1+len(ct)], ct)
	copy(out[1+len(ct):], data)
	return out
}

func decodePhotoValue(raw []byte) (string, []byte, bool) {
	if len(raw) < 1 {
		return "", nil, false
	}
	ctLen := int(raw[0])
	if len(raw) < 1+ctLen {
		return "", nil, false
	}
	return string(raw[1 : 1+ctLen]), raw[1+ctLen:], true
}

func (c *PhotoCache) Get(ctx context.Context, volumeID int, cookie, photoID uint64) (string, []byte, string) {
	raw, err := c.client.Get(ctx, photoCacheKey(volumeID, cookie, photoID)).Bytes()
	if err == nil {
		if ct, data, ok := decodePhotoValue(raw); ok {
			c.hits.Add(1)
			return ct, data, "HIT"
		}
	}
	if errors.Is(err, redis.Nil) {
		c.misses.Add(1)
		return "", nil, "MISS"
	}
	if err != nil {
		log.Printf("[WARN] photo-cache GET unavailable: %v", err)
	}
	return "", nil, "BYPASS"
}

func (c *PhotoCache) Set(ctx context.Context, volumeID int, cookie, photoID uint64, contentType string, data []byte) {
	if len(data) > c.maxObjSize {
		return
	}
	val := encodePhotoValue(contentType, data)
	if err := c.client.Set(ctx, photoCacheKey(volumeID, cookie, photoID), val, c.ttl).Err(); err != nil {
		log.Printf("[WARN] photo-cache SET failed: %v", err)
	}
}

func (c *PhotoCache) Delete(ctx context.Context, volumeID int, cookie, photoID uint64) {
	if err := c.client.Del(ctx, photoCacheKey(volumeID, cookie, photoID)).Err(); err != nil {
		log.Printf("[WARN] photo-cache DEL failed: %v", err)
	}
}

func (c *PhotoCache) Flush(ctx context.Context) error {
	if err := c.client.FlushDB(ctx).Err(); err != nil {
		return err
	}
	c.hits.Store(0)
	c.misses.Store(0)
	return nil
}

func (c *PhotoCache) HealthAndStats(ctx context.Context) map[string]any {
	if err := c.client.Ping(ctx).Err(); err != nil {
		return map[string]any{
			"status": "error",
			"host":   c.addr,
			"error":  err.Error(),
		}
	}

	keys, _ := c.client.DBSize(ctx).Result()
	memInfo, _ := c.client.Info(ctx, "memory").Result()
	statInfo, _ := c.client.Info(ctx, "stats").Result()

	hits := c.hits.Load()
	misses := c.misses.Load()
	total := hits + misses
	hitRate := 0.0
	if total > 0 {
		hitRate = math.Round((float64(hits)/float64(total))*10000) / 100
	}

	return map[string]any{
		"status":                "ok",
		"host":                  c.addr,
		"keys":                  keys,
		"used_memory_human":     parseRedisInfoField(memInfo, "used_memory_human", "0B"),
		"hits":                  hits,
		"misses":                misses,
		"hit_rate_pct":          hitRate,
		"redis_keyspace_hits":   parseRedisInfoInt(statInfo, "keyspace_hits"),
		"redis_keyspace_misses": parseRedisInfoInt(statInfo, "keyspace_misses"),
	}
}

func (c *PhotoCache) Close() error {
	return c.client.Close()
}

func parseRedisInfoField(info, key, fallback string) string {
	prefix := key + ":"
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	return fallback
}

func parseRedisInfoInt(info, key string) int64 {
	raw := parseRedisInfoField(info, key, "0")
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return n
}
