package directory

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ListenAddr         string
	NodeName           string
	MongoURI           string
	MongoDB            string
	RedisAddr          string
	RedisDB            int
	CacheTTL           time.Duration
	StoreURL           string
	StoreNodeName      string
	DefaultVolumeIDs   []int
	VolumeMaxSizeBytes int64
	MaxUploadBytes     int64
}

func LoadConfig() Config {
	storeHost := envOr("STORE_HOST", "store-service")
	storePort := envOr("STORE_PORT", "9000")
	storeURL := strings.TrimRight(envOr("STORE_URL", fmt.Sprintf("http://%s:%s", storeHost, storePort)), "/")

	redisHost := envOr("DIRECTORY_CACHE_HOST", "directory-cache")
	redisPort := envOr("DIRECTORY_CACHE_PORT", "6379")

	return Config{
		ListenAddr:         envOr("DIRECTORY_LISTEN_ADDR", ":8000"),
		NodeName:           envOr("DIRECTORY_NODE_NAME", "directory-node"),
		MongoURI:           envOr("MONGO_URI", "mongodb://mongodb:27017"),
		MongoDB:            envOr("MONGO_DB", "haystack_directory"),
		RedisAddr:          redisHost + ":" + redisPort,
		RedisDB:            envInt("DIRECTORY_CACHE_DB", 0),
		CacheTTL:           time.Duration(envInt("DIRECTORY_CACHE_TTL", 3600)) * time.Second,
		StoreURL:           storeURL,
		StoreNodeName:      envOr("STORE_NODE_NAME", "store-node-1"),
		DefaultVolumeIDs:   parseIntCSV(envOr("DEFAULT_VOLUME_IDS", "1,2")),
		VolumeMaxSizeBytes: int64(envInt("VOLUME_MAX_SIZE_BYTES", 512*1024*1024)),
		MaxUploadBytes:     int64(envInt("MAX_UPLOAD_BYTES", 20*1024*1024)),
	}
}

func envOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return fallback
}

func parseIntCSV(raw string) []int {
	parts := strings.Split(raw, ",")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		if n, err := strconv.Atoi(strings.TrimSpace(p)); err == nil && n > 0 {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return []int{1, 2}
	}
	return out
}
