package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// SignHMAC computes lowercase hex HMAC-SHA256 over the raw request body,
// matching plugNMeet server's HASH-SIGNATURE specification.
func SignHMAC(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyHMAC validates API-KEY and HASH-SIGNATURE in constant time.
func VerifyHMAC(expectedAPIKey, secret, gotAPIKey, gotSig string, body []byte) bool {
	if expectedAPIKey == "" || secret == "" || gotAPIKey == "" || gotSig == "" {
		return false
	}
	if !hmac.Equal([]byte(expectedAPIKey), []byte(gotAPIKey)) {
		return false
	}
	expectedSig := SignHMAC(secret, body)
	return hmac.Equal([]byte(expectedSig), []byte(strings.ToLower(strings.TrimSpace(gotSig))))
}
