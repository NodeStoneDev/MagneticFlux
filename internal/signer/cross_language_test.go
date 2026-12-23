package signer

import (
	"bytes"
	"testing"
)

// This vector is shared with MagneticFluxWorker/test/vector.test.ts. The Worker
// derives the same bytes independently with tweetnacl + blakejs; keeping this
// test ensures the Go signer and Worker signer stay byte-for-byte compatible.
func TestMinisignMatchesWorkerVector(t *testing.T) {
	const (
		privB64   = "RWQAAEIyAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAQIDBAUGBwgBAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4fIHm1Vi6P5lT5QHixEuipi6eQH4U65pW+1+DjkQutBJZk3bAzVPc+q3M9L7X/F8NBIAnwoP6mYdVGqLxL2TJe0sQ="
		pubStr    = "RWQBAgMEBQYHCHm1Vi6P5lT5QHixEuipi6eQH4U65pW+1+DjkQutBJZk"
		message   = `{"filetype":"nscl/v0.11","namespace":"minecraft","revision":7,"generatedBy":"vector-provider","generateDate":"2026-12-22T10:00:00Z"}`
		untrusted = "signature from vector-provider for bucket asxz-r2 (nscl/v0.11)"
		trusted   = "namespace:minecraft revision:7 date:2026-12-22T10:00:00Z protocol:v011 bucket:asxz-r2"
		want      = "untrusted comment: signature from vector-provider for bucket asxz-r2 (nscl/v0.11)\n" +
			"RUQBAgMEBQYHCKp/hzov03gFcqi0EitcitYWCyDvWxoUx8dQqPHFIxtVWHvBM5vxZaKDLM6/1XlYboya7xqZOofUulQrx7KrjQ0=\n" +
			"trusted comment: namespace:minecraft revision:7 date:2026-12-22T10:00:00Z protocol:v011 bucket:asxz-r2\n" +
			"bxjridIwS3Z1elogGhCYQ6ExEzbsVG7BFm7exwounfeKD1miJDmNAbM2/Nzwn4Tbu4wDK7W+Jdrkw5xOZjRICQ==\n"
	)

	kp, err := ParsePrivateKey("untrusted comment: minisign unencrypted secret key\n" + privB64 + "\n")
	if err != nil {
		t.Fatalf("ParsePrivateKey: %v", err)
	}
	if kp.PublicKeyString() != pubStr {
		t.Fatalf("public key = %q, want %q", kp.PublicKeyString(), pubStr)
	}
	got, err := kp.Sign([]byte(message), untrusted, trusted)
	if err != nil {
		t.Fatalf("Sign: %v", err)
	}
	if !bytes.Equal(got, []byte(want)) {
		t.Fatalf("signature bytes differ from Worker vector:\ngot  %q\nwant %q", got, want)
	}
	if _, err := Verify(pubStr, []byte(message), got); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}
