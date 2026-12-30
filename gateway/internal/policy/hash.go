package policy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// CanonicalJSON هر ساختار/مپی را به JSON فشرده با کلیدهای مرتب‌شده و بدون HTML escaping تبدیل می‌کند.
// معادل دقیق در Python: json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False)
func CanonicalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var normalized any
	if err := dec.Decode(&normalized); err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(normalized); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// PlanHash هش یکپارچهٔ SHA-256 برای یک عملیات، پرووایدر، هدف و پارامترها می‌سازد.
func PlanHash(op, prov, targetID string, params map[string]any) (string, error) {
	if params == nil {
		params = map[string]any{}
	}
	payload := map[string]any{
		"op":        op,
		"provider":  prov,
		"target_id": targetID,
		"params":    params,
	}
	canonical, err := CanonicalJSON(payload)
	if err != nil {
		return "", fmt.Errorf("canonicalize plan payload: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}