package game

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
)

// The Hub is the top-level registry of all active rooms. Think of it as the
// front desk: it hands out new rooms, finds existing ones by code, and removes
// them when they close.
//
// Like Room, the Hub is touched by many goroutines (every REST request, every
// new WebSocket), so a mutex guards its map.
type Hub struct {
	mu    sync.Mutex
	rooms map[string]*Room // keyed by room code
	bank  *QuestionBank    // source of questions for new rooms
	store Store            // Redis (leaderboard, presence, sessions)
}

// Errors the Hub can return to the REST layer, which turns them into HTTP
// responses.
var (
	ErrRoomNotFound = errors.New("room not found")
	ErrRoomFull     = errors.New("room is full")
	ErrGameStarted  = errors.New("game already started")
	ErrNameTaken    = errors.New("name already taken in this room")
)

// NewHub creates an empty hub backed by the given question bank and store.
// main() creates exactly one of these and shares it with all the HTTP handlers.
func NewHub(bank *QuestionBank, store Store) *Hub {
	return &Hub{
		rooms: make(map[string]*Room),
		bank:  bank,
		store: store,
	}
}

// CreateRoom makes a brand-new room for the given topic, adds the creator as the
// host, and returns both the room and the host Player (whose ID + Token the
// caller sends back to the browser).
func (h *Hub) CreateRoom(hostName, topic string) (*Room, *Player) {
	h.mu.Lock()
	defer h.mu.Unlock()

	// Generate a room code that isn't already in use. Collisions are rare, but
	// looping until we find a free one is cheap and correct.
	code := newRoomCode(4)
	for _, taken := h.rooms[code]; taken; _, taken = h.rooms[code] {
		code = newRoomCode(4)
	}

	// Choose the questions for this game up front (shuffled, up to the game's
	// question count) and hand them to the room.
	questions := h.bank.Pick(topic, QuestionsPerGame)
	room := newRoom(h, code, topic, questions, h.store)

	// The host is a normal player, just flagged IsHost. We add them under the
	// room's own lock for consistency, though nothing else can see this room
	// yet.
	room.mu.Lock()
	host := room.addPlayerLocked(hostName, true)
	room.mu.Unlock()

	h.rooms[code] = room
	log.Printf("hub: created room %s (topic=%s, host=%q)", code, topic, hostName)

	// Save a session so this player can rejoin after a refresh (used in Step 5).
	h.saveSession(host, code)
	return room, host
}

// Join validates that a room can be joined and, if so, adds a new (non-host)
// player to it, returning the room and the new Player.
//
// It enforces two of the user's rules: at most MaxPlayers per room, and you
// can't join a game that has already started.
func (h *Hub) Join(code, name string) (*Room, *Player, error) {
	h.mu.Lock()
	room, ok := h.rooms[code]
	h.mu.Unlock()
	if !ok {
		return nil, nil, ErrRoomNotFound
	}

	// From here we work under the ROOM's lock, because we're changing the
	// room's player set.
	room.mu.Lock()
	defer room.mu.Unlock()

	if room.closed || room.state != StateLobby {
		return nil, nil, ErrGameStarted
	}
	if len(room.players) >= MaxPlayers {
		return nil, nil, ErrRoomFull
	}
	// Names must be unique within a room: we use the player's name as the
	// leaderboard member (the Redis sorted-set member), so two identical names
	// would merge into one score line.
	for _, existing := range room.players {
		if strings.EqualFold(existing.Name, name) {
			return nil, nil, ErrNameTaken
		}
	}

	player := room.addPlayerLocked(name, false)
	log.Printf("hub: player %q joined room %s", name, code)

	// Save a session so this player can rejoin after a refresh (used in Step 5).
	h.saveSession(player, code)
	return room, player, nil
}

// saveSession records token -> (room, player) in the store so a refreshed
// browser can rejoin. Best-effort: a store hiccup shouldn't block joining, so we
// only log failures.
func (h *Hub) saveSession(p *Player, code string) {
	if h.store == nil {
		return
	}
	if err := h.store.SaveSession(context.Background(), p.Token, code, p.ID, SessionTTL); err != nil {
		log.Printf("hub: could not save session for %q in room %s: %v", p.Name, code, err)
	}
}

// Rejoin recovers a player's identity from a session token. A browser that
// refreshed may have kept only its token (in localStorage); this looks the token
// up in Redis to find which room + player it belongs to, then returns that
// still-live player so the caller can reconnect the WebSocket.
//
// It fails if the token is unknown/expired (ErrRoomNotFound) or the room has
// since closed / the player was already removed after the grace period.
func (h *Hub) Rejoin(token string) (*Room, *Player, error) {
	if h.store == nil {
		return nil, nil, ErrRoomNotFound
	}

	code, playerID, err := h.store.LookupSession(context.Background(), token)
	if err != nil {
		return nil, nil, ErrRoomNotFound
	}

	room, ok := h.Get(code)
	if !ok {
		return nil, nil, ErrRoomNotFound
	}

	// Confirm the token still matches a player in that room (they might have been
	// removed after the grace period, or the room reused — belt and suspenders).
	player, ok := room.Authenticate(playerID, token)
	if !ok {
		return nil, nil, ErrRoomNotFound
	}
	return room, player, nil
}

// Get looks up a room by code. The WebSocket handler uses it to find the room a
// connecting player claims to belong to.
func (h *Hub) Get(code string) (*Room, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	room, ok := h.rooms[code]
	return room, ok
}

// remove deletes a room from the hub. A Room calls this on itself when it closes
// (e.g. the host left). It's safe to call even if the room is already gone.
func (h *Hub) remove(code string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.rooms, code)
	log.Printf("hub: removed room %s", code)
}
