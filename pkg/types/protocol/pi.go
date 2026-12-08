package protocol

import "strings"

// PiSessionTopicPrefix is the Centrifuge channel prefix for a server-hosted Pi
// session. OnSubscribe must validate this prefix explicitly. It must not fall
// through to the unknown-prefix branch, which only logs a warning.
const PiSessionTopicPrefix = "/pi_session/"

// PiSessionTopic is /pi_session/{spaceID}/{piSessionID}.
func PiSessionTopic(spaceID, sessionID string) string {
	return PiSessionTopicPrefix + spaceID + "/" + sessionID
}

// ParsePiSessionChannel splits a channel into space and session IDs.
// Incomplete channels (/pi_session/, /pi_session/{space}, a trailing slash,
// or extra path segments) return ok=false so the caller can deny them.
func ParsePiSessionChannel(channel string) (spaceID, sessionID string, ok bool) {
	if !strings.HasPrefix(channel, PiSessionTopicPrefix) {
		return "", "", false
	}
	rest := strings.TrimPrefix(channel, PiSessionTopicPrefix)
	spaceID, sessionID, found := strings.Cut(rest, "/")
	if !found || spaceID == "" || sessionID == "" || strings.Contains(sessionID, "/") {
		return "", "", false
	}
	return spaceID, sessionID, true
}
