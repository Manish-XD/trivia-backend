package api

import (
	"log"
	"net/http"

	"github.com/gorilla/websocket"
	"github.com/labstack/echo/v4"

	"trivia-backend/internal/game"
	"trivia-backend/internal/protocol"
)

// upgrader turns a normal HTTP GET request into a long-lived WebSocket
// connection. It's the gorilla/websocket object that performs the protocol
// "upgrade" handshake.
var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,

	// CheckOrigin decides which web pages are allowed to open a socket to us.
	// During development we return true (allow everyone) so tools like websocat
	// and a local React dev server can connect. IMPORTANT: before deploying with
	// a real frontend, tighten this to only allow your site's origin — otherwise
	// any website could open sockets to your server on your users' behalf.
	CheckOrigin: func(r *http.Request) bool { return true },
}

// serveWS handles "GET /ws?code=...&playerId=...&token=...".
//
// The full connect handshake is:
//  1. The browser has ALREADY called POST /rooms or /rooms/:code/join over REST,
//     which gave it a roomCode, playerId, and secret token.
//  2. It now opens this WebSocket, passing those three values in the query string.
//  3. We authenticate them, upgrade the connection, and attach it to the room.
func (h *Handlers) serveWS(c echo.Context) error {
	// --- 1. Read and check the identity params (BEFORE upgrading) ------------
	// We validate first so that, on failure, we can return a normal HTTP error
	// (JSON) instead of having to speak the WebSocket protocol.
	code := c.QueryParam("code")
	playerID := c.QueryParam("playerId")
	token := c.QueryParam("token")

	room, ok := h.Hub.Get(code)
	if !ok {
		return echo.NewHTTPError(http.StatusNotFound, "room not found")
	}
	player, ok := room.Authenticate(playerID, token)
	if !ok {
		return echo.NewHTTPError(http.StatusUnauthorized, "invalid player or token")
	}

	// --- 2. Upgrade the HTTP connection to a WebSocket -----------------------
	conn, err := upgrader.Upgrade(c.Response().Writer, c.Request(), nil)
	if err != nil {
		// Upgrade already wrote an HTTP error response if it failed, so we just
		// log and return.
		log.Printf("ws upgrade failed for room %s: %v", code, err)
		return nil
	}

	// --- 3. Attach the connection to the room --------------------------------
	// Create the Client wrapper, then attach. Only if attach succeeds do we start
	// the read/write pumps (see NewClient's comment for why the order matters).
	client := game.NewClient(conn, room, player)
	if err := room.Attach(player, client); err != nil {
		// Attach can fail if the room just closed or this player is already
		// connected on another socket. Tell the browser why, then close.
		msg, _ := protocol.NewMessage(protocol.TypeError, protocol.Error{Message: err.Error()})
		_ = conn.WriteMessage(websocket.TextMessage, msg)
		_ = conn.Close()
		return nil
	}

	client.Start()
	return nil // the connection now lives on in its own goroutines
}
