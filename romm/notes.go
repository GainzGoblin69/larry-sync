package romm

import "fmt"

// RomNote is a note on a game. RomM TV keeps contract answers in public notes.
type RomNote struct {
	ID        int    `json:"id"`
	Title     string `json:"title"`
	Content   string `json:"content"`
	Username  string `json:"username"`
	CreatedAt string `json:"created_at"`
}

type romNotesQuery struct {
	Tags string `qs:"tags,omitempty"`
}

func (q romNotesQuery) Valid() bool { return q.Tags != "" }

// GetRomNotes returns the notes on a game that this user can see, with the tag
// when one is given.
func (c *Client) GetRomNotes(romID int, tag string) ([]RomNote, error) {
	var notes []RomNote
	err := c.doRequest("GET", fmt.Sprintf(endpointRomByID+"/notes", romID), romNotesQuery{Tags: tag}, nil, &notes)
	return notes, err
}
