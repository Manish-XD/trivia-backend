package game

import (
	"context"
	"encoding/json"
	"log"
	"sync"
	"time"

	"trivia-backend/internal/protocol"
)

// MaxPlayers is the most people allowed in one room (including the host).
const MaxPlayers = 4

// GracePeriod is how long we wait after a connection drops before we treat it as
// a real departure. A short blip or a page refresh reconnects within this window
// and nothing is lost; only if the player is still gone after it do we remove
// them (or, for the host, close the room). A package variable so a demo/test can
// shorten it.
var GracePeriod = 8 * time.Second

// State is the phase a room is in. For Step 1 a room is always in the lobby;
// later steps add the in-game and finished phases. Modeling this as an explicit
// type (instead of scattered booleans) keeps the game logic clear.
type State string

const (
	StateLobby      State = "lobby"       // waiting for players; host hasn't started yet
	StateInProgress State = "in_progress" // a game is running
	StateFinished   State = "finished"    // game over; final leaderboard shown
	StateClosed     State = "closed"      // room is dead (host left / game over)
)

// Player is one participant in a room.
//
// Important subtlety: a Player exists as soon as they POST to create/join the
// room (that's when we hand out their ID and token). But their live WebSocket
// connection attaches a moment later, when the browser opens the socket. So
// `client` is nil until that happens — a Player can exist without being
// connected yet.
type Player struct {
	ID     string  // unique within the room
	Name   string  // display name the player chose
	IsHost bool    // true for exactly one player: the room creator
	Token  string  // secret; the WebSocket must present it to attach (and to rejoin)
	client *Client // the live connection, or nil if not connected yet

	// --- grace-period tracking (Step 5) ---
	// When a connection drops we don't remove the player immediately; we start a
	// grace timer. discSeq is bumped on every disconnect/reconnect so a timer
	// that fires late (after the player already came back) can tell it's stale
	// and do nothing.
	graceTimer *time.Timer
	discSeq    int
}

// Room is a single game lobby. It owns the set of players and coordinates who
// receives which messages.
//
// CONCURRENCY: methods on a Room can be called from several goroutines at once
// (each connection has its own read goroutine, plus the REST handlers). So a
// mutex `mu` guards every access to the mutable fields (players, state, closed).
// The rule we follow: any method that reads or writes those fields must hold mu.
// Helper methods whose names end in "Locked" ASSUME the caller already holds mu.
type Room struct {
	Code   string
	Topic  string
	HostID string

	mu      sync.Mutex
	state   State
	players map[string]*Player // keyed by Player.ID
	closed  bool               // once true, the room is dead and removed from the hub

	// --- gameplay state (added in Step 2) ---
	questions []Question     // the questions this game will ask (chosen at creation)
	scores    map[string]int // running score per player id
	current   *questionRound // the question currently being asked, or nil

	hub   *Hub  // back-reference so the room can remove itself when it closes
	store Store // Redis (leaderboard, presence, sessions)
}

// newRoom builds an empty room in the lobby state. Only the Hub calls this.
func newRoom(hub *Hub, code, topic string, questions []Question, store Store) *Room {
	return &Room{
		Code:      code,
		Topic:     topic,
		state:     StateLobby,
		players:   make(map[string]*Player),
		scores:    make(map[string]int),
		questions: questions,
		hub:       hub,
		store:     store,
	}
}

// addPlayerLocked creates a Player, stores it, and returns it.
// Caller must hold mu. Used by the Hub while creating/joining a room.
func (r *Room) addPlayerLocked(name string, isHost bool) *Player {
	p := &Player{
		ID:     newID(8), // 16 hex chars
		Name:   name,
		IsHost: isHost,
		Token:  newID(16), // 32 hex chars — the secret
	}
	r.players[p.ID] = p
	if isHost {
		r.HostID = p.ID
	}
	return p
}

// Authenticate checks that the (playerID, token) pair matches a real player in
// this room. The WebSocket handler calls it before upgrading the connection, so
// a stranger can't attach to a room they were never authorized to join.
func (r *Room) Authenticate(playerID, token string) (*Player, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	p, ok := r.players[playerID]
	if !ok || p.Token != token {
		return nil, false
	}
	return p, true
}

// Attach connects a live Client to an already-authenticated Player. It handles
// BOTH cases with the same code:
//   - a first connection (the player just created/joined), and
//   - a REJOIN during the grace period (a refreshed/blipped player coming back).
//
// It only rejects if the player is CURRENTLY connected on another live socket
// (p.client != nil) — that's a genuine duplicate, not a rejoin.
func (r *Room) Attach(p *Player, c *Client) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return errRoomClosed
	}
	if p.client != nil {
		return errAlreadyConnected
	}

	p.client = c

	// This is a (re)connection, so cancel any pending grace timer and bump the
	// sequence number so a timer that's about to fire treats itself as stale.
	p.discSeq++
	if p.graceTimer != nil {
		p.graceTimer.Stop()
		p.graceTimer = nil
	}
	log.Printf("room %s: player %q (%s) connected", r.Code, p.Name, p.ID)

	// Mark the player present in Redis (a TTL key). Done in a goroutine so the
	// Redis round-trip never blocks while we hold the room lock.
	go r.touchPresence(p.ID)

	// If a rejoin lands mid-question, immediately resend the current question so
	// the returning player can answer it (using the SAME absolute deadline, so
	// their countdown stays in sync).
	if r.current != nil {
		q := r.current.question
		msg, _ := protocol.NewMessage(protocol.TypeQuestion, protocol.Question{
			Index:          r.current.index,
			Number:         r.current.index + 1,
			Total:          len(r.questions),
			Text:           q.Text,
			Options:        q.Options,
			DeadlineUnixMs: r.current.deadline.UnixMilli(),
		})
		trySend(c, msg)
	}

	// Everyone should now see the updated player list.
	r.broadcastLobbyLocked()
	return nil
}

// touchPresence (re)sets this player's presence key with a fresh TTL. Best-effort.
func (r *Room) touchPresence(playerID string) {
	if r.store == nil {
		return
	}
	if err := r.store.TouchPresence(context.Background(), r.Code, playerID, PresenceTTL); err != nil {
		log.Printf("room %s: touch presence failed for %s: %v", r.Code, playerID, err)
	}
}

// clearPresence removes this player's presence key immediately. Best-effort.
func (r *Room) clearPresence(playerID string) {
	if r.store == nil {
		return
	}
	if err := r.store.ClearPresence(context.Background(), r.Code, playerID); err != nil {
		log.Printf("room %s: clear presence failed for %s: %v", r.Code, playerID, err)
	}
}

// detach is called when a player's connection drops (they closed the tab, lost
// network, or sent a "leave" message).
//
// It does NOT immediately remove the player or close the room. Instead it starts
// a GRACE PERIOD: the player is marked disconnected (client = nil) but kept in
// the room, and a timer is armed. If they reconnect within GracePeriod, Attach
// cancels the timer and nothing is lost. If the timer fires, graceExpired
// applies the real consequence.
func (r *Room) detach(p *Player) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.closed {
		return // room already gone; nothing to do
	}
	if p.client == nil {
		return // already in the grace period; ignore duplicate signals
	}

	// Mark disconnected and remove the live socket reference.
	p.client = nil
	p.discSeq++
	seq := p.discSeq
	log.Printf("room %s: player %q (%s) disconnected — %s grace period started",
		r.Code, p.Name, p.ID, GracePeriod)

	// They're not connected anymore, so drop their presence key. (Attach will
	// re-add it if they come back.)
	go r.clearPresence(p.ID)

	// Show everyone that this player is now (temporarily) disconnected.
	r.broadcastLobbyLocked()

	// Arm the grace timer. When it fires, graceExpired checks seq to confirm the
	// player is still gone before doing anything.
	p.graceTimer = time.AfterFunc(GracePeriod, func() {
		r.graceExpired(p, seq)
	})
}

// graceExpired runs when a disconnected player's grace period ends without them
// coming back. It applies the real consequence: the host leaving closes the
// room; anyone else is simply removed.
func (r *Room) graceExpired(p *Player, seq int) {
	r.mu.Lock()

	// Bail out if the situation changed while the timer was pending:
	//   - room already closed, or
	//   - the player reconnected (client set, or a newer disconnect bumped seq).
	if r.closed || p.client != nil || p.discSeq != seq {
		r.mu.Unlock()
		return
	}

	delete(r.players, p.ID)
	log.Printf("room %s: player %q (%s) grace expired — removed", r.Code, p.Name, p.ID)

	// Their session can go too (they're really gone now).
	go r.deleteSession(p.Token)

	if p.IsHost {
		// Host really left -> close the room. Remove from the hub after releasing
		// the lock (consistent lock order: hub before room).
		r.closeLocked("host left the room")
		r.mu.Unlock()
		r.hub.remove(r.Code)
		return
	}

	// A normal player is gone for good: refresh everyone's lobby view.
	r.broadcastLobbyLocked()
	r.mu.Unlock()
}

// deleteSession removes a player's rejoin session from the store. Best-effort.
func (r *Room) deleteSession(token string) {
	if r.store == nil {
		return
	}
	if err := r.store.DeleteSession(context.Background(), token); err != nil {
		log.Printf("room %s: delete session failed: %v", r.Code, err)
	}
}

// closeLocked shuts the room down: notify everyone, then close each connection.
// Caller must hold mu. Guarded by the `closed` flag so it only runs once.
func (r *Room) closeLocked(reason string) {
	if r.closed {
		return
	}
	r.closed = true
	r.state = StateClosed

	// Tell everyone still connected why the room is ending.
	msg, _ := protocol.NewMessage(protocol.TypeRoomClosed, protocol.RoomClosed{Reason: reason})
	for _, p := range r.players {
		// Clean up this player's presence key now, rather than waiting for it to
		// expire. (Their own detach may return early once the room is closed.)
		go r.clearPresence(p.ID)

		if p.client != nil {
			// Try to deliver the "room closed" note, then close the client's
			// send channel. Closing send makes that client's write pump send a
			// WebSocket close frame and stop.
			trySend(p.client, msg)
			p.client.closeSend()
		}
	}
	// Drop all players; the room is finished.
	r.players = make(map[string]*Player)
	log.Printf("room %s: closed (%s)", r.Code, reason)
}

// broadcastLobbyLocked sends the current lobby snapshot to every connected
// player. Caller must hold mu.
func (r *Room) broadcastLobbyLocked() {
	update := protocol.LobbyUpdate{
		RoomCode: r.Code,
		Topic:    r.Topic,
		HostID:   r.HostID,
		Players:  r.playerInfosLocked(),
	}
	msg, err := protocol.NewMessage(protocol.TypeLobbyUpdate, update)
	if err != nil {
		return
	}
	r.broadcastRawLocked(msg)
}

// broadcastRawLocked sends already-encoded bytes to every connected player.
// Caller must hold mu. This is the shared primitive used by both the lobby and
// the game engine to reach everyone in the room.
func (r *Room) broadcastRawLocked(msg []byte) {
	for _, p := range r.players {
		if p.client != nil {
			trySend(p.client, msg)
		}
	}
}

// sendTo delivers a single message to one specific player (e.g. an answer_ack).
// It locks internally, so callers must NOT already hold mu.
func (r *Room) sendTo(p *Player, msgType string, payload any) {
	msg, err := protocol.NewMessage(msgType, payload)
	if err != nil {
		return
	}
	r.mu.Lock()
	if p.client != nil {
		trySend(p.client, msg)
	}
	r.mu.Unlock()
}

// playerInfosLocked builds the public, safe-to-share list of players.
// Caller must hold mu.
func (r *Room) playerInfosLocked() []protocol.PlayerInfo {
	infos := make([]protocol.PlayerInfo, 0, len(r.players))
	for _, p := range r.players {
		infos = append(infos, protocol.PlayerInfo{
			ID:        p.ID,
			Name:      p.Name,
			IsHost:    p.IsHost,
			Connected: p.client != nil, // false while in the grace period
		})
	}
	return infos
}

// handleMessage processes one message a player sent us over the WebSocket.
// For Step 1 the only meaningful client message is "leave"; the game-related
// ones (start_game, submit_answer) are wired up in later steps.
func (r *Room) handleMessage(p *Player, env protocol.Envelope) {
	switch env.Type {
	case protocol.TypeLeave:
		// Treat an explicit leave the same as a disconnect.
		r.detach(p)

	case protocol.TypeStartGame:
		// Only the host may start, and only from the lobby.
		r.startGame(p)

	case protocol.TypeSubmitAnswer:
		var sa protocol.SubmitAnswer
		if err := json.Unmarshal(env.Payload, &sa); err != nil {
			log.Printf("room %s: bad submit_answer from %q: %v", r.Code, p.Name, err)
			return
		}
		r.submitAnswer(p, sa)

	default:
		// Unknown/not-yet-handled type. Log it and move on rather than crash.
		log.Printf("room %s: player %q sent unhandled message type %q", r.Code, p.Name, env.Type)
	}
}

// playerCount returns how many players are currently in the room (locking
// internally, so it's safe to call from anywhere).
func (r *Room) playerCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.players)
}
