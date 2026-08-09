// Package protocol defines the "language" that the browser and the server speak
// to each other over the WebSocket connection.
//
// Every WebSocket message is a small JSON object with the SAME outer shape,
// which we call an "envelope":
//
//	{ "type": "lobby_update", "payload": { ...anything... } }
//
// The "type" tells the receiver what kind of message this is; the "payload"
// holds the data specific to that type. Keeping one consistent shape makes both
// sides easy to write: read the type, then decode the payload that goes with it.
//
// This package deliberately knows NOTHING about rooms, players, or Redis. It is
// just the vocabulary. That keeps it dependency-free so any other package can
// import it without creating import cycles.
package protocol

import "encoding/json"

// -----------------------------------------------------------------------------
// Message type names.
//
// We use string constants (instead of typing the raw strings everywhere) so the
// compiler catches typos and you can see every possible message in one place.
// -----------------------------------------------------------------------------

// Messages the SERVER sends TO the client (server -> browser).
const (
	// TypeLobbyUpdate is sent whenever the set of players in a room changes
	// (someone joined or left). Payload: LobbyUpdate.
	TypeLobbyUpdate = "lobby_update"

	// TypeRoomClosed is sent when the room is shutting down (e.g. the host
	// left). After this, the server closes the connection. Payload: RoomClosed.
	TypeRoomClosed = "room_closed"

	// TypeError reports that something the client asked for was invalid.
	// Payload: Error.
	TypeError = "error"

	// TypeGameStarted announces the game is beginning. Payload: GameStarted.
	TypeGameStarted = "game_started"

	// TypeQuestion pushes a new question with an absolute deadline. Payload: Question.
	TypeQuestion = "question"

	// TypeAnswerAck confirms (or rejects) a player's submitted answer.
	// Payload: AnswerAck.
	TypeAnswerAck = "answer_ack"

	// TypeReveal shows the correct answer and per-player points after a question
	// closes. Payload: Reveal.
	TypeReveal = "reveal"

	// TypeLeaderboard shows current standings (used at the halfway point and at
	// the end). Payload: Leaderboard. (Populated in Step 3.)
	TypeLeaderboard = "leaderboard"

	// TypeGameOver signals the game finished; the room is about to close.
	// Payload: Leaderboard (the final standings). (Populated in Step 3.)
	TypeGameOver = "game_over"
)

// Messages the CLIENT sends TO the server (browser -> server).
const (
	// TypeLeave lets a player voluntarily leave the room. (Just closing the
	// browser tab also works — the server notices the dropped connection.)
	TypeLeave = "leave"

	// The following are declared now but only handled in later steps, so you
	// can see the full protocol up front:

	// TypeStartGame is sent by the host to begin the game. (Handled in Step 2.)
	TypeStartGame = "start_game"

	// TypeSubmitAnswer carries a player's chosen answer. (Handled in Step 2/3.)
	TypeSubmitAnswer = "submit_answer"
)

// -----------------------------------------------------------------------------
// The envelope and the per-type payloads.
// -----------------------------------------------------------------------------

// Envelope is the outer wrapper every message shares.
//
// On the way IN, we decode the raw bytes into an Envelope, look at Type, and
// THEN decode Payload into the specific struct for that type. json.RawMessage
// means "leave these bytes undecoded for now" — we decode them in a second pass
// once we know the type.
type Envelope struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

// PlayerInfo is a public, safe-to-share view of a player. Note it does NOT
// include the secret token — only things every player is allowed to see.
type PlayerInfo struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	IsHost bool   `json:"isHost"`
	// Connected is false during a disconnect's grace period — the player is
	// temporarily gone (blip or refresh) but hasn't been removed yet.
	Connected bool `json:"connected"`
}

// LobbyUpdate is the snapshot of a room's lobby, sent to everyone in it.
type LobbyUpdate struct {
	RoomCode string       `json:"roomCode"`
	Topic    string       `json:"topic"`
	HostID   string       `json:"hostId"`
	Players  []PlayerInfo `json:"players"`
}

// RoomClosed explains why a room shut down.
type RoomClosed struct {
	Reason string `json:"reason"`
}

// Error is a human-readable problem description.
type Error struct {
	Message string `json:"message"`
}

// -----------------------------------------------------------------------------
// Gameplay payloads.
// -----------------------------------------------------------------------------

// GameStarted is sent once when the host starts the game.
type GameStarted struct {
	TotalQuestions int `json:"totalQuestions"`
}

// Question is one question pushed to every player.
//
// Crucially it does NOT include the correct answer — players only learn that in
// the Reveal after the question closes. It carries an absolute DeadlineUnixMs
// (milliseconds since the Unix epoch) so every client counts down to the SAME
// moment, regardless of small network delays. That's how we get a synchronized
// timer without trusting any client's clock-start.
type Question struct {
	Index          int      `json:"index"`          // 0-based position in this game
	Number         int      `json:"number"`         // 1-based, for display ("Question 3")
	Total          int      `json:"total"`          // total questions in the game
	Text           string   `json:"text"`           // the question
	Options        []string `json:"options"`        // the four choices
	DeadlineUnixMs int64    `json:"deadlineUnixMs"` // absolute answer deadline
}

// SubmitAnswer is what a player sends when they pick an option (client -> server).
type SubmitAnswer struct {
	QuestionIndex int `json:"questionIndex"` // which question they're answering
	OptionIndex   int `json:"optionIndex"`   // which option they chose (0-3)
}

// AnswerAck confirms receipt of an answer (or explains why it was rejected,
// e.g. it arrived after the deadline).
type AnswerAck struct {
	QuestionIndex int    `json:"questionIndex"`
	Accepted      bool   `json:"accepted"`
	Reason        string `json:"reason,omitempty"` // set only when Accepted is false
}

// PlayerResult is one player's outcome for a single question, included in Reveal.
type PlayerResult struct {
	PlayerID     string `json:"playerId"`
	Answered     bool   `json:"answered"`
	Correct      bool   `json:"correct"`
	PointsEarned int    `json:"pointsEarned"` // points from THIS question
	TotalScore   int    `json:"totalScore"`   // running total after this question
}

// Reveal is broadcast when a question closes: the correct answer plus how each
// player did. Sending one message with everyone's results (instead of a private
// message per player) keeps the server simple; each client finds its own row.
type Reveal struct {
	Index        int            `json:"index"`
	CorrectIndex int            `json:"correctIndex"`
	Results      []PlayerResult `json:"results"`
}

// LeaderboardEntry is one row of the standings, already sorted best-first.
type LeaderboardEntry struct {
	Rank   int    `json:"rank"`
	Player string `json:"player"` // display name
	Score  int    `json:"score"`
}

// Leaderboard is the sorted standings, used for the halfway and final displays.
type Leaderboard struct {
	Halfway bool               `json:"halfway"` // true at Q5, false for the final
	Entries []LeaderboardEntry `json:"entries"`
}

// -----------------------------------------------------------------------------
// Helper for building outbound messages.
// -----------------------------------------------------------------------------

// NewMessage builds the raw JSON bytes for one outbound message: it wraps the
// given payload in an envelope with the given type and marshals the whole thing.
//
// Example:
//
//	raw, _ := protocol.NewMessage(protocol.TypeError, protocol.Error{Message: "room full"})
//	client.send <- raw
func NewMessage(msgType string, payload any) ([]byte, error) {
	// First marshal just the payload...
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	// ...then wrap it in the envelope and marshal that.
	return json.Marshal(Envelope{
		Type:    msgType,
		Payload: payloadBytes,
	})
}
