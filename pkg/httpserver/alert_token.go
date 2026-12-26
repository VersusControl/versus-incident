package httpserver

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"strings"

	"github.com/gofiber/fiber/v2"
)

// alertTokenHeader is for senders that can't set the Authorization header.
const alertTokenHeader = "X-Alert-Token"

var errAlertToken = errors.New("a valid alert token is required")

// alertTokens are the digests of the accepted tokens. None means that no token
// is needed.
type alertTokens [][sha256.Size]byte

func newAlertTokens(tokens []string) alertTokens {
	digests := make(alertTokens, 0, len(tokens))
	for _, token := range tokens {
		digests = append(digests, sha256.Sum256([]byte(token)))
	}
	return digests
}

// accept looks at the headers only, so it can run before the body is read. A
// token in the URL is not looked at: URLs end up in logs. Every digest is
// compared, in constant time.
func (t alertTokens) accept(c *fiber.Ctx) bool {
	if len(t) == 0 {
		return true
	}
	bearer := ""
	if scheme, credentials, found := strings.Cut(c.Get(fiber.HeaderAuthorization), " "); found && strings.EqualFold(scheme, "Bearer") {
		bearer = strings.TrimSpace(credentials)
	}
	matched := 0
	for _, sent := range []string{bearer, strings.TrimSpace(c.Get(alertTokenHeader))} {
		digest := sha256.Sum256([]byte(sent))
		for _, token := range t {
			matched |= subtle.ConstantTimeCompare(digest[:], token[:])
		}
	}
	return matched == 1
}
