// Package redact replaces author $hidden[plaintext] markers on MCP read
// responses with $hidden[ref:<opaque>] and keeps the plaintext only in Redis,
// encrypted with EncryptData. A reveal hit stores the agent's final_text in
// that same sealed payload. The reveal page substitutes this session's refs
// back into that text.
package redact

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/redis/go-redis/v9"

	"github.com/quka-ai/quka-ai/app/core"
	"github.com/quka-ai/quka-ai/pkg/mark"
)

const (
	// MaxRefs is the per-response cap. The 65th distinct plaintext fails the
	// whole call; nothing is stored and the error text has no plaintext.
	MaxRefs = 64
	// MaxPlainBytes is the cap for one $hidden inner value.
	MaxPlainBytes = 4 << 10
	// MappingTTL is how long a redaction session can be revealed.
	MappingTTL = 24 * time.Hour
	// RevealTokenTTL is the signed reveal credential lifetime.
	RevealTokenTTL = 15 * time.Minute
	// MaxFinalTextBytes is the request_sensitive_reveal final_text cap.
	MaxFinalTextBytes = 100_000

	statusRevealAvailable = "reveal_available"
	statusNoHit           = "no_hit"
	statusSessionExpired  = "session_expired"
	statusForbidden       = "forbidden"
	statusInvalidArgument = "invalid_argument"

	keyPrefix = "quka:redact:sess:"
)

var (
	// ErrStore means Redis or EncryptData cannot hold the mapping. Callers
	// must fail the read instead of sending plaintext.
	ErrStore = errors.New("redaction store unavailable")
	// ErrLimit means the response has more than MaxRefs distinct plaintexts.
	ErrLimit = errors.New("too many hidden markers in one response")
	// ErrSize means one hidden marker is longer than MaxPlainBytes.
	ErrSize = errors.New("hidden marker exceeds the size limit")

	refInText = regexp.MustCompile(`\$hidden\[ref:([^]]+)\]`)
)

// Result is the outbound text plus the session metadata callers attach to
// the MCP response. Occurred is false when the text had nothing to replace.
type Result struct {
	Content   string
	SessionID string
	Occurred  bool
	Count     int
}

// Decision is the request_sensitive_reveal result. URL is set only for
// reveal_available.
type Decision struct {
	Status  string
	URL     string
	Message string
}

type sessionPayload struct {
	UserID    string            `json:"user_id"`
	SpaceID   string            `json:"space_id"`
	Refs      map[string]string `json:"refs"`
	FinalText string            `json:"final_text,omitempty"`
}

type revealCredential struct {
	UserID             string `json:"user_id"`
	SpaceID            string `json:"space_id"`
	RedactionSessionID string `json:"redaction_session_id"`
	Exp                int64  `json:"exp"`
}

// Apply rewrites author plaintext markers in text. Existing ref: and "..."
// markers are left as they are. Identical plaintext in one text shares one
// ref. Redis is not touched when nothing was replaced.
func Apply(ctx context.Context, app *core.Core, userID, spaceID, text string) (Result, error) {
	rewritten, refs, err := replace(text)
	if err != nil {
		return Result{}, err
	}
	if len(refs) == 0 {
		return Result{Content: text}, nil
	}
	sessionID, err := save(ctx, app, userID, spaceID, refs)
	if err != nil {
		slog.Error("mcp redaction store failed", slog.String("reason", "store"))
		return Result{}, err
	}
	slog.Info("mcp redaction stored",
		slog.String("redaction_session_id", sessionID),
		slog.String("user_id", userID),
		slog.String("space_id", spaceID),
		slog.Int("redaction_count", len(refs)),
	)
	return Result{
		Content:   rewritten,
		SessionID: sessionID,
		Occurred:  true,
		Count:     len(refs),
	}, nil
}

// Decide reports whether finalText cites a ref from this session. The URL is
// issued only on a hit. finalText is never logged.
func Decide(ctx context.Context, app *core.Core, userID, spaceID, sessionID, finalText string) (Decision, error) {
	if strings.TrimSpace(sessionID) == "" || finalText == "" || len(finalText) > MaxFinalTextBytes {
		return Decision{
			Status:  statusInvalidArgument,
			Message: "redaction_session_id and final_text are required, and final_text must be at most 100000 bytes",
		}, nil
	}
	payload, err := load(ctx, app, sessionID)
	if errors.Is(err, errNotFound) {
		return Decision{Status: statusSessionExpired, Message: "The redaction session is missing or expired."}, nil
	}
	if err != nil {
		slog.Error("mcp reveal load failed", slog.String("redaction_session_id", sessionID), slog.String("reason", "store"))
		return Decision{}, ErrStore
	}
	if payload.UserID != userID || payload.SpaceID != spaceID {
		slog.Info("mcp reveal forbidden",
			slog.String("redaction_session_id", sessionID),
			slog.String("user_id", userID),
			slog.String("space_id", spaceID),
		)
		return Decision{Status: statusForbidden, Message: "This redaction session is not available for the current user or space."}, nil
	}
	if !hits(finalText, payload.Refs) {
		slog.Info("mcp reveal decision",
			slog.String("status", statusNoHit),
			slog.String("redaction_session_id", sessionID),
			slog.String("user_id", userID),
			slog.String("space_id", spaceID),
			slog.Bool("hit", false),
		)
		return Decision{Status: statusNoHit, Message: "The final text does not include a hidden ref from this session."}, nil
	}
	payload.FinalText = finalText
	if err := saveFinalText(ctx, app, sessionID, payload); err != nil {
		if errors.Is(err, errNotFound) {
			return Decision{Status: statusSessionExpired, Message: "The redaction session is missing or expired."}, nil
		}
		slog.Error("mcp reveal save failed", slog.String("redaction_session_id", sessionID), slog.String("reason", "store"))
		return Decision{}, ErrStore
	}
	token, err := SignRevealToken(app, userID, spaceID, sessionID, time.Now().Add(RevealTokenTTL))
	if err != nil {
		slog.Error("mcp reveal token failed", slog.String("redaction_session_id", sessionID), slog.String("reason", "encrypt"))
		return Decision{}, ErrStore
	}
	slog.Info("mcp reveal decision",
		slog.String("status", statusRevealAvailable),
		slog.String("redaction_session_id", sessionID),
		slog.String("user_id", userID),
		slog.String("space_id", spaceID),
		slog.Bool("hit", true),
	)
	return Decision{
		Status:  statusRevealAvailable,
		URL:     revealURL(app, token),
		Message: "Open the link while signed in to view the hidden text.",
	}, nil
}

// SignRevealToken seals the reveal credential with EncryptData.
func SignRevealToken(app *core.Core, userID, spaceID, sessionID string, exp time.Time) (string, error) {
	raw, err := json.Marshal(revealCredential{
		UserID:             userID,
		SpaceID:            spaceID,
		RedactionSessionID: sessionID,
		Exp:                exp.Unix(),
	})
	if err != nil {
		return "", ErrStore
	}
	sealed, err := seal(app, raw)
	if err != nil {
		return "", err
	}
	return string(sealed), nil
}

// OpenRevealToken decrypts a signed reveal credential.
func OpenRevealToken(app *core.Core, token string) (userID, spaceID, sessionID string, exp int64, err error) {
	plain, decErr := app.DecryptData([]byte(token))
	if decErr != nil {
		return "", "", "", 0, decErr
	}
	var cred revealCredential
	if unmarshalErr := json.Unmarshal(plain, &cred); unmarshalErr != nil {
		return "", "", "", 0, unmarshalErr
	}
	if cred.UserID == "" || cred.SpaceID == "" || cred.RedactionSessionID == "" || cred.Exp == 0 {
		return "", "", "", 0, errors.New("reveal token is incomplete")
	}
	return cred.UserID, cred.SpaceID, cred.RedactionSessionID, cred.Exp, nil
}

// Plaintext restores the final_text saved for this session. Each of this
// session's $hidden[ref:…] markers is replaced by the secret itself. Refs
// from another session, and every other character, stay as they are. A
// legacy session with no saved final_text cannot be opened: the result is
// empty and callers must not fall back to listing secrets.
func Plaintext(ctx context.Context, app *core.Core, sessionID string) (string, error) {
	payload, err := load(ctx, app, sessionID)
	if err != nil {
		return "", err
	}
	if payload.FinalText == "" {
		return "", nil
	}
	return restoreFinalText(payload.FinalText, payload.Refs), nil
}

func restoreFinalText(finalText string, refs map[string]string) string {
	if len(refs) == 0 {
		return finalText
	}
	return refInText.ReplaceAllStringFunc(finalText, func(match string) string {
		parts := refInText.FindStringSubmatch(match)
		if len(parts) != 2 {
			return match
		}
		plain, ok := refs[parts[1]]
		if !ok {
			return match
		}
		return plain
	})
}

// IsBareSessionCredential reports a path segment that is a session id rather
// than a signed EncryptData token. Decimal ids are the ones this package
// issues. A non-hex guess that names a session is the same class: it must
// 404/403 and must not be treated as a login-gated reveal token.
// Hex ciphertext is never a bare session id.
func IsBareSessionCredential(raw string) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" || isSignedTokenShape(raw) {
		return false
	}
	if isDecimal(raw) {
		return true
	}
	return strings.Contains(strings.ToLower(raw), "session")
}

func replace(text string) (string, map[string]string, error) {
	matches := mark.HiddenRegexp.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, nil, nil
	}
	plainToRef := make(map[string]string)
	refToPlain := make(map[string]string)
	var b strings.Builder
	last := 0
	for _, m := range matches {
		inner := text[m[2]:m[3]]
		b.WriteString(text[last:m[0]])
		if inner == "..." || strings.HasPrefix(inner, "ref:") {
			b.WriteString(text[m[0]:m[1]])
		} else {
			if len(inner) > MaxPlainBytes {
				return "", nil, ErrSize
			}
			ref, ok := plainToRef[inner]
			if !ok {
				if len(plainToRef) >= MaxRefs {
					return "", nil, ErrLimit
				}
				var genErr error
				ref, genErr = newRef()
				if genErr != nil {
					return "", nil, ErrStore
				}
				plainToRef[inner] = ref
				refToPlain[ref] = inner
			}
			b.WriteString("$hidden[ref:" + ref + "]")
		}
		last = m[1]
	}
	if len(refToPlain) == 0 {
		return text, nil, nil
	}
	b.WriteString(text[last:])
	return b.String(), refToPlain, nil
}

func save(ctx context.Context, app *core.Core, userID, spaceID string, refs map[string]string) (string, error) {
	client := app.Redis()
	if client == nil {
		return "", ErrStore
	}
	sessionID, err := newSessionID()
	if err != nil {
		return "", ErrStore
	}
	stored, err := sealSession(app, sessionPayload{UserID: userID, SpaceID: spaceID, Refs: refs})
	if err != nil {
		return "", err
	}
	if err := client.Set(ctx, keyPrefix+sessionID, stored, MappingTTL).Err(); err != nil {
		return "", ErrStore
	}
	return sessionID, nil
}

// saveFinalText writes this hit's final_text into the existing sealed session.
// The Redis write is SET with KEEPTTL and XX, so the original mapping lifetime
// is kept and an already-expired key is not recreated. A failed SET returns
// ErrStore and the caller must not issue a reveal URL.
func saveFinalText(ctx context.Context, app *core.Core, sessionID string, payload sessionPayload) error {
	client := app.Redis()
	if client == nil {
		return ErrStore
	}
	key := keyPrefix + sessionID
	ttl, err := client.PTTL(ctx, key).Result()
	if err != nil {
		return ErrStore
	}
	// PTTL: -2 missing, -1 persistent, otherwise remaining time.
	// -1 equals redis.KeepTTL numerically; here it is only a read sentinel.
	switch ttl {
	case time.Duration(-2), 0:
		return errNotFound
	default:
		if ttl < 0 && ttl != time.Duration(-1) {
			return ErrStore
		}
	}
	stored, err := sealSession(app, payload)
	if err != nil {
		return err
	}
	written, err := client.SetXX(ctx, key, stored, redis.KeepTTL).Result()
	if err != nil {
		return ErrStore
	}
	if !written {
		return errNotFound
	}
	return nil
}

func sealSession(app *core.Core, payload sessionPayload) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", ErrStore
	}
	sealed, err := seal(app, raw)
	if err != nil {
		return "", err
	}
	// Refuse to persist a value that still contains a hidden plaintext.
	stored := string(sealed)
	for _, plain := range payload.Refs {
		if plain != "" && strings.Contains(stored, plain) {
			return "", ErrStore
		}
	}
	return stored, nil
}

func load(ctx context.Context, app *core.Core, sessionID string) (sessionPayload, error) {
	client := app.Redis()
	if client == nil {
		return sessionPayload{}, ErrStore
	}
	stored, err := client.Get(ctx, keyPrefix+sessionID).Result()
	if errors.Is(err, redis.Nil) {
		return sessionPayload{}, errNotFound
	}
	if err != nil {
		return sessionPayload{}, ErrStore
	}
	plain, err := app.DecryptData([]byte(stored))
	if err != nil {
		return sessionPayload{}, ErrStore
	}
	var payload sessionPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return sessionPayload{}, ErrStore
	}
	if payload.Refs == nil {
		payload.Refs = map[string]string{}
	}
	return payload, nil
}

var errNotFound = errors.New("redaction session not found")

func seal(app *core.Core, raw []byte) ([]byte, error) {
	sealed, err := app.EncryptData(raw)
	if err != nil {
		return nil, ErrStore
	}
	round, err := app.DecryptData(sealed)
	if err != nil || string(round) != string(raw) {
		return nil, ErrStore
	}
	return sealed, nil
}

func hits(finalText string, refs map[string]string) bool {
	for _, match := range refInText.FindAllStringSubmatch(finalText, -1) {
		if _, ok := refs[match[1]]; ok {
			return true
		}
	}
	return false
}

func revealURL(app *core.Core, token string) string {
	domain := strings.TrimRight(strings.TrimSpace(app.Cfg().Site.Share.Domain), "/")
	if domain == "" {
		return "/r/" + token
	}
	if !strings.Contains(domain, "://") {
		domain = "https://" + domain
	}
	return domain + "/r/" + token
}

func newSessionID() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	n := binary.BigEndian.Uint64(buf[:])
	if n == 0 {
		n = 1
	}
	return strconv.FormatUint(n, 10), nil
}

func newRef() (string, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("tok_%x", buf), nil
}

func isSignedTokenShape(raw string) bool {
	if len(raw) < 32 || len(raw)%2 != 0 {
		return false
	}
	for _, r := range raw {
		if !unicode.Is(unicode.ASCII_Hex_Digit, r) {
			return false
		}
	}
	return true
}

func isDecimal(raw string) bool {
	if raw == "" {
		return false
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
