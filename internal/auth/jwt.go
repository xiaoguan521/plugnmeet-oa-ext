package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var (
	ErrMissingToken     = errors.New("missing authorization token")
	ErrInvalidToken     = errors.New("invalid authorization token")
	ErrExpiredToken     = errors.New("authorization token expired")
	ErrTokenNotYetValid = errors.New("authorization token not yet valid")
)

// Claims represents the verified plugNMeet client JWT claims.
type Claims struct {
	Issuer    string `json:"iss"`
	Subject   string `json:"sub"`
	NotBefore int64  `json:"nbf"`
	Expiry    int64  `json:"exp"`
	Name      string `json:"name"`
	UserID    string `json:"user_id"`
	RoomID    string `json:"room_id"`
	IsAdmin   bool   `json:"is_admin"`
	IsHidden  bool   `json:"is_hidden"`
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Typ string `json:"typ"`
}

const clockSkew = 30 * time.Second

// VerifyPlugNmeetToken verifies an HS256 plugNMeet client JWT using the shared
// api_key (iss) and secret. It accepts both raw tokens and "Bearer <token>".
func VerifyPlugNmeetToken(apiKey, secret, rawToken string, now time.Time) (*Claims, error) {
	token := strings.TrimSpace(rawToken)
	if token == "" {
		return nil, ErrMissingToken
	}
	if len(token) > 7 && strings.EqualFold(token[:7], "Bearer ") {
		token = strings.TrimSpace(token[7:])
	}

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, ErrInvalidToken
	}

	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrInvalidToken
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerBytes, &hdr); err != nil || hdr.Alg != "HS256" {
		return nil, ErrInvalidToken
	}

	gotSig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, ErrInvalidToken
	}

	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0]))
	mac.Write([]byte("."))
	mac.Write([]byte(parts[1]))
	if !hmac.Equal(mac.Sum(nil), gotSig) {
		return nil, ErrInvalidToken
	}

	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrInvalidToken
	}
	var claims Claims
	if err := json.Unmarshal(payloadBytes, &claims); err != nil {
		return nil, ErrInvalidToken
	}

	if claims.Issuer != apiKey {
		return nil, ErrInvalidToken
	}
	if claims.UserID == "" {
		claims.UserID = claims.Subject
	}
	if claims.Subject != "" && claims.UserID != claims.Subject {
		return nil, ErrInvalidToken
	}
	if claims.UserID == "" || claims.RoomID == "" {
		return nil, ErrInvalidToken
	}

	nowUnix := now.UTC().Unix()
	if claims.NotBefore > 0 && nowUnix+int64(clockSkew.Seconds()) < claims.NotBefore {
		return nil, ErrTokenNotYetValid
	}
	if claims.Expiry <= 0 || nowUnix > claims.Expiry+int64(clockSkew.Seconds()) {
		return nil, ErrExpiredToken
	}

	return &claims, nil
}
