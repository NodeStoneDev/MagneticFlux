package signer

import (
	"strings"
	"testing"
)

func TestMinisignGenerateSignVerify(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair failed: %v", err)
	}

	pubStr := kp.PublicKeyString()
	if !strings.HasPrefix(pubStr, "RW") {
		t.Errorf("PublicKeyString() = %q, expected prefix 'RW'", pubStr)
	}

	// Test round-trip key serialization
	privFile := kp.PrivateKeyFileContent()
	loadedKP, err := ParsePrivateKey(privFile)
	if err != nil {
		t.Fatalf("ParsePrivateKey failed: %v", err)
	}
	if loadedKP.PublicKeyString() != pubStr {
		t.Fatalf("loaded public key mismatch: got %q, want %q", loadedKP.PublicKeyString(), pubStr)
	}

	msg := []byte(`{"filetype":"nscl/v0.10","namespace":"minecraft","revision":1}`)
	wantTrusted := "namespace:minecraft revision:1 date:2026-11-25T00:00:00Z bucket:local-http"
	minisig, err := loadedKP.Sign(msg, "magneticflux-worker-01", wantTrusted)
	if err != nil {
		t.Fatalf("Sign failed: %v", err)
	}

	gotTrusted, err := Verify(pubStr, msg, minisig)
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if gotTrusted != wantTrusted {
		t.Errorf("trusted comment = %q, want %q", gotTrusted, wantTrusted)
	}

	// Tamper message
	if _, err := Verify(pubStr, append(msg, ' '), minisig); err == nil {
		t.Errorf("expected error when verifying tampered message")
	}

	// Tamper trusted comment
	tamperedSig := strings.Replace(string(minisig), "revision:1", "revision:2", 1)
	if _, err := Verify(pubStr, msg, []byte(tamperedSig)); err == nil {
		t.Errorf("expected error when verifying tampered trusted comment")
	}
}
