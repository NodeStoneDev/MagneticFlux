package signer

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Minisign implementation in pure Go, interoperable with the official minisign CLI.
//
// Standard Minisign binary layouts (see upstream src/minisign.h):
// - Public key binary (42 bytes):
//     [0..2]   sig_alg ("Ed" = 0x45, 0x64)
//     [2..10]  keynum (8 random bytes, stored little-endian)
//     [10..42] Ed25519 public key (32 bytes)
// - Secret key binary (158 bytes):
//     [0..2]   sig_alg ("Ed")
//     [2..4]   kdf_alg ("\x00\x00" unencrypted, "Sc" scrypt-encrypted)
//     [4..6]   chk_alg ("B2" = BLAKE2b-256 checksum of sig_alg||keynum||sk)
//     [6..38]  kdf_salt (32 bytes)
//     [38..46] kdf_opslimit (8 bytes, little-endian)
//     [46..54] kdf_memlimit (8 bytes, little-endian)
//     [54..62] keynum (8 bytes)
//     [62..126] Ed25519 secret key (64 bytes: seed || public key)
//     [126..158] chk (32 bytes)
// - Signature binary (74 bytes):
//     [0..2]   sig_alg ("Ed" = legacy, signature over the message itself;
//                       "ED" = prehashed, signature over BLAKE2b-512(message))
//     [2..10]  keynum (8 bytes)
//     [10..74] Ed25519 signature (64 bytes)
//
// Only unencrypted secret keys are supported: an encrypted key (kdf_alg "Sc") is rejected
// loudly instead of being silently misinterpreted. Encrypted keys can be converted with
// `minisign -C -W -s minisign.key` before use.

const (
	seckeyLen       = 158
	chkOffset       = 126
	keynumOffset    = 54
	secretKeyOffset = 62
	secretKeyEnd    = 126

	// chkAlgBLAKE2b is the only checksum algorithm the official CLI accepts.
	chkAlgBLAKE2b = "B2"

	sigAlgLegacy  = "Ed" // Ed25519 over the raw message
	sigAlgHashed  = "ED" // Ed25519 over BLAKE2b-512(message), the official default
	prehashLength = 64
)

type KeyPair struct {
	KeyID      [8]byte
	PublicKey  ed25519.PublicKey
	PrivateKey ed25519.PrivateKey
}

// PublicKey is a parsed Minisign public key (the "RW..." string from minisign.pub).
type PublicKey struct {
	KeyID   [8]byte
	Key     ed25519.PublicKey
	Encoded string
}

// ParsePublicKey parses and validates a 56-character Base64 Minisign public key string.
func ParsePublicKey(pubKeyStr string) (*PublicKey, error) {
	trimmed := strings.TrimSpace(pubKeyStr)
	pubRaw, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("decode minisign public key base64: %w", err)
	}
	if len(pubRaw) != 42 || pubRaw[0] != 'E' || pubRaw[1] != 'd' {
		return nil, errors.New("invalid minisign public key: want base64 of 2-byte \"Ed\", 8-byte key id and 32-byte Ed25519 public key")
	}
	var keyID [8]byte
	copy(keyID[:], pubRaw[2:10])
	return &PublicKey{
		KeyID:   keyID,
		Key:     ed25519.PublicKey(pubRaw[10:42]),
		Encoded: trimmed,
	}, nil
}

// KeyIDString renders the key id the way the minisign CLI prints it.
func (p *PublicKey) KeyIDString() string {
	return fmt.Sprintf("%016X", binary.LittleEndian.Uint64(p.KeyID[:]))
}

// Fingerprint is the key id plus eight bytes of BLAKE2b over the encoded public key string.
func (p *PublicKey) Fingerprint() string {
	sum := blake2b256([]byte(p.Encoded))
	return fmt.Sprintf("%s:%s", p.KeyIDString(), strings.ToUpper(hex.EncodeToString(sum[:8])))
}

// PublicKeyString returns the canonical Base64 Minisign public key string.
func (p *PublicKey) PublicKeyString() string {
	return p.Encoded
}

// GenerateKeyPair generates a new Minisign Ed25519 key pair with a random 8-byte keynum.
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
	return fmt.Sprintf("untrusted comment: minisign public key %s\n%s\n", kp.KeyIDString(), kp.PublicKeyString())
}

// KeyIDString renders the 8-byte key id the way the minisign CLI prints it.
func (kp *KeyPair) KeyIDString() string {
	return fmt.Sprintf("%016X", binary.LittleEndian.Uint64(kp.KeyID[:]))
}

// Fingerprint is a short, human-checkable identifier for the signing key: the key id plus eight
// bytes of BLAKE2b over the encoded public key. `-keycheck` prints it and compares it against the
// key pinned in the state file, so a silently replaced key is caught before clients start
// rejecting every manifest.
func (kp *KeyPair) Fingerprint() string {
	sum := blake2b256([]byte(kp.PublicKeyString()))
	return fmt.Sprintf("%s:%s", kp.KeyIDString(), strings.ToUpper(hex.EncodeToString(sum[:8])))
}

// secretKeyChecksum computes the official "chk" field: BLAKE2b-256(sig_alg || keynum || sk).
func secretKeyChecksum(sigAlg []byte, keynum, sk []byte) []byte {
	payload := make([]byte, 0, 2+8+64)
	payload = append(payload, sigAlg...)
	payload = append(payload, keynum...)
	payload = append(payload, sk...)
	return blake2b256(payload)
}

// PrivateKeyFileContent serializes the keypair as an unencrypted 158-byte minisign.key file
// that the official CLI can load (`minisign -R`, `minisign -C`, `minisign -S`).
func (kp *KeyPair) PrivateKeyFileContent() string {
	buf := make([]byte, seckeyLen)
	buf[0] = 'E'
	buf[1] = 'd'
	// [2..4] kdf_alg stays "\x00\x00": unencrypted.
	copy(buf[4:6], chkAlgBLAKE2b)
	// [6..54] kdf_salt / kdf_opslimit / kdf_memlimit stay zero for unencrypted keys.
	copy(buf[keynumOffset:keynumOffset+8], kp.KeyID[:])
	copy(buf[secretKeyOffset:secretKeyEnd], kp.PrivateKey)
	copy(buf[chkOffset:], secretKeyChecksum(buf[0:2], buf[keynumOffset:keynumOffset+8], buf[secretKeyOffset:secretKeyEnd]))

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

// ParsePrivateKey parses an unencrypted Minisign secret key file.
//
// The length and every algorithm tag are checked exactly: a truncated, corrupted or
// encrypted key must fail loudly rather than yield a silently wrong key that signs with
// a public key nobody published.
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
	if len(raw) != seckeyLen {
		return nil, fmt.Errorf("unsupported minisign secret key length %d (want %d): was an actual secret key given?", len(raw), seckeyLen)
	}
	if raw[0] != 'E' || raw[1] != 'd' {
		return nil, fmt.Errorf("unsupported minisign secret key algorithm %q", string(raw[0:2]))
	}

	switch string(raw[2:4]) {
	case "\x00\x00":
		// unencrypted, as expected
	case "Sc":
		return nil, errors.New("minisign secret key is passphrase-encrypted (kdf_alg=\"Sc\"); convert it with `minisign -C -W -s <key>` or generate an unencrypted key")
	default:
		return nil, fmt.Errorf("unsupported minisign secret key kdf_alg %q", string(raw[2:4]))
	}

	keynum := raw[keynumOffset : keynumOffset+8]
	sk := raw[secretKeyOffset:secretKeyEnd]
	chk := raw[chkOffset:seckeyLen]

	switch string(raw[4:6]) {
	case chkAlgBLAKE2b:
		if !isAllZero(chk) {
			want := secretKeyChecksum(raw[0:2], keynum, sk)
			if subtle.ConstantTimeCompare(want, chk) != 1 {
				return nil, errors.New("minisign secret key checksum mismatch: the key file is corrupted")
			}
		}
	case "\x00\x00":
		// Tolerated for keys produced by tools that omit the checksum.
	default:
		return nil, fmt.Errorf("unsupported minisign secret key chk_alg %q", string(raw[4:6]))
	}

	var keyID [8]byte
	copy(keyID[:], keynum)

	privBytes := make([]byte, ed25519.PrivateKeySize)
	copy(privBytes, sk)
	priv := ed25519.PrivateKey(privBytes)
	// ed25519.PrivateKey.Public() merely copies the trailing 32 bytes, so the embedded public
	// key is re-derived from the seed to prove the file is self-consistent.
	derived := ed25519.NewKeyFromSeed(privBytes[:ed25519.SeedSize])
	if !bytes.Equal(derived[ed25519.SeedSize:], privBytes[ed25519.SeedSize:]) {
		return nil, errors.New("minisign secret key is inconsistent: embedded public key does not match its seed")
	}
	pub := priv.Public().(ed25519.PublicKey)

	return &KeyPair{
		KeyID:      keyID,
		PublicKey:  pub,
		PrivateKey: priv,
	}, nil
}

func isAllZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

// Sign signs the message bytes and produces a standard 4-line `.minisig` file content:
// Line 1: untrusted comment: <untrustedComment>
// Line 2: Base64( "Ed" || KeyNum(8B) || Signature(64B) )
// Line 3: trusted comment: <trustedComment>
// Line 4: Base64( Ed25519_Sign(Signature(64B) || []byte(trustedComment)) )
//
// The prehashed ("ED") algorithm is used, matching the official CLI default
// (`minisign -S`, i.e. SIGALG_HASHED). Verifiers that only implement the legacy "Ed" form reject
// these signatures, but the reverse is far worse: `rust` clients such as rust-minisign-verify fail
// closed with UnsupportedLegacyMode on "Ed", so a legacy signature is unusable for the whole
// prehashed-only half of the ecosystem.
func (kp *KeyPair) Sign(message []byte, untrustedComment, trustedComment string) ([]byte, error) {
	if untrustedComment == "" {
		untrustedComment = "signature from MagneticFlux"
	}
	if trustedComment == "" {
		trustedComment = "namespace:minecraft"
	}
	// The comment is written into the file as a single line; a newline would corrupt the format.
	if strings.ContainsAny(untrustedComment, "\r\n") {
		return nil, errors.New("untrusted comment must not contain line breaks")
	}
	if strings.ContainsAny(trustedComment, "\r\n") {
		return nil, errors.New("trusted comment must not contain line breaks")
	}

	sig := ed25519.Sign(kp.PrivateKey, blake2b512(message))

	sigBin := make([]byte, 74)
	copy(sigBin[0:2], sigAlgHashed)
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
// Both signature algorithms are accepted: legacy "Ed" (over the message) and prehashed "ED"
// (over BLAKE2b-512 of the message), the latter being the official CLI default.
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
	if len(sigBin) != 74 {
		return "", errors.New("invalid signature length")
	}
	alg := string(sigBin[0:2])
	if alg != sigAlgLegacy && alg != sigAlgHashed {
		return "", fmt.Errorf("invalid signature algorithm %q", alg)
	}
	if !bytes.Equal(sigBin[2:10], keyID) {
		return "", errors.New("key ID mismatch")
	}
	fileSig := sigBin[10:74]

	signedContent := message
	if alg == sigAlgHashed {
		signedContent = blake2b512(message)
	}
	if !ed25519.Verify(pubKey, signedContent, fileSig) {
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
