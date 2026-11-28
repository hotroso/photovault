package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// Redis wraps a go-redis client with a dedicated key prefix to avoid colliding with Immich data.
type Redis struct {
	client *redis.Client
	prefix string
}

// NewRedis connects to Redis. An empty addr returns a no-op store (optional for M0-M1).
func NewRedis(ctx context.Context, addr, password string, db int, prefix string) (*Redis, error) {
	if addr == "" {
		return &Redis{prefix: prefix}, nil
	}
	c := redis.NewClient(&redis.Options{
		Addr:     addr,
		Password: password,
		DB:       db,
	})
	if err := c.Ping(ctx).Err(); err != nil {
		return nil, fmt.Errorf("ping redis: %w", err)
	}
	return &Redis{client: c, prefix: prefix}, nil
}

func (r *Redis) enabled() bool { return r != nil && r.client != nil }

func (r *Redis) key(parts ...string) string {
	k := r.prefix
	for i, p := range parts {
		if i > 0 {
			k += ":"
		}
		k += p
	}
	return k
}

// Close closes the underlying Redis client.
func (r *Redis) Close() error {
	if r.enabled() {
		return r.client.Close()
	}
	return nil
}

var errNoRedis = errors.New("redis not configured")

// ---- Login Flow v2: poll token ----

// PollState holds the state of a pending Login Flow v2 session.
type PollState struct {
	LoginToken string // token embedded in /login/v2/flow/{token}
	Granted    bool   // whether the user has clicked "Grant access"
	AppPass    string // app password generated upon grant
}

// SavePoll stores poll state keyed by pollToken with a TTL (Nextcloud spec: 20 minutes).
func (r *Redis) SavePoll(ctx context.Context, pollToken string, st PollState, ttl time.Duration) error {
	if !r.enabled() {
		return errNoRedis
	}
	key := r.key("poll", pollToken)
	fields := map[string]any{
		"login_token": st.LoginToken,
		"granted":     boolToStr(st.Granted),
		"app_pass":    st.AppPass,
	}
	if err := r.client.HSet(ctx, key, fields).Err(); err != nil {
		return err
	}
	return r.client.Expire(ctx, key, ttl).Err()
}

// GetPoll reads poll state. Returns ok=false if the token does not exist or has expired.
func (r *Redis) GetPoll(ctx context.Context, pollToken string) (PollState, bool, error) {
	if !r.enabled() {
		return PollState{}, false, errNoRedis
	}
	key := r.key("poll", pollToken)
	m, err := r.client.HGetAll(ctx, key).Result()
	if err != nil {
		return PollState{}, false, err
	}
	if len(m) == 0 {
		return PollState{}, false, nil
	}
	return PollState{
		LoginToken: m["login_token"],
		Granted:    m["granted"] == "1",
		AppPass:    m["app_pass"],
	}, true, nil
}

// FindPollByLoginToken finds the pollToken associated with a loginToken (used on the grant page).
// Scanning by prefix is acceptable for a single-user LAN setup with very few active sessions.
func (r *Redis) FindPollByLoginToken(ctx context.Context, loginToken string) (string, PollState, bool, error) {
	if !r.enabled() {
		return "", PollState{}, false, errNoRedis
	}
	iter := r.client.Scan(ctx, 0, r.key("poll", "*"), 100).Iterator()
	for iter.Next(ctx) {
		full := iter.Val()
		m, err := r.client.HGetAll(ctx, full).Result()
		if err != nil {
			return "", PollState{}, false, err
		}
		if m["login_token"] == loginToken {
			pollToken := full[len(r.key("poll", "")):]
			return pollToken, PollState{
				LoginToken: m["login_token"],
				Granted:    m["granted"] == "1",
				AppPass:    m["app_pass"],
			}, true, nil
		}
	}
	if err := iter.Err(); err != nil {
		return "", PollState{}, false, err
	}
	return "", PollState{}, false, nil
}

// DeletePoll removes a poll session after credentials have been returned (spec: 200 only once).
func (r *Redis) DeletePoll(ctx context.Context, pollToken string) error {
	if !r.enabled() {
		return errNoRedis
	}
	return r.client.Del(ctx, r.key("poll", pollToken)).Err()
}

// ---- App password ----

// SaveAppPassword persists a valid app password (no TTL; valid until revoked).
func (r *Redis) SaveAppPassword(ctx context.Context, appPass, loginName string) error {
	if !r.enabled() {
		return errNoRedis
	}
	return r.client.Set(ctx, r.key("apppass", appPass), loginName, 0).Err()
}

// CheckAppPassword returns loginName if appPass is valid, or ok=false otherwise.
func (r *Redis) CheckAppPassword(ctx context.Context, appPass string) (string, bool, error) {
	if !r.enabled() {
		return "", false, errNoRedis
	}
	v, err := r.client.Get(ctx, r.key("apppass", appPass)).Result()
	if errors.Is(err, redis.Nil) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

func boolToStr(b bool) string {
	if b {
		return "1"
	}
	return "0"
}
