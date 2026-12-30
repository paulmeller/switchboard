package cloud

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
)

// NewToken returns a random per-job correlation token.
func NewToken() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // never fails
	return "sbcloud-" + hex.EncodeToString(b)
}

// Mark appends the marker the reply hook uses to label the turn's reply.
func Mark(prompt, token string, turn int) string {
	return fmt.Sprintf("%s\n\n[sb-cloud-job:%s turn:%d]", prompt, token, turn)
}

var (
	ownerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,38}$`)
	repoName  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	remoteURL = regexp.MustCompile(`^(?:https?://(?:[^/@]*@)?github\.com/|ssh://git@github\.com(?::22)?/|git@github\.com:)([^/]+)/([^/]+?)(?:\.git)?/?$`)
)

// ValidRepo reports whether s is a GitHub owner/name.
func ValidRepo(s string) bool {
	owner, name, ok := strings.Cut(s, "/")
	return ok && ownerName.MatchString(owner) && repoName.MatchString(name) && name != "." && name != ".."
}

// ParseRemote returns owner/name for an https or ssh GitHub remote URL.
func ParseRemote(url string) (string, bool) {
	m := remoteURL.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return "", false
	}
	repo := m[1] + "/" + m[2]
	return repo, ValidRepo(repo)
}
