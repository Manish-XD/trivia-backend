package game

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand"
	"strings"
)

// A Question is one trivia question with four answer options and the index of
// the correct one.
//
// Keeping CorrectIndex on the server (and NEVER sending it to players until the
// reveal) is our first taste of "server-authoritative" design: the client is
// not told the answer while the question is live, so it can't cheat.
type Question struct {
	ID      string   `json:"id"`
	Text    string   `json:"text"`
	Options []string `json:"options"`
	// CorrectIndex is the position (0-3) of the correct option in Options.
	CorrectIndex int `json:"correctIndex"`
}

// QuestionBank holds every question, grouped by topic id. It is built once at
// server startup and then only read, so it needs no locking.
type QuestionBank struct {
	byTopic map[string][]Question
}

// QuestionsPerGame is how many questions one game asks.
const QuestionsPerGame = 10

// LoadQuestions reads every "<topic>.json" file in the given directory of the
// provided filesystem and builds a QuestionBank.
//
// We accept an fs.FS (rather than reading the disk directly) so main() can hand
// us an EMBEDDED filesystem — the JSON files are compiled into the binary via
// go:embed. That means the deployed server has no external files to ship and no
// "file not found" surprises depending on the working directory.
func LoadQuestions(fsys fs.FS, dir string) (*QuestionBank, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("reading questions dir: %w", err)
	}

	bank := &QuestionBank{byTopic: make(map[string][]Question)}

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") {
			continue
		}
		// "movies.json" -> topic id "movies"
		topicID := strings.TrimSuffix(name, ".json")

		data, err := fs.ReadFile(fsys, dir+"/"+name)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", name, err)
		}

		var questions []Question
		if err := json.Unmarshal(data, &questions); err != nil {
			return nil, fmt.Errorf("parsing %s: %w", name, err)
		}

		// Validate each question so a typo in the JSON fails loudly at startup
		// instead of confusing players mid-game.
		for i, q := range questions {
			if len(q.Options) != 4 {
				return nil, fmt.Errorf("%s question %d: expected 4 options, got %d", name, i, len(q.Options))
			}
			if q.CorrectIndex < 0 || q.CorrectIndex >= len(q.Options) {
				return nil, fmt.Errorf("%s question %d: correctIndex %d out of range", name, i, q.CorrectIndex)
			}
		}

		bank.byTopic[topicID] = questions
	}

	return bank, nil
}

// Pick returns up to n questions for a topic, in a random order, so two games on
// the same topic don't feel identical. If the topic has fewer than n questions,
// it returns all of them.
//
// Note: we use math/rand here (not crypto/rand). Question order doesn't need to
// be unpredictable to an attacker — it just needs to feel shuffled — so the
// simpler, faster generator is the right tool.
func (b *QuestionBank) Pick(topic string, n int) []Question {
	all := b.byTopic[topic]

	// Copy so we don't shuffle the shared bank slice (that would mutate state
	// other rooms rely on).
	shuffled := make([]Question, len(all))
	copy(shuffled, all)
	rand.Shuffle(len(shuffled), func(i, j int) {
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	})

	if n > len(shuffled) {
		n = len(shuffled)
	}
	return shuffled[:n]
}
