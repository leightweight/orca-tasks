package auth

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
)

// ShareLinks makes and checks the tokens in share links. A token is an
// HMAC of the share's ID and generation, so the database stores no token and
// the server can rebuild a share's link whenever its creator asks for it.
type ShareLinks struct {
	key []byte
}

// ShareLinks derives the share link key from the secret key, through HKDF,
// so share links and TOTP encryption never use the same key.
func (b *SecretBox) ShareLinks() *ShareLinks {
	// HKDF with SHA-256 can't fail for a 32-byte output.
	key, _ := hkdf.Key(sha256.New, b.key[:], nil, "orca-tasks share links", 32)

	return &ShareLinks{key: key}
}

// Token is the token in the link for a share at a generation: 256 bits in
// unpadded URL-safe base64.
func (l *ShareLinks) Token(shareID int64, generation int32) string {
	return base64.RawURLEncoding.EncodeToString(l.mac(shareID, generation))
}

// Valid reports whether a token is the one for a share at a generation.
func (l *ShareLinks) Valid(shareID int64, generation int32, token string) bool {
	got, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return false
	}

	return hmac.Equal(got, l.mac(shareID, generation))
}

func (l *ShareLinks) mac(shareID int64, generation int32) []byte {
	h := hmac.New(sha256.New, l.key)
	h.Write([]byte("share:" + strconv.FormatInt(shareID, 10) + ":" + strconv.FormatInt(int64(generation), 10)))

	return h.Sum(nil)
}
