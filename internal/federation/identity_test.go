package federation

import "testing"

// A local server's URLs are under its public server's, so the public server
// must not take them for its own, and a local server must not pass for the
// public server.
func TestALocalServerIsntItsPublicServer(t *testing.T) {
	t.Parallel()

	host := &Federation{}
	host.identity.Store(&identity{base: "https://tasks.example.com", host: "tasks.example.com"})

	laptop := localIdentity("https://tasks.example.com", "dans-laptop")

	for actor, want := range map[string]bool{
		"https://tasks.example.com/federation/users/alice":                              true,
		laptop.base + "/federation/users/dan":                                           false,
		"https://tasks.example.com.evil.example/federation/users/alice":                 false,
		"https://tasks.example.com/federation/local/dans-laptop/federation/users/alice": false,
	} {
		if got := host.IsLocal(actor); got != want {
			t.Errorf("IsLocal(%s) = %v, want %v", actor, got, want)
		}
	}

	// The public server's inbox takes an activity from the laptop only for
	// the laptop's own actors.
	if under("https://tasks.example.com/federation/users/alice", laptop.base) {
		t.Error("the laptop can speak for the public server's users")
	}

	if !under(laptop.base+"/federation/users/dan", laptop.base) {
		t.Error("the laptop can't speak for its own users")
	}

	if name, ok := host.localTarget(laptop.base + "/federation/inbox"); !ok || name != "dans-laptop" {
		t.Errorf("localTarget = %q, %v", name, ok)
	}
}
