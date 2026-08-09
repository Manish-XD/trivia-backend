package game

import (
	"context"
	"time"
)

// This file defines WHAT the game needs from a data store, as a Go interface.
// It does NOT mention Redis. The concrete Redis implementation lives in the
// internal/store package and is injected in main().
//
// Why an interface? Two reasons:
//  1. The game package stays free of the Redis library, so it's easy to read and
//     test (you could pass a fake Store in a unit test).
//  2. It documents, in one place, exactly the handful of operations the game
//     relies on Redis for: the leaderboard, presence, and sessions.

// ScoreEntry is one member of the leaderboard as read back from the store,
// already ordered highest-first by the caller of TopScores.
type ScoreEntry struct {
	Member string // the player's display name (we use the name as the set member)
	Score  int
}

// TTLs for the different kinds of data we keep in Redis.
const (
	// PresenceTTL: a presence key auto-expires this long after the last refresh.
	// If a player's connection dies and stops refreshing, the key vanishes on
	// its own — that's how we'll detect disconnects in Step 5.
	PresenceTTL = 30 * time.Second

	// SessionTTL: how long a player's session (for rejoin-after-refresh) lives.
	SessionTTL = 1 * time.Hour

	// FinishedLeaderboardTTL: after a game ends we keep the final leaderboard
	// around briefly (so late viewers/tools can read it) and let it expire,
	// rather than leaking keys in Redis forever.
	FinishedLeaderboardTTL = 1 * time.Hour
)

// Store is the set of operations the game needs from Redis.
//
//   - Leaderboard: a Redis SORTED SET per room. IncrScore adds points to a
//     member; TopScores reads them back already ranked. This is the canonical
//     use of a sorted set — the data structure keeps things ordered by score so
//     you never sort them yourself.
//   - Presence:   a short-TTL key per connected player.
//   - Sessions:   a token -> (room, player) record so a refreshed browser can
//     rejoin (used in Step 5).
type Store interface {
	// Leaderboard (sorted set)
	IncrScore(ctx context.Context, code, member string, delta int) error
	TopScores(ctx context.Context, code string) ([]ScoreEntry, error)
	ExpireLeaderboard(ctx context.Context, code string, ttl time.Duration) error

	// Presence (TTL keys)
	TouchPresence(ctx context.Context, code, playerID string, ttl time.Duration) error
	ClearPresence(ctx context.Context, code, playerID string) error

	// Sessions (rejoin support; wired up fully in Step 5)
	SaveSession(ctx context.Context, token, code, playerID string, ttl time.Duration) error
	LookupSession(ctx context.Context, token string) (code, playerID string, err error)
	DeleteSession(ctx context.Context, token string) error
}
