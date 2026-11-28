package publisher

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The values below were produced by an implementation written straight from the AWS SigV4
// documentation (independent of this package) for the exact request assembled by the test:
//
//	PUT /example-bucket/v010/minecraft/latest.json
//	content-type: application/json
//	body: {"hello":"world"}
//	x-amz-date: 20260102T030405Z
//
// Pinning the full 64 hex digest is the point: the integration test used to assert only the
// "AWS4-HMAC-SHA256 Credential=" prefix, so a signature truncated to 32 hex characters, or one
// computed over the wrong payload, still looked green.
const (
	katAccessKey      = "AKIDEXAMPLE"
	katSecretKey      = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"
	katBody           = `{"hello":"world"}`
	katPayloadHash    = "93a23971a914e5eacbf0a8d25154cda309c3c1c72fbb9914d47c60f3cb681588"
	katCanonicalHash  = "60764cf70fd8bb1617c16741468306b16e6e69f78d78dae3c4b58121f9037618"
	katSignature      = "99873ae24292a00468a7ace034868697b72f6e32a0112751da39b8d67316cde6"
	katCanonicalURI   = "/example-bucket/v010/minecraft/latest.json"
	katHostHeader     = "s3.example.com"
	katSignedHeaders  = "content-type;host;x-amz-content-sha256;x-amz-date"
	katContentTypeTag = "application/json"
)

var katTime = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

func newKATStorage() *S3Storage {
	return &S3Storage{
		name:           "kat",
		endpoint:       "https://s3.example.com",
		region:         "auto",
		bucket:         "example-bucket",
		accessKey:      katAccessKey,
		secretKey:      katSecretKey,
		forcePathStyle: true,
		client:         &http.Client{Timeout: time.Second},
	}
}

func signedKATRequest(t *testing.T, body string, contentType string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, "https://s3.example.com"+katCanonicalURI, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	newKATStorage().signRequestV4(req, katCanonicalURI, katHostHeader, []byte(body), katTime)
	return req
}

// TestSigV4KnownAnswerSignature is the golden test the mutation audit asked for: it fails if the
// canonical request, the signing key derivation or the final digest drifts in any way.
func TestSigV4KnownAnswerSignature(t *testing.T) {
	req := signedKATRequest(t, katBody, katContentTypeTag)

	if got := req.Header.Get("X-Amz-Date"); got != "20260102T030405Z" {
		t.Fatalf("X-Amz-Date = %q, want 20260102T030405Z", got)
	}
	if got := req.Header.Get("X-Amz-Content-Sha256"); got != katPayloadHash {
		t.Fatalf("X-Amz-Content-Sha256 = %q, want %q", got, katPayloadHash)
	}

	auth := req.Header.Get("Authorization")
	want := "AWS4-HMAC-SHA256 Credential=" + katAccessKey + "/20260102/auto/s3/aws4_request, " +
		"SignedHeaders=" + katSignedHeaders + ", Signature=" + katSignature
	if auth != want {
		t.Fatalf("Authorization mismatch:\n got %q\nwant %q", auth, want)
	}

	sig := signatureOf(t, auth)
	if len(sig) != 64 {
		t.Fatalf("signature is %d hex characters, want 64: %q", len(sig), sig)
	}
	if strings.ToLower(sig) != sig {
		t.Fatalf("signature must be lowercase hex, got %q", sig)
	}
}

// TestSigV4MatchesAnIndependentRecomputation rebuilds the canonical request here instead of
// trusting the production helper, so a change to how headers are canonicalized shows up as a
// signature mismatch rather than as a silently different-but-self-consistent signature.
func TestSigV4MatchesAnIndependentRecomputation(t *testing.T) {
	req := signedKATRequest(t, katBody, katContentTypeTag)

	sum := sha256.Sum256([]byte(katBody))
	payloadHash := hex.EncodeToString(sum[:])
	if payloadHash != katPayloadHash {
		t.Fatalf("payload hash = %q, want %q", payloadHash, katPayloadHash)
	}

	canonicalHeaders := strings.Join([]string{
		"content-type:" + katContentTypeTag,
		"host:" + katHostHeader,
		"x-amz-content-sha256:" + payloadHash,
		"x-amz-date:20260102T030405Z",
		"",
	}, "\n")
	canonicalRequest := strings.Join([]string{
		http.MethodPut,
		katCanonicalURI,
		"",
		canonicalHeaders,
		katSignedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	if got := hex.EncodeToString(crSum[:]); got != katCanonicalHash {
		t.Fatalf("canonical request hash = %q, want %q\ncanonical request:\n%s", got, katCanonicalHash, canonicalRequest)
	}

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		"20260102T030405Z",
		"20260102/auto/s3/aws4_request",
		katCanonicalHash,
	}, "\n")

	mac := hmac.New(sha256.New, []byte("AWS4"+katSecretKey))
	mac.Write([]byte("20260102"))
	key := mac.Sum(nil)
	for _, part := range []string{"auto", "s3", "aws4_request"} {
		mac = hmac.New(sha256.New, key)
		mac.Write([]byte(part))
		key = mac.Sum(nil)
	}
	mac = hmac.New(sha256.New, key)
	mac.Write([]byte(stringToSign))
	want := hex.EncodeToString(mac.Sum(nil))

	if got := signatureOf(t, req.Header.Get("Authorization")); got != want {
		t.Fatalf("signature = %q, independent recomputation = %q", got, want)
	}
	if want != katSignature {
		t.Fatalf("independent recomputation = %q, golden value = %q", want, katSignature)
	}
}

// TestSigV4BindsTheBody covers the "payload hash ignores the body" mutation: two different bodies
// must not sign the same, and the header must carry the real digest.
func TestSigV4BindsTheBody(t *testing.T) {
	first := signedKATRequest(t, katBody, katContentTypeTag)
	second := signedKATRequest(t, `{"hello":"worlD"}`, katContentTypeTag)

	if first.Header.Get("X-Amz-Content-Sha256") == second.Header.Get("X-Amz-Content-Sha256") {
		t.Fatalf("payload hash did not change with the body")
	}
	if signatureOf(t, first.Header.Get("Authorization")) == signatureOf(t, second.Header.Get("Authorization")) {
		t.Fatalf("signature did not change with the body")
	}
}

// TestSigV4SignsContentTypeOnlyWhenPresent keeps the signed-header list stable: a bucket that sends
// no Content-Type must not accidentally sign an empty one.
func TestSigV4SignsContentTypeOnlyWhenPresent(t *testing.T) {
	req := signedKATRequest(t, katBody, "")
	auth := req.Header.Get("Authorization")
	if strings.Contains(auth, "content-type") {
		t.Fatalf("content-type was signed even though the request had none: %q", auth)
	}
	if !strings.Contains(auth, "SignedHeaders=host;x-amz-content-sha256;x-amz-date") {
		t.Fatalf("unexpected signed headers: %q", auth)
	}
}

var signaturePattern = regexp.MustCompile(`Signature=([0-9a-f]+)$`)

func signatureOf(t *testing.T, authorization string) string {
	t.Helper()
	m := signaturePattern.FindStringSubmatch(authorization)
	if m == nil {
		t.Fatalf("Authorization header has no lowercase-hex signature: %q", authorization)
	}
	return m[1]
}
