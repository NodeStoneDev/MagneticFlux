package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client talks to the MagneticFlux Worker control plane over its authenticated JSON API.
// The bearer token is supplied by the caller from an environment variable and is never
// included in errors, logs or state files.
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// APIError is a structured error response from the Worker.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
	Details    json.RawMessage
}

func (e *APIError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("worker API %d %s: %s", e.StatusCode, e.Code, e.Message)
	}
	return fmt.Sprintf("worker API %d: %s", e.StatusCode, e.Message)
}

// IsCode reports whether err is a Worker API error with the given error code.
func IsCode(err error, code string) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Code == code
}

// IsAuthError reports whether err is a Worker API error caused by a missing/revoked token or a
// permission mismatch. The provider reacts to these by trying one bootstrap refresh; if the
// refresh is rejected too, managed credentials and configuration are cleared and the provider
// stops instead of continuing with stale credentials.
func IsAuthError(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden)
}

// NewClient creates a Worker API client. baseURL is an origin such as https://flux.nodest.one.
func NewClient(baseURL, token string, timeout time.Duration) (*Client, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return nil, errors.New("control plane URL is empty")
	}
	if strings.TrimSpace(token) == "" {
		return nil, errors.New("control plane token is empty")
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	return &Client{
		baseURL: baseURL,
		token:   token,
		http: &http.Client{
			Timeout: timeout,
		},
	}, nil
}

type errorBody struct {
	Error struct {
		Code    string          `json:"code"`
		Message string          `json:"message"`
		Details json.RawMessage `json:"details"`
	} `json:"error"`
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return fmt.Errorf("encode worker request %s %s: %w", method, path, err)
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return fmt.Errorf("build worker request %s %s: %w", method, path, err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("worker request %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	// Bound the response so a misbehaving upstream cannot exhaust provider memory. Manifests
	// travel in requests, signatures are small, and status/complete responses are tiny.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read worker response %s %s: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		apiErr := &APIError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(raw))}
		var parsed errorBody
		if json.Unmarshal(raw, &parsed) == nil && (parsed.Error.Code != "" || parsed.Error.Message != "") {
			apiErr.Code = parsed.Error.Code
			apiErr.Message = parsed.Error.Message
			apiErr.Details = parsed.Error.Details
		}
		if len(apiErr.Message) > 512 {
			apiErr.Message = apiErr.Message[:512] + "…"
		}
		return apiErr
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode worker response %s %s: %w", method, path, err)
	}
	return nil
}

// BootstrapCredentials is one bucket's S3/R2 connection data and credentials, decrypted by the
// Worker for the authenticated machine.
type BootstrapCredentials struct {
	Endpoint       string `json:"endpoint"`
	Region         string `json:"region"`
	Bucket         string `json:"bucket"`
	Prefix         string `json:"prefix"`
	ForcePathStyle bool   `json:"force_path_style"`
	AccessKey      string `json:"access_key"`
	SecretKey      string `json:"secret_key"`
}

// BootstrapResponse is the token-only provisioning payload. Config is the stored provider
// configuration (without S3 keys); Credentials carries the S3 secrets registered by the
// operator. Both are returned only to an authenticated, enabled machine token and must never be
// logged or persisted by the provider.
type BootstrapResponse struct {
	Name                string                          `json:"name"`
	GeneratedBy         string                          `json:"generatedBy"`
	Namespace           string                          `json:"namespace"`
	Buckets             []string                        `json:"buckets"`
	ConfigVersion       int64                           `json:"configVersion"`
	StateVersion        string                          `json:"stateVersion"`
	RefreshAfterSeconds int                             `json:"refreshAfterSeconds"`
	Config              json.RawMessage                 `json:"config"`
	Credentials         map[string]BootstrapCredentials `json:"credentials"`
}

// Bootstrap fetches the machine's full provider configuration and S3 credentials. This endpoint
// is only available with a valid machine bearer token; revoked tokens get 401.
func (c *Client) Bootstrap(ctx context.Context) (*BootstrapResponse, error) {
	var out BootstrapResponse
	if err := c.do(ctx, http.MethodGet, "/v1/provider/bootstrap", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AcquireRequest asks for the namespace's build lease and the next revision.
type AcquireRequest struct {
	Namespace     string `json:"namespace"`
	TriggerDigest string `json:"triggerDigest"`
	BaseRevision  int64  `json:"baseRevision"`
	Force         bool   `json:"force,omitempty"`
}

// AcquireResponse covers both the "acquired" and "already_published" outcomes.
type AcquireResponse struct {
	State                    string `json:"state"`
	LeaseID                  string `json:"leaseId"`
	Revision                 int64  `json:"revision"`
	Namespace                string `json:"namespace"`
	GeneratedBy              string `json:"generatedBy"`
	ExpiresAt                string `json:"expiresAt"`
	HeartbeatIntervalSeconds int    `json:"heartbeatIntervalSeconds"`
	LeaseTTLSeconds          int    `json:"leaseTtlSeconds"`
	PublishedRevision        int64  `json:"publishedRevision"`
	PublishedAt              string `json:"publishedAt"`
	PublishedBy              string `json:"publishedBy"`
	TriggerDigest            string `json:"triggerDigest"`
}

// Acquire takes the build lease. baseRevision must equal the Worker's published revision.
func (c *Client) Acquire(ctx context.Context, req AcquireRequest) (*AcquireResponse, error) {
	var out AcquireResponse
	if err := c.do(ctx, http.MethodPost, "/v1/locks/acquire", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// HeartbeatResponse is returned by the lease renewal endpoint.
type HeartbeatResponse struct {
	LeaseID                  string `json:"leaseId"`
	ExpiresAt                string `json:"expiresAt"`
	HeartbeatIntervalSeconds int    `json:"heartbeatIntervalSeconds"`
	LeaseTTLSeconds          int    `json:"leaseTtlSeconds"`
}

// Heartbeat renews the lease before its TTL expires.
func (c *Client) Heartbeat(ctx context.Context, leaseID string) (*HeartbeatResponse, error) {
	var out HeartbeatResponse
	req := struct {
		LeaseID string `json:"leaseId"`
	}{LeaseID: leaseID}
	if err := c.do(ctx, http.MethodPost, "/v1/locks/heartbeat", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Release drops this machine's lease. Releasing an already missing lease is an idempotent no-op.
func (c *Client) Release(ctx context.Context, leaseID string) error {
	req := struct {
		LeaseID string `json:"leaseId"`
	}{LeaseID: leaseID}
	return c.do(ctx, http.MethodPost, "/v1/locks/release", req, nil)
}

// SignItem carries one rendered manifest to the Worker for signing. NSCL is standard base64 of
// the exact latest.json bytes.
type SignItem struct {
	Bucket   string `json:"bucket"`
	Protocol string `json:"protocol"`
	NSCL     string `json:"nscl"`
}

// SignRequest asks the Worker to sign every manifest for the leased revision.
type SignRequest struct {
	LeaseID  string     `json:"leaseId"`
	Revision int64      `json:"revision"`
	Items    []SignItem `json:"items"`
}

// Signature is one signed manifest returned by the Worker.
type Signature struct {
	Bucket   string `json:"bucket"`
	Protocol string `json:"protocol"`
	Minisig  string `json:"minisig"`
}

// SignResponse is the Worker's reply to /v1/sign.
type SignResponse struct {
	LeaseID    string      `json:"leaseId"`
	Revision   int64       `json:"revision"`
	Signatures []Signature `json:"signatures"`
}

// Sign asks the Worker for detached signatures over the prepared manifests.
func (c *Client) Sign(ctx context.Context, req SignRequest) (*SignResponse, error) {
	var out SignResponse
	if err := c.do(ctx, http.MethodPost, "/v1/sign", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CompleteManifest is one signed manifest the Worker must publish to R2 as the final pointer.
type CompleteManifest struct {
	Bucket   string `json:"bucket"`
	Protocol string `json:"protocol"`
	NSCL     string `json:"nscl"`
	Minisig  string `json:"minisig"`
}

// CompleteRequest asks the Worker to publish the final revisioned pointers and commit the
// revision in D1. Immutable torrents/side objects have already been uploaded by the provider.
type CompleteRequest struct {
	LeaseID   string             `json:"leaseId"`
	Revision  int64              `json:"revision"`
	Manifests []CompleteManifest `json:"manifests"`
}

// CompleteResponse is returned by /v1/locks/complete.
type CompleteResponse struct {
	Completed         bool   `json:"completed"`
	PublishedRevision int64  `json:"publishedRevision"`
	PublishedAt       string `json:"publishedAt"`
	PublishedBy       string `json:"publishedBy"`
}

// Complete asks the Worker to publish the manifests and advance published_revision.
func (c *Client) Complete(ctx context.Context, req CompleteRequest) (*CompleteResponse, error) {
	var out CompleteResponse
	if err := c.do(ctx, http.MethodPost, "/v1/locks/complete", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// StatusMachine describes the authenticated machine.
type StatusMachine struct {
	Name        string   `json:"name"`
	GeneratedBy string   `json:"generatedBy"`
	Namespace   string   `json:"namespace"`
	Buckets     []string `json:"buckets"`
	CanForce    bool     `json:"canForce"`
}

// StatusResponse is the authenticated namespace status.
type StatusResponse struct {
	Namespace             string          `json:"namespace"`
	PublishedRevision     int64           `json:"publishedRevision"`
	HighestSignedRevision int64           `json:"highestSignedRevision"`
	LastTriggerDigest     string          `json:"lastTriggerDigest"`
	LastPublishedAt       string          `json:"lastPublishedAt"`
	LastPublishedBy       string          `json:"lastPublishedBy"`
	PublishInProgress     json.RawMessage `json:"publishInProgress"`
	Machine               StatusMachine   `json:"machine"`
}

// Status fetches the Worker's revision watermarks and machine assignment.
func (c *Client) Status(ctx context.Context) (*StatusResponse, error) {
	var out StatusResponse
	if err := c.do(ctx, http.MethodGet, "/v1/status", nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
