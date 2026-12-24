package directory

import (
	"context"
	"encoding/json"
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

// DirectoryCache wraps the dedicated Redis metadata cache.
type DirectoryCache struct {
	client *redis.Client
	addr   string
	ttl    time.Duration
	hits   atomic.Int64
	misses atomic.Int64
}

func NewDirectoryCache(cfg Config) *DirectoryCache {
	rdb := redis.NewClient(&redis.Options{
		Addr:         cfg.RedisAddr,
		DB:           cfg.RedisDB,
		DialTimeout:  1500 * time.Millisecond,
		ReadTimeout:  2 * time.Second,
		WriteTimeout: 2 * time.Second,
	})
	return &DirectoryCache{
		client: rdb,
		addr:   cfg.RedisAddr,
		ttl:    cfg.CacheTTL,
	}
}

func dirPhotoKey(photoID uint64) string {
	return fmt.Sprintf("haystack:dir:photo:%d", photoID)
}

func (c *DirectoryCache) GetPhoto(ctx context.Context, photoID uint64) (*PhotoRecord, string) {
	raw, err := c.client.Get(ctx, dirPhotoKey(photoID)).Bytes()
	if err == nil {
		var rec PhotoRecord
		if unmarshalErr := json.Unmarshal(raw, &rec); unmarshalErr == nil {
			c.hits.Add(1)
			return &rec, "HIT"
		}
	}
	if errors.Is(err, redis.Nil) {
		c.misses.Add(1)
		return nil, "MISS"
	}
	if err != nil {
		log.Printf("[WARN] directory-cache GET unavailable: %v", err)
	}
	return nil, "BYPASS"
}

func (c *DirectoryCache) SetPhoto(ctx context.Context, rec PhotoRecord) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return
	}
	if err := c.client.Set(ctx, dirPhotoKey(rec.PhotoID), raw, c.ttl).Err(); err != nil {
		log.Printf("[WARN] directory-cache SET failed: %v", err)
	}
}

func (c *DirectoryCache) DeletePhoto(ctx context.Context, photoID uint64) {
	if err := c.client.Del(ctx, dirPhotoKey(photoID)).Err(); err != nil {
		log.Printf("[WARN] directory-cache DEL failed: %v", err)
	}
}

func (c *DirectoryCache) Flush(ctx context.Context) error {
	if err := c.client.FlushDB(ctx).Err(); err != nil {
		return err
	}
	c.hits.Store(0)
	c.misses.Store(0)
	return nil
}

func (c *DirectoryCache) HealthAndStats(ctx context.Context) map[string]any {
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
		"used_memory_human":     parseInfoField(memInfo, "used_memory_human", "0B"),
		"hits":                  hits,
		"misses":                misses,
		"hit_rate_pct":          hitRate,
		"redis_keyspace_hits":   parseInfoInt(statInfo, "keyspace_hits"),
		"redis_keyspace_misses": parseInfoInt(statInfo, "keyspace_misses"),
	}
}

func (c *DirectoryCache) Close() error {
	return c.client.Close()
}

func parseInfoField(info, key, fallback string) string {
	prefix := key + ":"
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, prefix) {
			return strings.TrimPrefix(line, prefix)
		}
	}
	return fallback
}

func parseInfoInt(info, key string) int64 {
	raw := parseInfoField(info, key, "0")
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return n
}
