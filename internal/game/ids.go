package game

import (
	"crypto/rand"
	"encoding/hex"
)

// This file holds small helpers for generating random identifiers:
//   - room codes   (short, human-typable, e.g. "K7QP")
//   - player IDs   (longer, unique per player)
//   - tokens       (secret; proves "I am really this player")
//
// We use crypto/rand (not math/rand) so the values are unpredictable. For a
// token especially, you don't want someone guessing another player's token and
// impersonating them.

// roomCodeAlphabet intentionally leaves out characters that are easy to confuse
// when read aloud or typed: no 0/O, no 1/I/L. That makes codes friendlier to
// share verbally ("join with K-7-Q-P").
const roomCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// newRoomCode returns a short random code like "K7QP".
//
// How it works: we ask crypto/rand for `length` random bytes, then map each
// byte onto a character in our alphabet using the modulo operator (%). Modulo
// introduces a tiny statistical bias, which does not matter at all for a game
// room code, so we keep it simple.
func newRoomCode(length int) string {
	bytes := make([]byte, length)
	_, _ = rand.Read(bytes) // fills `bytes` with random data

	code := make([]byte, length)
	for i, b := range bytes {
		code[i] = roomCodeAlphabet[int(b)%len(roomCodeAlphabet)]
	}
	return string(code)
}

// newID returns a random hex string of nBytes bytes (so 2*nBytes characters).
// We use it for player IDs and secret tokens. hex encoding keeps the result
// URL-safe, which matters because tokens travel in the WebSocket URL's query
// string (e.g. /ws?...&token=abcd...).
func newID(nBytes int) string {
	bytes := make([]byte, nBytes)
	_, _ = rand.Read(bytes)
	return hex.EncodeToString(bytes)
}
