package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"testing"
	"time"
)

func makeTestJWT(t *testing.T, secret string, claims map[string]any) string {
	t.Helper()
	hdrJSON := `{"alg":"HS256","typ":"JWT"}`
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal claims: %v", err)
	}
	h := base64.RawURLEncoding.EncodeToString([]byte(hdrJSON))
	p := base64.RawURLEncoding.EncodeToString(payloadJSON)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(h + "." + p))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return h + "." + p + "." + sig
}

func TestHMACSignAndVerify(t *testing.T) {
	body := []byte(`{"room_id":"oa-001"}`)
	sig := SignHMAC("my-secret", body)

	if !VerifyHMAC("plugnmeet", "my-secret", "plugnmeet", sig, body) {
		t.Fatal("expected valid HMAC")
	}
	if VerifyHMAC("plugnmeet", "my-secret", "wrong-key", sig, body) {
		t.Fatal("expected wrong api key to fail")
	}
	if VerifyHMAC("plugnmeet", "my-secret", "plugnmeet", sig, []byte(`{"room_id":"oa-002"}`)) {
		t.Fatal("expected tampered body to fail")
	}
}

func TestVerifyPlugNmeetToken(t *testing.T) {
	now := time.Unix(1765422000, 0).UTC()
	tok := makeTestJWT(t, "sec-123", map[string]any{
		"iss":      "plugnmeet",
		"sub":      "emp_1001",
		"nbf":      now.Add(-time.Minute).Unix(),
		"exp":      now.Add(10 * time.Minute).Unix(),
		"room_id":  "oa-mtg-01",
		"user_id":  "emp_1001",
		"name":     "张三",
		"is_admin": false,
	})

	// Bearer prefix accepted
	claims, err := VerifyPlugNmeetToken("plugnmeet", "sec-123", "Bearer "+tok, now)
	if err != nil {
		t.Fatalf("expected valid token with Bearer prefix, got: %v", err)
	}
	if claims.RoomID != "oa-mtg-01" || claims.UserID != "emp_1001" || claims.Name != "张三" {
		t.Fatalf("unexpected claims: %+v", claims)
	}

	// Raw token without Bearer also accepted
	if _, err := VerifyPlugNmeetToken("plugnmeet", "sec-123", tok, now); err != nil {
		t.Fatalf("expected raw token valid, got: %v", err)
	}

	// Wrong secret rejected
	if _, err := VerifyPlugNmeetToken("plugnmeet", "bad-sec", tok, now); err == nil {
		t.Fatal("expected wrong secret rejected")
	}

	// Expired rejected
	if _, err := VerifyPlugNmeetToken("plugnmeet", "sec-123", tok, now.Add(15*time.Minute)); err != ErrExpiredToken {
		t.Fatalf("expected ErrExpiredToken, got %v", err)
	}
}
