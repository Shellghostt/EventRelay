// Package ratelimit owns a bounded, atomic, best-effort Redis admission bucket.
package ratelimit

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

type Decision struct {
	Allowed    bool
	Degraded   bool
	RetryAfter time.Duration
}
type Limiter interface {
	Allow(context.Context, uuid.UUID, int, int) (Decision, error)
}
type Bucket struct {
	client *redis.Client
	prefix string
}

func Open(rawURL, namespace string) (*Bucket, error) {
	options, err := redis.ParseURL(rawURL)
	if err != nil {
		return nil, errors.New("invalid rate-limit Redis configuration")
	}
	options.ContextTimeoutEnabled = true
	options.DialTimeout = 100 * time.Millisecond
	options.ReadTimeout = 100 * time.Millisecond
	options.WriteTimeout = 100 * time.Millisecond
	options.PoolTimeout = 100 * time.Millisecond
	options.MaxRetries = -1
	if namespace == "" {
		namespace = "eventrelay:events"
	}
	return &Bucket{client: redis.NewClient(options), prefix: namespace + ":ratelimit:"}, nil
}
func (b *Bucket) Close() error { return b.client.Close() }

var script = redis.NewScript(`
local rate,burst=tonumber(ARGV[1]),tonumber(ARGV[2])
local clock=redis.call('TIME')
local now=tonumber(clock[1])*1000000+tonumber(clock[2])
local old=redis.call('HMGET',KEYS[1],'balance','at')
local balance=tonumber(old[1]) or burst
local at=tonumber(old[2]) or now
if balance~=balance or at~=at or balance<0 or at<0 then return redis.error_reply('invalid bucket state') end
balance=math.min(burst,balance+math.max(0,now-at)*rate/1000000)
local allowed,wait=0,math.max(1,math.ceil((1-balance)*1000000/rate))
if balance>=1 then allowed=1;balance=balance-1;wait=0 end
redis.call('HSET',KEYS[1],'balance',string.format('%.17g',balance),'at',string.format('%.0f',now))
redis.call('PEXPIRE',KEYS[1],math.ceil(burst*1000/rate)+1000)
return {allowed,wait}
`)

func (b *Bucket) Allow(parent context.Context, tenant uuid.UUID, rate, burst int) (Decision, error) {
	if err := parent.Err(); err != nil {
		return Decision{}, err
	}
	if tenant == uuid.Nil || rate < 1 || rate > 100000 || burst < 1 || burst > 100000 {
		return Decision{}, errors.New("invalid tenant admission policy")
	}
	ctx, cancel := context.WithTimeout(parent, 100*time.Millisecond)
	defer cancel()
	result, err := script.Run(ctx, b.client, []string{b.prefix + tenant.String()}, rate, burst).Result()
	if parent.Err() != nil {
		return Decision{}, parent.Err()
	}
	if err != nil {
		return Decision{Allowed: true, Degraded: true}, nil
	}
	values, ok := result.([]any)
	if !ok || len(values) != 2 {
		return Decision{Allowed: true, Degraded: true}, nil
	}
	allowed, aOK := values[0].(int64)
	wait, wOK := values[1].(int64)
	if !aOK || !wOK || (allowed != 0 && allowed != 1) || wait < 0 || wait > 1000000 || (allowed == 0 && wait == 0) {
		return Decision{Allowed: true, Degraded: true}, nil
	}
	return Decision{Allowed: allowed == 1, RetryAfter: time.Duration(wait) * time.Microsecond}, nil
}
