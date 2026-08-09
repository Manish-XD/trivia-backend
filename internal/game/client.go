package game

import (
	"encoding/json"
	"errors"
	"log"
	"time"

	"github.com/gorilla/websocket"

	"trivia-backend/internal/protocol"
)

// A Client wraps ONE live WebSocket connection to ONE player's browser.
//
// The classic gorilla/websocket pattern (which we follow) gives each connection
// TWO goroutines:
//
//   - readPump:  loops forever READING messages the browser sends us.
//   - writePump: loops forever WRITING messages out to the browser, taking them
//     from the `send` channel.
//
// Why two goroutines and a channel instead of just writing directly? Because a
// gorilla connection is NOT safe for concurrent writes: if two goroutines wrote
// to it at once, the bytes would interleave and corrupt the stream. Funneling
// every outgoing message through the single `send` channel — drained by the one
// writePump goroutine — guarantees writes happen one at a time.
type Client struct {
	conn   *websocket.Conn
	send   chan []byte // outbound queue; writePump drains it
	room   *Room       // the room this connection belongs to
	player *Player     // which player this connection represents
}

// Errors returned when a connection cannot attach to a room.
var (
	errRoomClosed       = errors.New("room is closed")
	errAlreadyConnected = errors.New("player already connected")
)

// Tuning knobs for the connection. These are typical gorilla values.
const (
	// writeWait is the most time we allow for a single write to finish.
	writeWait = 10 * time.Second

	// pongWait is how long we wait to hear ANYTHING (including a pong reply)
	// before deciding the connection is dead.
	pongWait = 60 * time.Second

	// pingPeriod is how often we proactively send a ping. It must be shorter
	// than pongWait, otherwise we'd time out before our own ping round-trips.
	pingPeriod = (pongWait * 9) / 10

	// maxMessageSize caps how large an inbound message can be, so a buggy or
	// malicious client can't send us a gigabyte and exhaust memory.
	maxMessageSize = 4096

	// sendBuffer is how many outbound messages we can queue per client before
	// we consider them "too slow" and drop messages (see trySend).
	sendBuffer = 16
)

// NewClient creates a Client for an already-upgraded WebSocket connection.
//
// It does NOT start the read/write goroutines yet — the caller must first
// successfully attach this client to the room, THEN call Start(). Doing it in
// that order avoids a subtle bug: if we started the read pump before attaching
// and the attach were rejected (e.g. duplicate connection), the read pump's
// cleanup would detach the wrong player.
func NewClient(conn *websocket.Conn, room *Room, player *Player) *Client {
	return &Client{
		conn:   conn,
		send:   make(chan []byte, sendBuffer),
		room:   room,
		player: player,
	}
}

// Start launches the two pump goroutines. Call it only after attach succeeds.
func (c *Client) Start() {
	go c.writePump()
	go c.readPump()
}

// closeSend closes the outbound channel. That signals writePump to send a close
// frame and stop. It's only ever called by the room (while holding the room
// lock), so it runs exactly once per client.
func (c *Client) closeSend() {
	close(c.send)
}

// trySend queues a message for a client WITHOUT blocking.
//
// If the client's send buffer is full (a slow or stuck browser), we skip them
// rather than freezing the whole room waiting on one laggard. Dropping a lobby
// update for a stuck client is harmless — the next update supersedes it.
func trySend(c *Client, msg []byte) {
	select {
	case c.send <- msg:
		// queued successfully
	default:
		// buffer full: drop this message for this client
		log.Printf("room %s: dropping message for slow player %q", c.room.Code, c.player.Name)
	}
}

// readPump reads messages from the browser until the connection closes or errors.
//
// When it exits (for ANY reason — clean close, network drop, protocol error) the
// deferred cleanup detaches the player from the room and closes the socket. This
// single exit path is what makes "player closed their tab" and "player lost wifi"
// behave identically: the read fails, the loop ends, cleanup runs.
func (c *Client) readPump() {
	defer func() {
		c.room.detach(c.player)
		_ = c.conn.Close()
	}()

	// Guard rails: cap message size and require the peer to be alive.
	c.conn.SetReadLimit(maxMessageSize)
	_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
	// Each pong from the browser pushes the deadline forward, proving the
	// connection is still alive.
	c.conn.SetPongHandler(func(string) error {
		_ = c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, data, err := c.conn.ReadMessage()
		if err != nil {
			// Any error (including a normal close) ends the loop; the deferred
			// cleanup above handles detaching the player.
			break
		}

		// Decode just the envelope so we know the message type, then hand it to
		// the room to act on.
		var env protocol.Envelope
		if err := json.Unmarshal(data, &env); err != nil {
			log.Printf("room %s: bad JSON from player %q: %v", c.room.Code, c.player.Name, err)
			continue
		}
		c.room.handleMessage(c.player, env)
	}
}

// writePump drains the `send` channel and writes each message to the browser.
// It also sends periodic pings to keep the connection alive and to detect a peer
// that has silently gone away.
func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	// Refresh this player's Redis presence key well before its TTL expires, so it
	// stays alive for as long as the connection does. Done in a goroutine per
	// tick so the Redis round-trip never stalls the write loop.
	presenceTicker := time.NewTicker(PresenceTTL / 2)
	defer func() {
		ticker.Stop()
		presenceTicker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case <-presenceTicker.C:
			go c.room.touchPresence(c.player.ID)

		case msg, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if !ok {
				// The room closed our send channel: say goodbye politely with a
				// WebSocket close frame, then stop.
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return // write failed (peer gone) -> stop; readPump will clean up
			}

		case <-ticker.C:
			// Time to ping. If the write fails, the peer is gone.
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
