// Package store is the Redis implementation of the game's data needs.
//
// It is the ONLY place in the codebase that imports the Redis client library.
// Everything else talks to it through the game.Store interface, so the game
// logic never has to know Redis specifics.
package store

import (
	"context"
	"errors"
	"time"

	"github.com/redis/go-redis/v9"

	"trivia-backend/internal/game"
)

// ErrNoSession is returned by LookupSession when the token isn't found (e.g. it
// expired). Callers treat this as "no valid session to rejoin".
var ErrNoSession = errors.New("session not found")

// Redis holds the connection to the Redis server.
type Redis struct {
	c *redis.Client
}

// New connects to Redis at addr (e.g. "localhost:6379") and verifies the
// connection with a PING. It returns an error if Redis is unreachable so the
// caller can fail fast with a clear message.
func New(addr string) (*Redis, error) {
	return connect(&redis.Options{Addr: addr})
}

// NewFromURL connects using a full Redis connection URL, e.g.
// "redis://:password@host:6379/0" or "rediss://..." for TLS. Managed providers
// (like Render's Key Value) hand you a URL like this. It parses the URL into
// connection options — including any password and TLS — then connects.
func NewFromURL(url string) (*Redis, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, err
	}
	return connect(opt)
}

// connect builds a client from the given options and verifies it with a PING.
func connect(opt *redis.Options) (*Redis, error) {
	client := redis.NewClient(opt)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := client.Ping(ctx).Err(); err != nil {
		return nil, err
	}
	return &Redis{c: client}, nil
}

// Close releases the connection pool.
func (r *Redis) Close() error { return r.c.Close() }

// opTimeout bounds every individual Redis call so a network hiccup can't hang
// the game forever.
const opTimeout = 2 * time.Second

func withTimeout(parent context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(parent, opTimeout)
}

// --- key naming --------------------------------------------------------------
// We namespace every key by kind and room so it's easy to inspect in redis-cli
// (e.g. `KEYS lb:*`, `TTL presence:AK2C:...`).

func lbKey(code string) string                 { return "lb:" + code }
func presenceKey(code, playerID string) string { return "presence:" + code + ":" + playerID }
func sessionKey(token string) string           { return "session:" + token }

// --- leaderboard: a Redis SORTED SET per room --------------------------------

// IncrScore adds delta points to a member's score in the room's sorted set.
// Redis command: ZINCRBY lb:<code> <delta> <member>. If the member doesn't
// exist yet, Redis creates it starting from 0 — so this doubles as "ensure this
// player is on the board".
func (r *Redis) IncrScore(ctx context.Context, code, member string, delta int) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	return r.c.ZIncrBy(ctx, lbKey(code), float64(delta), member).Err()
}

// TopScores reads the whole leaderboard back, highest score first.
// Redis command: ZREVRANGE lb:<code> 0 -1 WITHSCORES. The sorted set hands us
// the members already ordered — we never sort in Go.
func (r *Redis) TopScores(ctx context.Context, code string) ([]game.ScoreEntry, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	rows, err := r.c.ZRevRangeWithScores(ctx, lbKey(code), 0, -1).Result()
	if err != nil {
		return nil, err
	}

	entries := make([]game.ScoreEntry, 0, len(rows))
	for _, row := range rows {
		member, _ := row.Member.(string)
		entries = append(entries, game.ScoreEntry{Member: member, Score: int(row.Score)})
	}
	return entries, nil
}

// ExpireLeaderboard sets a TTL on the room's leaderboard so finished games don't
// pile up in Redis forever. Redis command: EXPIRE lb:<code> <ttl>.
func (r *Redis) ExpireLeaderboard(ctx context.Context, code string, ttl time.Duration) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	return r.c.Expire(ctx, lbKey(code), ttl).Err()
}

// --- presence: a short-lived TTL key per connected player --------------------

// TouchPresence (re)sets a presence key with a fresh TTL. Called when a player
// connects and refreshed periodically. Redis command: SET presence:... "1" EX <ttl>.
func (r *Redis) TouchPresence(ctx context.Context, code, playerID string, ttl time.Duration) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	return r.c.Set(ctx, presenceKey(code, playerID), "1", ttl).Err()
}

// ClearPresence removes a presence key immediately (a clean disconnect).
// Redis command: DEL presence:...
func (r *Redis) ClearPresence(ctx context.Context, code, playerID string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	return r.c.Del(ctx, presenceKey(code, playerID)).Err()
}

// --- sessions: token -> (room, player), for rejoin --------------------------

// SaveSession stores a token that maps back to a room + player, with a TTL.
// We use a small hash so the two fields live under one key.
// Redis commands: HSET session:<token> code <code> playerId <id>; EXPIRE ... <ttl>.
func (r *Redis) SaveSession(ctx context.Context, token, code, playerID string, ttl time.Duration) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	key := sessionKey(token)
	if err := r.c.HSet(ctx, key, map[string]any{"code": code, "playerId": playerID}).Err(); err != nil {
		return err
	}
	return r.c.Expire(ctx, key, ttl).Err()
}

// LookupSession returns the room + player a token maps to, or ErrNoSession if
// the token is unknown/expired. Redis command: HGETALL session:<token>.
func (r *Redis) LookupSession(ctx context.Context, token string) (code, playerID string, err error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()

	vals, err := r.c.HGetAll(ctx, sessionKey(token)).Result()
	if err != nil {
		return "", "", err
	}
	if len(vals) == 0 {
		return "", "", ErrNoSession
	}
	return vals["code"], vals["playerId"], nil
}

// DeleteSession removes a session (e.g. when its room closes).
// Redis command: DEL session:<token>.
func (r *Redis) DeleteSession(ctx context.Context, token string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	return r.c.Del(ctx, sessionKey(token)).Err()
}
