package payment

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"time"
)

func signTest(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("%d.", ts)))
	mac.Write(body)
	return fmt.Sprintf("t=%d,v1=%s", ts, hex.EncodeToString(mac.Sum(nil)))
}

func TestVerifySignature(t *testing.T) {
	secret := "whsec_aiopen_r2_test"
	body := []byte(`{"id":"evt_1","type":"payment.succeeded","data":{"order_id":"ord_1","amount":25000}}`)
	now := time.Unix(1700000000, 0)

	// Valid signature
	if code, err := VerifySignature(signTest(secret, now.Unix(), body), secret, body, now); err != nil {
		t.Fatalf("valid signature failed: %s %v", code, err)
	}

	// Forged signature (wrong secret)
	if code, err := VerifySignature(signTest("wrong", now.Unix(), body), secret, body, now); err == nil || code != "INVALID_SIGNATURE" {
		t.Fatalf("expected INVALID_SIGNATURE, got %s %v", code, err)
	}

	// Stale timestamp (>5 min old)
	if code, err := VerifySignature(signTest(secret, now.Add(-10*time.Minute).Unix(), body), secret, body, now); err == nil || code != "STALE_SIGNATURE" {
		t.Fatalf("expected STALE_SIGNATURE, got %s %v", code, err)
	}
}
