// Package api holds the HTTP layer: the REST endpoints (this file) and the
// WebSocket upgrade handler (ws.go). It translates between the outside world
// (HTTP/JSON) and our game package (rooms, players).
package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"trivia-backend/internal/game"
)

// Handlers bundles the dependencies the HTTP handlers need — right now just the
// Hub. We attach the handler methods to this struct so they can reach the hub
// without using global variables.
type Handlers struct {
	Hub *game.Hub
}

// NewHandlers builds a Handlers value.
func NewHandlers(hub *game.Hub) *Handlers {
	return &Handlers{Hub: hub}
}

// Register wires every route onto the given Echo instance. main() calls this.
func (h *Handlers) Register(e *echo.Echo) {
	e.GET("/health", h.health)
	e.GET("/topics", h.listTopics)
	e.POST("/rooms", h.createRoom)
	e.POST("/rooms/:code/join", h.joinRoom)
	e.POST("/rejoin", h.rejoin) // recover identity from a saved token after a refresh
	e.GET("/ws", h.serveWS)     // the WebSocket upgrade endpoint (see ws.go)
}

// --- request/response shapes -------------------------------------------------
//
// Echo can automatically decode a JSON request body into a struct (c.Bind) and
// encode a struct back into a JSON response (c.JSON). The `json:"..."` tags
// control the field names as they appear on the wire.

type createRoomRequest struct {
	Name  string `json:"name"`
	Topic string `json:"topic"`
}

// roomIdentity is what we return after create/join: everything the browser needs
// to then open the WebSocket. The token is secret to this player.
type roomIdentity struct {
	RoomCode string `json:"roomCode"`
	Topic    string `json:"topic"`
	PlayerID string `json:"playerId"`
	Token    string `json:"token"`
	IsHost   bool   `json:"isHost"`
}

type joinRoomRequest struct {
	Name string `json:"name"`
}

// --- handlers ----------------------------------------------------------------

// health is a copy of the Step 0 health check, now served through Echo so every
// route lives in one place.
func (h *Handlers) health(c echo.Context) error {
	return c.String(http.StatusOK, "ok")
}

// listTopics answers "GET /topics" with the list of categories.
func (h *Handlers) listTopics(c echo.Context) error {
	return c.JSON(http.StatusOK, game.Topics())
}

// createRoom answers "POST /rooms": the host creates a room for a topic.
func (h *Handlers) createRoom(c echo.Context) error {
	var req createRoomRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid JSON body")
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "name is required")
	}
	if !game.IsValidTopic(req.Topic) {
		return echo.NewHTTPError(http.StatusBadRequest, "unknown topic")
	}

	room, host := h.Hub.CreateRoom(name, req.Topic)
	return c.JSON(http.StatusCreated, roomIdentity{
		RoomCode: room.Code,
		Topic:    room.Topic,
		PlayerID: host.ID,
		Token:    host.Token,
		IsHost:   true,
	})
}

// joinRoom answers "POST /rooms/:code/join": a player joins an existing room.
func (h *Handlers) joinRoom(c echo.Context) error {
	code := strings.ToUpper(strings.TrimSpace(c.Param("code")))

	var req joinRoomRequest
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid JSON body")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "name is required")
	}

	room, player, err := h.Hub.Join(code, name)
	if err != nil {
		// Map our domain errors onto the right HTTP status codes so the client
		// can tell "no such room" (404) from "room full" (409).
		switch {
		case errors.Is(err, game.ErrRoomNotFound):
			return echo.NewHTTPError(http.StatusNotFound, "room not found")
		case errors.Is(err, game.ErrRoomFull):
			return echo.NewHTTPError(http.StatusConflict, "room is full")
		case errors.Is(err, game.ErrGameStarted):
			return echo.NewHTTPError(http.StatusConflict, "game already started")
		case errors.Is(err, game.ErrNameTaken):
			return echo.NewHTTPError(http.StatusConflict, "name already taken in this room")
		default:
			return echo.NewHTTPError(http.StatusInternalServerError, "could not join room")
		}
	}

	return c.JSON(http.StatusOK, roomIdentity{
		RoomCode: room.Code,
		Topic:    room.Topic,
		PlayerID: player.ID,
		Token:    player.Token,
		IsHost:   false,
	})
}

type rejoinRequest struct {
	Token string `json:"token"`
}

// rejoin answers "POST /rejoin": given a saved token, return the player's full
// identity so a refreshed browser can reconnect its WebSocket. Returns 404 if
// the token is unknown/expired or the room/player is gone.
func (h *Handlers) rejoin(c echo.Context) error {
	var req rejoinRequest
	if err := c.Bind(&req); err != nil || strings.TrimSpace(req.Token) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "token is required")
	}

	room, player, err := h.Hub.Rejoin(req.Token)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "no active session for that token")
	}

	return c.JSON(http.StatusOK, roomIdentity{
		RoomCode: room.Code,
		Topic:    room.Topic,
		PlayerID: player.ID,
		Token:    player.Token,
		IsHost:   player.IsHost,
	})
}
