// Package main is the entry point of our trivia game backend.
//
// Its job is small on purpose: create the shared pieces (the Hub and the HTTP
// handlers), wire up the web server, and start listening. All the interesting
// logic lives in the internal/ packages.
package main

import (
	"embed"
	"log"
	"os"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"

	"trivia-backend/internal/api"
	"trivia-backend/internal/game"
	"trivia-backend/internal/store"
)

// questionsFS embeds the JSON question banks INTO the compiled binary. The
// go:embed directive below tells the Go toolchain to bundle everything under
// data/questions. At runtime we read from this embedded filesystem, so the
// deployed server needs no separate data files shipped alongside it.
//
//go:embed data/questions
var questionsFS embed.FS

func main() {
	// -------------------------------------------------------------------------
	// Port: read from the environment (Render sets PORT), default to 8080.
	// -------------------------------------------------------------------------
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	// -------------------------------------------------------------------------
	// Load the question banks from the embedded filesystem. If this fails (e.g.
	// malformed JSON), we can't run a game, so we stop immediately.
	// -------------------------------------------------------------------------
	bank, err := game.LoadQuestions(questionsFS, "data/questions")
	if err != nil {
		log.Fatalf("failed to load questions: %v", err)
	}

	// Optional timing overrides, handy for demos and tests. With defaults a
	// question lasts 15s and each reveal shows for 3s; set these env vars to
	// smaller values to make a full game fly by. For example:
	//   QUESTION_SECONDS=5 REVEAL_MS=500 go run .
	if secs := os.Getenv("QUESTION_SECONDS"); secs != "" {
		if d, perr := time.ParseDuration(secs + "s"); perr == nil {
			game.QuestionDuration = d
		}
	}
	if ms := os.Getenv("REVEAL_MS"); ms != "" {
		if d, perr := time.ParseDuration(ms + "ms"); perr == nil {
			game.RevealPause = d
		}
	}
	if secs := os.Getenv("GRACE_SECONDS"); secs != "" {
		if d, perr := time.ParseDuration(secs + "s"); perr == nil {
			game.GracePeriod = d
		}
	}

	// -------------------------------------------------------------------------
	// Connect to Redis. The address comes from REDIS_ADDR (Render sets this to
	// its managed key-value store); locally it defaults to localhost:6379. We
	// fail fast with a clear message if Redis isn't reachable, because the
	// leaderboard, presence, and sessions all depend on it.
	// -------------------------------------------------------------------------
	redisAddr := os.Getenv("REDIS_ADDR")
	if redisAddr == "" {
		redisAddr = "localhost:6379"
	}
	redisStore, err := store.New(redisAddr)
	if err != nil {
		log.Fatalf("could not connect to Redis at %s: %v\n"+
			"Is Redis running? Try: docker compose up -d redis", redisAddr, err)
	}
	defer redisStore.Close()
	log.Printf("connected to Redis at %s", redisAddr)

	// -------------------------------------------------------------------------
	// The Hub is the single source of truth for all rooms. We create ONE and
	// share it with the HTTP handlers. Everything in the game lives under it.
	// -------------------------------------------------------------------------
	hub := game.NewHub(bank, redisStore)

	// -------------------------------------------------------------------------
	// Echo is our web framework. It handles routing, JSON binding, and lets us
	// plug in "middleware" — small functions that run around every request.
	// -------------------------------------------------------------------------
	e := echo.New()
	e.HideBanner = true

	// Logger prints one line per request; Recover turns an accidental panic in a
	// handler into a clean 500 response instead of crashing the whole server.
	e.Use(middleware.Logger())
	e.Use(middleware.Recover())

	// Register all our routes (/health, /topics, /rooms, /rooms/:code/join, /ws).
	handlers := api.NewHandlers(hub)
	handlers.Register(e)

	// -------------------------------------------------------------------------
	// Start serving. e.Start blocks until the server stops. If it can't start
	// (e.g. the port is taken), we log the error and exit.
	// -------------------------------------------------------------------------
	addr := ":" + port
	log.Printf("trivia-backend listening on http://localhost%s", addr)
	if err := e.Start(addr); err != nil {
		log.Fatalf("server failed: %v", err)
	}
}
