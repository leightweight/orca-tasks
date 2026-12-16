package auth

import (
	"testing"
)

func TestShareLinks(t *testing.T) {
	t.Parallel()

	box, err := ParseSecretKey("bG9jYWwtb25seS1rZXktZm9yLWNvbXBvc2UtdGVzdHM=")
	if err != nil {
		t.Fatal(err)
	}

	links := box.ShareLinks()
	token := links.Token(17, 1)

	if len(token) != 43 {
		t.Errorf("token %q is %d characters, want 43 for 256 bits", token, len(token))
	}

	if !links.Valid(17, 1, token) {
		t.Error("a share's own token didn't match")
	}

	if links.Valid(17, 2, token) {
		t.Error("a token matched after its link was replaced")
	}

	if links.Valid(18, 1, token) {
		t.Error("a token matched another share")
	}

	if links.Valid(17, 1, "not base64!") {
		t.Error("a malformed token matched")
	}

	other, err := ParseSecretKey("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if err != nil {
		t.Fatal(err)
	}

	if other.ShareLinks().Valid(17, 1, token) {
		t.Error("a token matched under another secret key")
	}
}
