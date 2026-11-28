package signer

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
)

// decodeSeckey extracts the Base64 payload from a minisign.key file content.
func decodeSeckey(t *testing.T, content string) []byte {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "untrusted comment:") {
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(line)
		if err != nil {
			t.Fatalf("decode secret key payload: %v", err)
		}
		return raw
	}
	t.Fatalf("no base64 payload found in secret key content")
	return nil
}

// TestPrivateKeyFileContent_OfficialLayout pins the wire format of the secret key file to the
// 158-byte layout the official minisign CLI expects (upstream src/minisign.h SeckeyStruct).
// The historical 126-byte layout made every key unusable outside this program:
// `minisign -R` failed with "base64 conversion failed - was an actual secret key given?".
func TestPrivateKeyFileContent_OfficialLayout(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	raw := decodeSeckey(t, kp.PrivateKeyFileContent())

	if len(raw) != 158 {
		t.Fatalf("secret key length = %d, want 158", len(raw))
	}
	if string(raw[0:2]) != "Ed" {
		t.Errorf("sig_alg = %q, want \"Ed\"", string(raw[0:2]))
	}
	if string(raw[2:4]) != "\x00\x00" {
		t.Errorf("kdf_alg = %x, want unencrypted (00 00)", raw[2:4])
	}
	if string(raw[4:6]) != "B2" {
		t.Errorf("chk_alg = %q, want \"B2\"", string(raw[4:6]))
	}
	for i := 6; i < 54; i++ {
		if raw[i] != 0 {
			t.Fatalf("kdf salt/limits must be zero for unencrypted keys, byte %d = %#x", i, raw[i])
		}
	}
	if got, want := binary.LittleEndian.Uint64(raw[54:62]), binary.LittleEndian.Uint64(kp.KeyID[:]); got != want {
		t.Errorf("keynum = %016X, want %016X", got, want)
	}
	if !bytes.Equal(raw[62:126], kp.PrivateKey) {
		t.Errorf("secret key bytes do not round-trip")
	}
	wantChk := secretKeyChecksum(raw[0:2], raw[54:62], raw[62:126])
	if !bytes.Equal(raw[126:158], wantChk) {
		t.Errorf("chk mismatch: got %x, want %x", raw[126:158], wantChk)
	}
}

func TestParsePrivateKey_RoundTrip(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	parsed, err := ParsePrivateKey(kp.PrivateKeyFileContent())
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	if parsed.PublicKeyString() != kp.PublicKeyString() {
		t.Fatalf("public key changed across a save/load round-trip")
	}
	if !bytes.Equal(parsed.PrivateKey, kp.PrivateKey) {
		t.Fatalf("private key changed across a save/load round-trip")
	}
}

// TestParsePrivateKey_RejectsMalformedKeys locks in that a damaged, truncated or encrypted key
// fails loudly instead of yielding a silently wrong key: previously any payload of at least
// 126 bytes was accepted, including an all-zero one, and signing "succeeded".
func TestParsePrivateKey_RejectsMalformedKeys(t *testing.T) {
	kp := mustGenerate(t)
	good := decodeSeckey(t, kp.PrivateKeyFileContent())

	withKDF := func(alg string) []byte {
		b := append([]byte(nil), good...)
		copy(b[2:4], alg)
		return b
	}
	withChkAlg := func(alg string) []byte {
		b := append([]byte(nil), good...)
		copy(b[4:6], alg)
		return b
	}

	tests := []struct {
		name string
		raw  []byte
		want string
	}{
		{"truncated-to-126", good[:126], "length"},
		{"truncated-to-130", good[:130], "length"},
		{"truncated-to-74", good[:74], "length"},
		{"oversized", append(append([]byte(nil), good...), 0x00), "length"},
		{"all-zero-126", make([]byte, 126), "length"},
		{"encrypted-scrypt", withKDF("Sc"), "passphrase-encrypted"},
		{"unknown-kdf", withKDF("XY"), "kdf_alg"},
		{"unknown-chk-alg", withChkAlg("\x00\x01"), "chk_alg"},
		{"corrupted-chk", flipBit(good, 140), "checksum mismatch"},
		{"corrupted-secret", flipBit(good, 80), "checksum mismatch"},
		{"corrupted-secret-valid-chk", repairChk(flipBit(good, 80)), "inconsistent"},
		{"wrong-sig-alg", func() []byte { b := append([]byte(nil), good...); copy(b[0:2], "Xx"); return b }(), "algorithm"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			content := "untrusted comment: test\n" + base64.StdEncoding.EncodeToString(tc.raw) + "\n"
			_, err := ParsePrivateKey(content)
			if err == nil {
				t.Fatalf("expected an error, got nil (the key would have been accepted silently)")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err.Error(), tc.want)
			}
		})
	}
}

// TestSign_RejectsMultilineComments guards the 4-line .minisig structure: a newline smuggled
// into either comment used to produce a 6-line file that even this program could not verify.
func TestSign_RejectsMultilineComments(t *testing.T) {
	kp := mustGenerate(t)
	if _, err := kp.Sign([]byte("x"), "bad\ncomment", "ok"); err == nil {
		t.Fatal("expected error for a newline in the untrusted comment")
	}
	if _, err := kp.Sign([]byte("x"), "ok", "bad\r\ncomment"); err == nil {
		t.Fatal("expected error for a newline in the trusted comment")
	}
}

// TestVerify_AcceptsPrehashedSignatures ensures the verifier understands the official CLI's
// default algorithm ("ED" = Ed25519 over BLAKE2b-512 of the message), not just our own legacy
// "Ed" output. Without this, any signature produced by `minisign -S` is rejected.
func TestVerify_AcceptsPrehashedSignatures(t *testing.T) {
	kp := mustGenerate(t)
	message := []byte("latest.json payload")
	trusted := "namespace:minecraft"

	sig := ed25519.Sign(kp.PrivateKey, blake2b512(message))
	sigBin := make([]byte, 74)
	copy(sigBin[0:2], sigAlgHashed)
	copy(sigBin[2:10], kp.KeyID[:])
	copy(sigBin[10:74], sig)

	globalPayload := append(append([]byte(nil), sig...), []byte(trusted)...)
	globalSig := ed25519.Sign(kp.PrivateKey, globalPayload)

	content := "untrusted comment: test\n" +
		base64.StdEncoding.EncodeToString(sigBin) + "\n" +
		"trusted comment: " + trusted + "\n" +
		base64.StdEncoding.EncodeToString(globalSig) + "\n"

	got, err := Verify(kp.PublicKeyString(), message, []byte(content))
	if err != nil {
		t.Fatalf("Verify rejected a valid prehashed signature: %v", err)
	}
	if got != trusted {
		t.Fatalf("trusted comment = %q, want %q", got, trusted)
	}

	// A prehashed signature over a different message must still fail.
	if _, err := Verify(kp.PublicKeyString(), []byte("other"), []byte(content)); err == nil {
		t.Fatal("expected verification failure for a tampered message")
	}
}

func mustGenerate(t *testing.T) *KeyPair {
	t.Helper()
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	return kp
}

func flipBit(b []byte, idx int) []byte {
	out := append([]byte(nil), b...)
	out[idx] ^= 0x01
	return out
}

// repairChk recomputes the trailing "chk" field so that a mutated secret key still passes the
// checksum check, isolating the structural (seed/public-key) consistency check.
func repairChk(b []byte) []byte {
	out := append([]byte(nil), b...)
	copy(out[126:158], secretKeyChecksum(out[0:2], out[54:62], out[62:126]))
	return out
}

// The official CLI signs prehashed by default and rust clients refuse legacy signatures outright,
// so the provider must emit "ED" while still being able to verify an older "Ed" one.
func TestSignEmitsPrehashedSignature(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate key pair: %v", err)
	}
	message := []byte(`{"filetype":"nscl/v0.10"}`)
	sig, err := kp.Sign(message, "test", "namespace:minecraft")
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(sig)), "\n")
	if len(lines) != 4 {
		t.Fatalf("minisig should have 4 lines, got %d:\n%s", len(lines), sig)
	}
	raw, err := base64.StdEncoding.DecodeString(lines[1])
	if err != nil {
		t.Fatalf("decode signature line: %v", err)
	}
	if string(raw[0:2]) != "ED" {
		t.Fatalf("signature algorithm = %q, want \"ED\" (prehashed)", string(raw[0:2]))
	}
	if _, err := Verify(kp.PublicKeyString(), message, sig); err != nil {
		t.Fatalf("verify own signature: %v", err)
	}
}

// A legacy "Ed" signature from an older release must still verify: rotating the algorithm must not
// orphan manifests that are already published.
func TestVerifyAcceptsLegacySignature(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("generate key pair: %v", err)
	}
	message := []byte(`{"filetype":"nscl/v0.10"}`)
	trusted := "namespace:minecraft revision:1"

	sig := ed25519.Sign(kp.PrivateKey, message)
	sigBin := make([]byte, 74)
	copy(sigBin[0:2], "Ed")
	copy(sigBin[2:10], kp.KeyID[:])
	copy(sigBin[10:74], sig)

	global := ed25519.Sign(kp.PrivateKey, append(append([]byte(nil), sig...), []byte(trusted)...))
	var out strings.Builder
	fmt.Fprintf(&out, "untrusted comment: test\n%s\ntrusted comment: %s\n%s\n",
		base64.StdEncoding.EncodeToString(sigBin), trusted, base64.StdEncoding.EncodeToString(global))

	got, err := Verify(kp.PublicKeyString(), message, []byte(out.String()))
	if err != nil {
		t.Fatalf("legacy signature should verify: %v", err)
	}
	if got != trusted {
		t.Fatalf("trusted comment = %q, want %q", got, trusted)
	}
}
