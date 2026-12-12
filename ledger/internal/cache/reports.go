package cache

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/skitchen1992/Ledger/ledger/domain"
)

// GenerationKey holds the report cache generation. It has no TTL; if it is
// lost, the generation restarts from 0 and older sums still expire by TTL.
const GenerationKey = "report:summary:generation"

type reportCache struct{ client *redis.Client }

func NewReportCache(client *redis.Client) domain.ReportCache {
	if client == nil {
		return nil
	}
	return &reportCache{client: client}
}

func (c *reportCache) Generation(ctx context.Context) (int64, error) {
	generation, err := c.client.Get(ctx, GenerationKey).Int64()
	if errors.Is(err, redis.Nil) {
		return 0, nil
	}
	return generation, err
}

func (c *reportCache) NextGeneration(ctx context.Context) (int64, error) {
	return c.client.Incr(ctx, GenerationKey).Result()
}

func (c *reportCache) Get(ctx context.Context, key string) ([]byte, error) {
	data, err := c.client.Get(ctx, key).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, domain.ErrCacheMiss
	}
	return data, err
}

func (c *reportCache) Set(ctx context.Context, key string, data []byte, ttl time.Duration) error {
	return c.client.Set(ctx, key, data, ttl).Err()
}
