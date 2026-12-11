package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"

	"neuroarb/internal/config"
	"neuroarb/internal/limits"
	"neuroarb/pkg/logger"
)

var (
	ErrNotFound         = errors.New("key not found")
	ErrConnectionFailed = errors.New("redis connection failed")
)

// Client wraps redis.Client with additional methods
type Client struct {
	client *redis.Client
	ctx    context.Context
	prefix string
}

// NewClient creates a new Redis client
func NewClient(cfg *config.RedisConfig, encryptionKey string) (*Client, error) {
	password := ""
	if cfg.PasswordEnv != "" {
		password = config.GetEnvOrDefault(cfg.PasswordEnv, "")
	}

	lim := limits.Get().Storage.Redis

	opts := &redis.Options{
		Addr:         cfg.Host,
		Password:     password,
		DB:           cfg.DB,
		PoolSize:     cfg.PoolSize,
		MinIdleConns: lim.MinIdleConns,
		DialTimeout:  lim.DialTimeout,
		ReadTimeout:  lim.ReadTimeout,
		WriteTimeout: lim.WriteTimeout,
	}

	client := redis.NewClient(opts)

	ctx, cancel := context.WithTimeout(context.Background(), lim.HealthTimeout)
	defer cancel()

	// Test connection
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("%w: %s", ErrConnectionFailed, err.Error())
	}

	logger.Info("Redis client initialized",
		logger.String("host", cfg.Host),
		logger.Int("db", cfg.DB),
	)

	return &Client{
		client: client,
		ctx:    context.Background(),
		prefix: lim.KeyPrefix,
	}, nil
}

// GetRaw returns the underlying redis.Client
func (c *Client) GetRaw() *redis.Client {
	return c.client
}

// prefixKey adds the prefix to a key
func (c *Client) prefixKey(key string) string {
	return c.prefix + key
}

// Set sets a value with optional TTL
func (c *Client) Set(ctx context.Context, key string, value interface{}, ttl time.Duration) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("failed to marshal value: %w", err)
	}

	return c.client.Set(ctx, c.prefixKey(key), data, ttl).Err()
}

// Get gets a value and unmarshals into dest
func (c *Client) Get(ctx context.Context, key string, dest interface{}) error {
	data, err := c.client.Get(ctx, c.prefixKey(key)).Bytes()
	if err != nil {
		if err == redis.Nil {
			return ErrNotFound
		}
		return err
	}

	return json.Unmarshal(data, dest)
}

// GetString gets a string value
func (c *Client) GetString(ctx context.Context, key string) (string, error) {
	result, err := c.client.Get(ctx, c.prefixKey(key)).Result()
	if err != nil {
		if err == redis.Nil {
			return "", ErrNotFound
		}
		return "", err
	}
	return result, nil
}

// Delete deletes a key
func (c *Client) Delete(ctx context.Context, key string) error {
	return c.client.Del(ctx, c.prefixKey(key)).Err()
}

// Exists checks if a key exists
func (c *Client) Exists(ctx context.Context, key string) (bool, error) {
	result, err := c.client.Exists(ctx, c.prefixKey(key)).Result()
	if err != nil {
		return false, err
	}
	return result > 0, nil
}

// SetNX sets a value only if the key doesn't exist
func (c *Client) SetNX(ctx context.Context, key string, value interface{}, ttl time.Duration) (bool, error) {
	data, err := json.Marshal(value)
	if err != nil {
		return false, err
	}

	return c.client.SetNX(ctx, c.prefixKey(key), data, ttl).Result()
}

// Incr increments a key
func (c *Client) Incr(ctx context.Context, key string) (int64, error) {
	return c.client.Incr(ctx, c.prefixKey(key)).Result()
}

// IncrBy increments a key by a specific amount
func (c *Client) IncrBy(ctx context.Context, key string, amount int64) (int64, error) {
	return c.client.IncrBy(ctx, c.prefixKey(key), amount).Result()
}

// Expire sets expiration on a key
func (c *Client) Expire(ctx context.Context, key string, ttl time.Duration) error {
	return c.client.Expire(ctx, c.prefixKey(key), ttl).Err()
}

// TTL returns the TTL of a key
func (c *Client) TTL(ctx context.Context, key string) (time.Duration, error) {
	return c.client.TTL(ctx, c.prefixKey(key)).Result()
}

// Keys returns keys matching a pattern.
// uses SCAN instead of KEYS to avoid O(N) blocking on Redis server.
func (c *Client) Keys(ctx context.Context, pattern string) ([]string, error) {
	var allKeys []string
	var cursor uint64
	prefixed := c.prefixKey(pattern)
	for {
		keys, nextCursor, err := c.client.Scan(ctx, cursor, prefixed, 100).Result()
		if err != nil {
			return nil, err
		}
		allKeys = append(allKeys, keys...)
		cursor = nextCursor
		if cursor == 0 {
			break
		}
	}
	return allKeys, nil
}

// HSet sets a hash field
func (c *Client) HSet(ctx context.Context, key, field string, value interface{}) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return c.client.HSet(ctx, c.prefixKey(key), field, data).Err()
}

// HGet gets a hash field
func (c *Client) HGet(ctx context.Context, key, field string, dest interface{}) error {
	data, err := c.client.HGet(ctx, c.prefixKey(key), field).Bytes()
	if err != nil {
		if err == redis.Nil {
			return ErrNotFound
		}
		return err
	}
	return json.Unmarshal(data, dest)
}

// HGetAll gets all hash fields
func (c *Client) HGetAll(ctx context.Context, key string) (map[string]string, error) {
	return c.client.HGetAll(ctx, c.prefixKey(key)).Result()
}

// HDel deletes hash fields
func (c *Client) HDel(ctx context.Context, key string, fields ...string) error {
	return c.client.HDel(ctx, c.prefixKey(key), fields...).Err()
}

// Publish publishes a message to a channel
func (c *Client) Publish(ctx context.Context, channel string, message interface{}) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	return c.client.Publish(ctx, c.prefixKey(channel), data).Err()
}

// Subscribe subscribes to a channel
func (c *Client) Subscribe(ctx context.Context, channel string) *redis.PubSub {
	return c.client.Subscribe(ctx, c.prefixKey(channel))
}

// XAdd adds a message to a stream
func (c *Client) XAdd(ctx context.Context, stream string, values map[string]interface{}) (string, error) {
	return c.client.XAdd(ctx, &redis.XAddArgs{
		Stream: c.prefixKey(stream),
		Values: values,
	}).Result()
}

// XRead reads from a stream
func (c *Client) XRead(ctx context.Context, streams []string, count int64, block time.Duration) ([]redis.XStream, error) {
	prefixedStreams := make([]string, len(streams)*2)
	for i, s := range streams {
		prefixedStreams[i] = c.prefixKey(s)
		prefixedStreams[len(streams)+i] = "$"
	}

	return c.client.XRead(ctx, &redis.XReadArgs{
		Streams: prefixedStreams,
		Count:   count,
		Block:   block,
	}).Result()
}

// XReadGroup reads from a stream as part of a consumer group
func (c *Client) XReadGroup(ctx context.Context, group, consumer string, streams []string, count int64, block time.Duration) ([]redis.XStream, error) {
	prefixedStreams := make([]string, len(streams)*2)
	for i, s := range streams {
		prefixedStreams[i] = c.prefixKey(s)
		prefixedStreams[len(streams)+i] = ">"
	}

	return c.client.XReadGroup(ctx, &redis.XReadGroupArgs{
		Group:    group,
		Consumer: consumer,
		Streams:  prefixedStreams,
		Count:    count,
		Block:    block,
	}).Result()
}

// XGroupCreate creates a consumer group
func (c *Client) XGroupCreate(ctx context.Context, stream, group, start string) error {
	err := c.client.XGroupCreateMkStream(ctx, c.prefixKey(stream), group, start).Err()
	if err != nil && err.Error() == "BUSYGROUP Consumer Group name already exists" {
		return nil // Group already exists, not an error
	}
	return err
}

// Ping tests the connection
func (c *Client) Ping(ctx context.Context) error {
	return c.client.Ping(ctx).Err()
}

// Close closes the connection
func (c *Client) Close() error {
	logger.Info("Closing Redis connection")
	return c.client.Close()
}

// FlushDB flushes the current database (use with caution!)
func (c *Client) FlushDB(ctx context.Context) error {
	return c.client.FlushDB(ctx).Err()
}
