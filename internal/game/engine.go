package game

import (
	"context"
	"log"
	"sort"
	"time"

	"trivia-backend/internal/protocol"
)

// This file is the "game engine": the code that actually runs a question —
// pushing it to players, collecting answers, scoring, and revealing the answer.
//
// In Step 2 we run exactly ONE question when the host starts. In Step 3 we wrap
// runQuestion in a loop over all questions (plus leaderboards). Because Step 3
// only adds the loop AROUND this logic, nothing here gets thrown away.

// QuestionDuration is how long players have to answer each question. It's a
// package variable (not a const) so tests could shorten it if needed.
var QuestionDuration = 15 * time.Second

// Scoring constants. A correct answer earns a base amount plus a speed bonus:
// the faster you answer, the larger the bonus. A wrong or missing answer scores 0.
const (
	basePoints      = 500 // awarded for any correct answer
	maxSpeedBonus   = 500 // extra points for answering instantly; decays to 0 at the deadline
	maxQuestionMark = basePoints + maxSpeedBonus
)

// answerRecord captures one player's answer to the current question.
type answerRecord struct {
	optionIndex int
	at          time.Time // when we received it, for speed scoring
}

// questionRound is the live state of the ONE question currently being asked.
// It exists only while a question is open; r.current points to it (or nil).
type questionRound struct {
	index     int
	question  Question
	startedAt time.Time
	deadline  time.Time
	expected  int                      // how many connected players we're waiting on
	answers   map[string]*answerRecord // keyed by player id
	allIn     chan struct{}            // signaled once every expected player has answered
}

// startGame is called when a player sends "start_game". It validates the request
// and, if valid, launches the game loop in its own goroutine.
func (r *Room) startGame(host *Player) {
	r.mu.Lock()

	// Guard rails: only the host, only from the lobby, and only if there are
	// questions to ask.
	if !host.IsHost {
		r.mu.Unlock()
		r.sendTo(host, protocol.TypeError, protocol.Error{Message: "only the host can start the game"})
		return
	}
	if r.state != StateLobby {
		r.mu.Unlock()
		r.sendTo(host, protocol.TypeError, protocol.Error{Message: "game already started"})
		return
	}
	if len(r.questions) == 0 {
		r.mu.Unlock()
		r.sendTo(host, protocol.TypeError, protocol.Error{Message: "no questions available for this topic"})
		return
	}

	// Flip to in-progress and announce the game is starting.
	r.state = StateInProgress
	started, _ := protocol.NewMessage(protocol.TypeGameStarted, protocol.GameStarted{
		TotalQuestions: len(r.questions),
	})
	r.broadcastRawLocked(started)
	r.mu.Unlock()

	log.Printf("room %s: game started (%d questions)", r.Code, len(r.questions))

	// Run the game in its own goroutine so this handler (running on the host's
	// read pump) returns immediately. The engine goroutine now owns the clock.
	go r.runGame()
}

// RevealPause is how long the reveal (and leaderboard) stays up before the game
// moves on, so players can actually read it. A package variable so a demo/test
// can shorten it.
var RevealPause = 3 * time.Second

// runGame drives an ENTIRE game from start to finish. It runs on its own
// goroutine (launched by startGame) and owns the game's clock:
//
//	for each question:
//	    ask it (runQuestion) -> pause on the reveal
//	    at the halfway mark:  show the standings
//	after the last question:  show the final standings, then close the room.
//
// At every step it checks whether the room was closed underneath it (e.g. the
// host left) and bails out cleanly if so.
func (r *Room) runGame() {
	total := len(r.questions)
	halfway := total / 2 // after this many questions we show a mid-game board

	for i := 0; i < total; i++ {
		if r.isClosed() {
			return
		}
		r.runQuestion(i)
		if r.isClosed() {
			return
		}

		// Let players read the reveal before we continue.
		time.Sleep(RevealPause)

		// Halfway point (but not if the halfway question is also the last one):
		// show the standings, then pause again so they land.
		if i == halfway-1 && i != total-1 {
			r.broadcastLeaderboard(true)
			time.Sleep(RevealPause)
		}
	}

	// Game over: final standings, then the room closes and players return to the
	// topic screen.
	r.finishGame()
}

// finishGame sends the final leaderboard, then closes the room.
func (r *Room) finishGame() {
	final := r.currentLeaderboard(false)

	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.state = StateFinished
	msg, _ := protocol.NewMessage(protocol.TypeGameOver, final)
	r.broadcastRawLocked(msg)
	r.mu.Unlock()

	log.Printf("room %s: game over", r.Code)

	// Let the final board sit on screen briefly, then tear the room down.
	time.Sleep(RevealPause)

	// Keep the final leaderboard in Redis for a little while (TTL) so it doesn't
	// linger forever, then close the room.
	if r.store != nil {
		if err := r.store.ExpireLeaderboard(context.Background(), r.Code, FinishedLeaderboardTTL); err != nil {
			log.Printf("room %s: could not set leaderboard TTL: %v", r.Code, err)
		}
	}

	r.mu.Lock()
	r.closeLocked("game over")
	r.mu.Unlock()
	r.hub.remove(r.Code)
}

// broadcastLeaderboard sends the current standings to everyone. `halfway` marks
// whether this is the mid-game board (true) or a full/final one (false).
func (r *Room) broadcastLeaderboard(halfway bool) {
	// Build the board FIRST (this reads Redis, so we must not hold the lock),
	// then grab the lock only to send it.
	lb := r.currentLeaderboard(halfway)

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	msg, _ := protocol.NewMessage(protocol.TypeLeaderboard, lb)
	r.broadcastRawLocked(msg)
	log.Printf("room %s: broadcast leaderboard (halfway=%v)", r.Code, halfway)
}

// currentLeaderboard reads the ranked standings from the Redis sorted set. The
// sorted set returns members already ordered by score, so we just attach ranks.
// If Redis is unavailable, we fall back to sorting the in-memory scores.
func (r *Room) currentLeaderboard(halfway bool) protocol.Leaderboard {
	if r.store != nil {
		entries, err := r.store.TopScores(context.Background(), r.Code)
		if err == nil {
			out := make([]protocol.LeaderboardEntry, len(entries))
			for i, e := range entries {
				out[i] = protocol.LeaderboardEntry{
					Rank:   i + 1,
					Player: e.Member,
					Score:  e.Score,
				}
			}
			return protocol.Leaderboard{Halfway: halfway, Entries: out}
		}
		log.Printf("room %s: reading leaderboard from Redis failed: %v (using in-memory)", r.Code, err)
	}

	// Fallback: build it from the in-memory scores.
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buildLeaderboardLocked(halfway)
}

// buildLeaderboardLocked assembles the standings, sorted highest score first,
// with ranks assigned. Caller must hold mu.
//
// NOTE: for now the ranking is computed in Go by sorting a slice. In Step 4 the
// SAME ranking will come from a Redis "sorted set" — a data structure that keeps
// members ordered by score for you, which is exactly what a leaderboard needs.
func (r *Room) buildLeaderboardLocked(halfway bool) protocol.Leaderboard {
	type row struct {
		name  string
		score int
	}
	rows := make([]row, 0, len(r.players))
	for id, p := range r.players {
		rows = append(rows, row{name: p.Name, score: r.scores[id]})
	}

	// Sort by score, highest first.
	sort.Slice(rows, func(i, j int) bool { return rows[i].score > rows[j].score })

	entries := make([]protocol.LeaderboardEntry, len(rows))
	for i, x := range rows {
		entries[i] = protocol.LeaderboardEntry{
			Rank:   i + 1,
			Player: x.name,
			Score:  x.score,
		}
	}
	return protocol.Leaderboard{Halfway: halfway, Entries: entries}
}

// isClosed reports whether the room has been torn down. The game loop checks it
// between steps so it can stop promptly if the host leaves mid-game.
func (r *Room) isClosed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closed
}

// runQuestion runs ONE question end to end:
//  1. open the question and push it to everyone with an absolute deadline,
//  2. wait until either the timer expires OR every player has answered,
//  3. score the answers and reveal the correct one.
//
// This function runs ON THE ENGINE GOROUTINE. Player answers arrive on OTHER
// goroutines (their read pumps) and are handed to us via submitAnswer, which
// records them under the room lock and signals `allIn` when everyone's in.
func (r *Room) runQuestion(index int) {
	// --- 1. Open the question -------------------------------------------------
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	q := r.questions[index]
	now := time.Now()
	round := &questionRound{
		index:     index,
		question:  q,
		startedAt: now,
		deadline:  now.Add(QuestionDuration),
		expected:  r.connectedCountLocked(),
		answers:   make(map[string]*answerRecord),
		allIn:     make(chan struct{}, 1), // buffered so the signal never blocks
	}
	r.current = round

	// Build the outgoing question WITHOUT the correct answer.
	msg, _ := protocol.NewMessage(protocol.TypeQuestion, protocol.Question{
		Index:          index,
		Number:         index + 1,
		Total:          len(r.questions),
		Text:           q.Text,
		Options:        q.Options,
		DeadlineUnixMs: round.deadline.UnixMilli(),
	})
	r.broadcastRawLocked(msg)
	r.mu.Unlock()

	log.Printf("room %s: asking question %d (%q)", r.Code, index+1, q.Text)

	// --- 2. Wait for the timer OR everyone answering, whichever comes first ---
	// This select is the elegant heart of the engine: two channels race, and we
	// proceed as soon as either fires.
	timer := time.NewTimer(QuestionDuration)
	select {
	case <-timer.C:
		// Time's up — some players may not have answered.
	case <-round.allIn:
		// Everyone answered early; no need to wait out the clock.
		timer.Stop()
	}

	// --- 3. Close the question, score it, and reveal --------------------------
	r.mu.Lock()
	if r.closed {
		// The room was abandoned (e.g. host left) while we were waiting. Stop
		// without revealing to a room that no longer has anyone in it.
		r.mu.Unlock()
		return
	}
	r.current = nil // the question is no longer open; late answers are ignored
	results, deltas := r.scoreRoundLocked(round)
	reveal, _ := protocol.NewMessage(protocol.TypeReveal, protocol.Reveal{
		Index:        index,
		CorrectIndex: q.CorrectIndex,
		Results:      results,
	})
	r.broadcastRawLocked(reveal)
	r.mu.Unlock()

	// Mirror the new scores into Redis (outside the lock).
	r.mirrorScores(deltas)

	log.Printf("room %s: revealed question %d (correct=%d)", r.Code, index+1, q.CorrectIndex)
}

// submitAnswer records a player's answer to the current question. It's called
// from that player's read-pump goroutine.
func (r *Room) submitAnswer(p *Player, sa protocol.SubmitAnswer) {
	r.mu.Lock()

	round := r.current
	// Reject if there's no open question, or the answer is for a different
	// question (e.g. it arrived late, after we moved on).
	if round == nil || sa.QuestionIndex != round.index {
		r.mu.Unlock()
		r.sendTo(p, protocol.TypeAnswerAck, protocol.AnswerAck{
			QuestionIndex: sa.QuestionIndex,
			Accepted:      false,
			Reason:        "no open question / too late",
		})
		return
	}

	// Ignore a second answer from the same player (first answer counts).
	if _, already := round.answers[p.ID]; already {
		r.mu.Unlock()
		r.sendTo(p, protocol.TypeAnswerAck, protocol.AnswerAck{
			QuestionIndex: sa.QuestionIndex,
			Accepted:      false,
			Reason:        "already answered",
		})
		return
	}

	// Record it (with the receive time, for speed scoring).
	round.answers[p.ID] = &answerRecord{optionIndex: sa.OptionIndex, at: time.Now()}

	// If everyone we're waiting on has now answered, wake the engine goroutine.
	// The non-blocking send (select/default) means a duplicate signal is
	// harmless.
	if len(round.answers) >= round.expected {
		select {
		case round.allIn <- struct{}{}:
		default:
		}
	}
	r.mu.Unlock()

	// Confirm receipt to the player.
	r.sendTo(p, protocol.TypeAnswerAck, protocol.AnswerAck{
		QuestionIndex: sa.QuestionIndex,
		Accepted:      true,
	})
}

// scoreDelta is one player's point change for a question, to mirror into Redis.
type scoreDelta struct {
	member string // player display name (the Redis sorted-set member)
	delta  int
}

// scoreRoundLocked computes each player's points for one question, updates the
// in-memory running totals, and returns BOTH the per-player results (for the
// reveal message) and the deltas to mirror into the Redis leaderboard.
// Caller must hold mu.
//
// Why keep an in-memory total AND a Redis total? The in-memory total gives us
// the player's new score instantly for the reveal (no network call while
// holding the lock). Redis is the source of truth for the RANKED leaderboard we
// show at the halfway and final screens. Both increment by the same amount, so
// they stay in agreement.
func (r *Room) scoreRoundLocked(round *questionRound) ([]protocol.PlayerResult, []scoreDelta) {
	results := make([]protocol.PlayerResult, 0, len(r.players))
	deltas := make([]scoreDelta, 0, len(r.players))

	for id, p := range r.players {
		rec, answered := round.answers[id]
		correct := answered && rec.optionIndex == round.question.CorrectIndex

		points := 0
		if correct {
			points = pointsFor(round.startedAt, round.deadline, rec.at)
		}
		r.scores[id] += points

		results = append(results, protocol.PlayerResult{
			PlayerID:     id,
			Answered:     answered,
			Correct:      correct,
			PointsEarned: points,
			TotalScore:   r.scores[id],
		})
		// Mirror by NAME (the sorted-set member). We include 0-point players too,
		// so everyone appears on the board (ZINCRBY by 0 still creates the member).
		deltas = append(deltas, scoreDelta{member: p.Name, delta: points})
	}
	return results, deltas
}

// mirrorScores pushes this question's point changes into the Redis sorted set.
// Called AFTER releasing the room lock (Redis is network I/O). Synchronous so
// the leaderboard we read a moment later already reflects this question.
func (r *Room) mirrorScores(deltas []scoreDelta) {
	if r.store == nil {
		return
	}
	for _, d := range deltas {
		if err := r.store.IncrScore(context.Background(), r.Code, d.member, d.delta); err != nil {
			log.Printf("room %s: mirror score failed for %q: %v", r.Code, d.member, err)
		}
	}
}

// pointsFor computes the score for a correct answer based on how quickly it came
// in. Answer the instant the question opens and you get the full base + bonus;
// answer right at the deadline and you get just the base. The bonus decays
// linearly across the question window.
func pointsFor(start, deadline, answeredAt time.Time) int {
	window := deadline.Sub(start) // total time available
	used := answeredAt.Sub(start) // time this player took
	remainingFraction := 1 - float64(used)/float64(window)
	if remainingFraction < 0 {
		remainingFraction = 0 // answered at/after the deadline: no bonus
	}
	if remainingFraction > 1 {
		remainingFraction = 1
	}
	return basePoints + int(float64(maxSpeedBonus)*remainingFraction)
}

// connectedCountLocked returns how many players currently have a live socket.
// Caller must hold mu.
func (r *Room) connectedCountLocked() int {
	n := 0
	for _, p := range r.players {
		if p.client != nil {
			n++
		}
	}
	return n
}
