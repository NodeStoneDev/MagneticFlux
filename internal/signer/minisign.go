package signer

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Minisign Pure-Go Implementation (compatible with standard minisign CLI & NodeStone SDK).
// Supports unencrypted Minisign secret keys and generating/verifying standard .minisig files
// with custom untrusted & trusted comments.
//
// Standard Minisign binary layouts:
// - Public key binary (42 bytes):
//     [0..2]   SigAlg ("Ed" = 0x45, 0x64)
//     [2..10]  KeyID (8 random bytes, little-endian uint64)
//     [10..42] Ed25519 Public Key (32 bytes)
// - Unencrypted secret key binary (104 bytes):
//     [0..2]   SigAlg ("Ed")
//     [2..4]   KdfAlg ("\x00\x00" for unencrypted)
//     [4..6]   ChkAlg ("B2" or "\x00\x00"; we support both standard unencrypted & raw hex/base64)
//     [6..38]  KdfSalt (32 zero bytes)
//     [38..46] KdfOpsLimit (8 zero bytes)
//     [46..54] KdfMemLimit (8 zero bytes)
//     [54..62] KeyID (8 bytes)
//     [62..126] Ed25519 Secret Key (64 bytes)
// - Signature binary (74 bytes):
//     [0..2]   SigAlg ("Ed" for pure Ed25519 over message)
//     [2..10]  KeyID (8 bytes)
//     [10..74] Ed25519 Signature (64 bytes)

type KeyPair struct {
	KeyID      [8]byte
	PublicKey  ed25519.PublicKey
	PrivateKey ed25519.PrivateKey
}

// GenerateKeyPair generates a new Minisign Ed25519 key pair with a random 8-byte KeyID.
func GenerateKeyPair() (*KeyPair, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate ed25519 key: %w", err)
	}
	var keyID [8]byte
	if _, err := rand.Read(keyID[:]); err != nil {
		return nil, fmt.Errorf("generate key id: %w", err)
	}
	return &KeyPair{
		KeyID:      keyID,
		PublicKey:  pub,
		PrivateKey: priv,
	}, nil
}

// PublicKeyString returns the standard 56-character Base64 Minisign public key string (starts with "RW").
func (kp *KeyPair) PublicKeyString() string {
	buf := make([]byte, 42)
	buf[0] = 'E'
	buf[1] = 'd'
	copy(buf[2:10], kp.KeyID[:])
	copy(buf[10:42], kp.PublicKey)
	return base64.StdEncoding.EncodeToString(buf)
}

// PublicKeyFileContent returns the standard 2-line minisign.pub content.
func (kp *KeyPair) PublicKeyFileContent() string {
	keyIDHex := fmt.Sprintf("%016X", binary.LittleEndian.Uint64(kp.KeyID[:]))
	pubStr := kp.PublicKeyString()
	return fmt.Sprintf("untrusted comment: minisign public key %s\n%s\n", keyIDHex, pubStr)
}

// PrivateKeyFileContent serializes the keypair as an unencrypted minisign.key file.
func (kp *KeyPair) PrivateKeyFileContent() string {
	// 2 (Ed) + 2 (KDF=00) + 2 (Chk=00) + 32 (salt) + 8 (ops) + 8 (mem) + 8 (KeyID) + 64 (Ed25519 priv) = 126 bytes
	buf := make([]byte, 126)
	buf[0] = 'E'
	buf[1] = 'd'
	copy(buf[54:62], kp.KeyID[:])
	copy(buf[62:126], kp.PrivateKey)
	b64 := base64.StdEncoding.EncodeToString(buf)
	return fmt.Sprintf("untrusted comment: minisign unencrypted secret key\n%s\n", b64)
}

// SaveKeyFiles writes the private key and public key files to disk.
func (kp *KeyPair) SaveKeyFiles(privPath, pubPath string) error {
	if err := os.MkdirAll(filepath.Dir(privPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(privPath, []byte(kp.PrivateKeyFileContent()), 0o600); err != nil {
		return err
	}
	if pubPath != "" {
		if err := os.MkdirAll(filepath.Dir(pubPath), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(pubPath, []byte(kp.PublicKeyFileContent()), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// LoadPrivateKey loads a Minisign private key from file (or auto-generates one if autoGenerate is true and file doesn't exist).
func LoadPrivateKey(privPath string, autoGenerate bool) (*KeyPair, error) {
	data, err := os.ReadFile(privPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && autoGenerate {
			kp, genErr := GenerateKeyPair()
			if genErr != nil {
				return nil, genErr
			}
			pubPath := privPath + ".pub"
			if saveErr := kp.SaveKeyFiles(privPath, pubPath); saveErr != nil {
				return nil, saveErr
			}
			return kp, nil
		}
		return nil, fmt.Errorf("read minisign key %q: %w", privPath, err)
	}
	return ParsePrivateKey(string(data))
}

// ParsePrivateKey parses a Minisign private key file content.
func ParsePrivateKey(content string) (*KeyPair, error) {
	lines := strings.Split(strings.TrimSpace(content), "\n")
	var b64Line string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "untrusted comment:") {
			continue
		}
		b64Line = trimmed
		break
	}
	if b64Line == "" {
		return nil, errors.New("empty minisign private key content")
	}
	raw, err := base64.StdEncoding.DecodeString(b64Line)
	if err != nil {
		return nil, fmt.Errorf("decode minisign private key base64: %w", err)
	}
	// Check our 126-byte unencrypted format or 74-byte compact format
	if len(raw) >= 126 && raw[0] == 'E' && raw[1] == 'd' {
		var keyID [8]byte
		copy(keyID[:], raw[54:62])
		privBytes := make([]byte, ed25519.PrivateKeySize)
		copy(privBytes, raw[62:126])
		priv := ed25519.PrivateKey(privBytes)
		pub := priv.Public().(ed25519.PublicKey)
		return &KeyPair{
			KeyID:      keyID,
			PublicKey:  pub,
			PrivateKey: priv,
		}, nil
	}
	if len(raw) == 74 && raw[0] == 'E' && raw[1] == 'd' {
		var keyID [8]byte
		copy(keyID[:], raw[2:10])
		priv := ed25519.PrivateKey(raw[10:74])
		pub := priv.Public().(ed25519.PublicKey)
		return &KeyPair{
			KeyID:      keyID,
			PublicKey:  pub,
			PrivateKey: priv,
		}, nil
	}
	return nil, fmt.Errorf("unsupported or encrypted minisign key format (len=%d); please provide an unencrypted minisign key", len(raw))
}

// Sign signs the message bytes and produces a standard 4-line `.minisig` file content:
// Line 1: untrusted comment: <untrustedComment>
// Line 2: Base64( "Ed" || KeyID(8B) || Signature(64B) )
// Line 3: trusted comment: <trustedComment>
// Line 4: Base64( Ed25519_Sign(Signature(64B) || []byte(trustedComment)) )
func (kp *KeyPair) Sign(message []byte, untrustedComment, trustedComment string) ([]byte, error) {
	if untrustedComment == "" {
		untrustedComment = "signature from NodeStone Compass Provider"
	}
	if trustedComment == "" {
		trustedComment = "namespace:minecraft"
	}

	// Pure Ed25519 signature ("Ed") over the file content
	sig := ed25519.Sign(kp.PrivateKey, message)

	sigBin := make([]byte, 74)
	sigBin[0] = 'E'
	sigBin[1] = 'd'
	copy(sigBin[2:10], kp.KeyID[:])
	copy(sigBin[10:74], sig)
	sigB64 := base64.StdEncoding.EncodeToString(sigBin)

	// Global signature over: raw 64-byte file signature + trustedComment bytes (without "trusted comment: " prefix)
	globalPayload := make([]byte, 0, len(sig)+len(trustedComment))
	globalPayload = append(globalPayload, sig...)
	globalPayload = append(globalPayload, []byte(trustedComment)...)
	globalSig := ed25519.Sign(kp.PrivateKey, globalPayload)
	globalSigB64 := base64.StdEncoding.EncodeToString(globalSig)

	var out bytes.Buffer
	fmt.Fprintf(&out, "untrusted comment: %s\n", untrustedComment)
	fmt.Fprintf(&out, "%s\n", sigB64)
	fmt.Fprintf(&out, "trusted comment: %s\n", trustedComment)
	fmt.Fprintf(&out, "%s\n", globalSigB64)
	return out.Bytes(), nil
}

// Verify verifies a `.minisig` content against message bytes and a Minisign public key string ("RW...").
// It returns the verified trusted comment on success.
func Verify(pubKeyStr string, message, minisigBytes []byte) (string, error) {
	pubRaw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubKeyStr))
	if err != nil {
		return "", fmt.Errorf("decode public key base64: %w", err)
	}
	if len(pubRaw) != 42 || pubRaw[0] != 'E' || pubRaw[1] != 'd' {
		return "", fmt.Errorf("invalid minisign public key")
	}
	keyID := pubRaw[2:10]
	pubKey := ed25519.PublicKey(pubRaw[10:42])

	lines := strings.Split(strings.ReplaceAll(strings.TrimSpace(string(minisigBytes)), "\r\n", "\n"), "\n")
	if len(lines) < 4 {
		return "", fmt.Errorf("invalid minisig format: expected 4 lines, got %d", len(lines))
	}
	if !strings.HasPrefix(lines[0], "untrusted comment: ") {
		return "", errors.New("missing untrusted comment header")
	}
	sigBin, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil {
		return "", fmt.Errorf("decode signature line: %w", err)
	}
	if len(sigBin) != 74 || sigBin[0] != 'E' || sigBin[1] != 'd' {
		return "", errors.New("invalid signature algorithm or length")
	}
	if !bytes.Equal(sigBin[2:10], keyID) {
		return "", errors.New("key ID mismatch")
	}
	fileSig := sigBin[10:74]

	if !ed25519.Verify(pubKey, message, fileSig) {
		return "", errors.New("file signature verification failed")
	}

	const trustedPrefix = "trusted comment: "
	if !strings.HasPrefix(lines[2], trustedPrefix) {
		return "", errors.New("missing trusted comment line")
	}
	trustedComment := strings.TrimPrefix(lines[2], trustedPrefix)

	globalSig, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[3]))
	if err != nil || len(globalSig) != ed25519.SignatureSize {
		return "", errors.New("invalid global signature line")
	}

	globalPayload := make([]byte, 0, len(fileSig)+len(trustedComment))
	globalPayload = append(globalPayload, fileSig...)
	globalPayload = append(globalPayload, []byte(trustedComment)...)

	if !ed25519.Verify(pubKey, globalPayload, globalSig) {
		return "", errors.New("trusted comment global signature verification failed")
	}

	return trustedComment, nil
}
