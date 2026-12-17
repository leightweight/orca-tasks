package federation

import (
	"testing"

	"github.com/leightweight/orca-tasks/internal/store/db"
)

// A server's claim to be a project's other home holds only if this server
// tried to move the project there, or the project moved here from there, and
// only for a project on that server.
func TestBelieveSplit(t *testing.T) {
	t.Parallel()

	peer := db.Peer{ID: 2, BaseUrl: "https://tasks.example.org"}
	other := db.Peer{ID: 3, BaseUrl: "https://evil.example"}
	theirs := "https://tasks.example.org/federation/projects/5"

	for name, c := range map[string]struct {
		project db.Project
		peer    db.Peer
		claim   string
		want    bool
	}{
		"moving there":             {db.Project{MovingTo: new(int64(2))}, peer, theirs, true},
		"moved from there":         {db.Project{MovedFrom: new("https://tasks.example.org/federation/projects/9"), MovedAtSeq: new(int64(1))}, peer, theirs, true},
		"never asked":              {db.Project{}, peer, theirs, false},
		"moving elsewhere":         {db.Project{MovingTo: new(int64(2))}, other, "https://evil.example/federation/projects/1", false},
		"a project on another one": {db.Project{MovingTo: new(int64(2))}, peer, "https://evil.example/federation/projects/1", false},
		"not a project":            {db.Project{MovingTo: new(int64(2))}, peer, "https://tasks.example.org/admin", false},
	} {
		if got := believeSplit(c.project, c.peer, c.claim); got != c.want {
			t.Errorf("%s: believeSplit = %v, want %v", name, got, c.want)
		}
	}
}
