package game

// A Topic is one category the host can choose for a room (Movies, Music, ...).
//
// For Step 1 we only need the LIST of topics (to show the player and to validate
// the host's choice). The actual questions for each topic get loaded in Step 2.
type Topic struct {
	ID   string `json:"id"`   // stable machine value, e.g. "movies"
	Name string `json:"name"` // human label, e.g. "Movies"
}

// topics is the fixed set of categories the game offers. Because it never
// changes at runtime, a plain package-level slice is all we need.
var topics = []Topic{
	{ID: "movies", Name: "Movies"},
	{ID: "music", Name: "Music"},
	{ID: "general", Name: "General Knowledge"},
}

// Topics returns the list of available topics. Callers (the REST handler) use it
// to answer "GET /topics".
func Topics() []Topic {
	return topics
}

// IsValidTopic reports whether the given id is one of our known topics. The host
// picks a topic when creating a room, and we must reject anything unexpected.
func IsValidTopic(id string) bool {
	for _, t := range topics {
		if t.ID == id {
			return true
		}
	}
	return false
}
