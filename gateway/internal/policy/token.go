package policy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// TokenClaims محتوای امضاشدهٔ هدر X-Approval-Token است.
type TokenClaims struct {
	PlanHash string `json:"plan_hash"`
	Op       string `json:"op"`
	Actor    string `json:"actor"`
	Nonce    string `json:"nonce"`
	Exp      int64  `json:"exp"` // Unix timestamp (seconds)
}

// IssueToken توکن تأیید انسانی امضاشده با HMAC-SHA256 تولید می‌کند: base64url(payload).base64url(sig)
func IssueToken(secret string, claims TokenClaims) (string, error) {
	if strings.TrimSpace(secret) == "" {
		return "", errors.New("approval HMAC secret is empty")
	}
	if strings.TrimSpace(claims.Nonce) == "" {
		claims.Nonce = generateNonce()
	}
	if strings.TrimSpace(claims.Actor) == "" {
		claims.Actor = "user"
	}

	payloadBytes, err := CanonicalJSON(claims)
	if err != nil {
		return "", fmt.Errorf("marshal token claims: %w", err)
	}

	payloadB64 := base64.RawURLEncoding.EncodeToString(payloadBytes)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payloadB64))
	sigB64 := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))

	return payloadB64 + "." + sigB64, nil
}

// VerifyToken امضای HMAC، ساختار و زمان انقضای توکن را بررسی می‌کند.
func VerifyToken(secret, token string, now time.Time) (*TokenClaims, error) {
	if strings.TrimSpace(secret) == "" {
		return nil, errors.New("approval HMAC secret is not configured")
	}
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, errors.New("malformed approval token")
	}

	gotSig, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, errors.New("invalid approval token signature encoding")
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0]))
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(gotSig, expectedSig) {
		return nil, errors.New("invalid approval token signature")
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, errors.New("invalid approval token payload encoding")
	}

	var claims TokenClaims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, errors.New("invalid approval token payload JSON")
	}
	if strings.TrimSpace(claims.PlanHash) == "" || strings.TrimSpace(claims.Op) == "" || strings.TrimSpace(claims.Nonce) == "" {
		return nil, errors.New("approval token missing required fields")
	}
	if claims.Exp <= 0 || now.Unix() > claims.Exp {
		return nil, errors.New("approval token has expired")
	}
	return &claims, nil
}

func generateNonce() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("nonce-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}