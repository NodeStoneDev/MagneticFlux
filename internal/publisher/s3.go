package publisher

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/config"
	"github.com/NodeStoneDev/magneticflux/internal/norm"
)

const s3UserAgent = "Mozilla/5.0 (compatible; Google-Agent; +https://developers.google.com/crawling/docs/crawlers-fetchers/google-agent)"

// S3Storage implements TargetStorage using AWS Signature Version 4 (compatible with AWS S3,
// Cloudflare R2, Aliyun OSS, Tencent COS, MinIO, Backblaze B2).
type S3Storage struct {
	name           string
	endpoint       string
	region         string
	bucket         string
	prefix         string
	accessKey      string
	secretKey      string
	forcePathStyle bool
	client         *http.Client
}

func NewS3Storage(cfg config.BucketConfig) (*S3Storage, error) {
	endpoint := strings.TrimSpace(cfg.Endpoint)
	if endpoint == "" {
		return nil, fmt.Errorf("s3 bucket %q requires endpoint", cfg.Name)
	}
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "https://" + endpoint
	}
	if strings.TrimSpace(cfg.Bucket) == "" {
		return nil, fmt.Errorf("s3 bucket %q requires bucket name", cfg.Name)
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "auto"
	}
	ak := cfg.ResolvedAccessKey()
	sk := cfg.ResolvedSecretKey()
	if ak == "" || sk == "" {
		return nil, fmt.Errorf("s3 bucket %q missing access_key or secret_key", cfg.Name)
	}

	return &S3Storage{
		name:           cfg.Name,
		endpoint:       strings.TrimRight(endpoint, "/"),
		region:         region,
		bucket:         strings.TrimSpace(cfg.Bucket),
		prefix:         strings.Trim(strings.TrimSpace(cfg.Prefix), "/"),
		accessKey:      ak,
		secretKey:      sk,
		forcePathStyle: cfg.ForcePathStyle,
		client: &http.Client{
			Timeout: 60 * time.Second,
		},
	}, nil
}

func (s *S3Storage) Name() string {
	return s.name
}

func (s *S3Storage) buildObjectURL(relPath string) (targetURL string, canonicalURI string, hostHeader string, err error) {
	u, err := url.Parse(s.endpoint)
	if err != nil {
		return "", "", "", err
	}

	objKey := strings.TrimLeft(relPath, "/")
	if s.prefix != "" {
		objKey = s.prefix + "/" + objKey
	}

	// Encode each segment of objKey per RFC 3986
	segs := strings.Split(objKey, "/")
	encodedSegs := make([]string, 0, len(segs))
	for _, seg := range segs {
		if seg != "" {
			encodedSegs = append(encodedSegs, norm.EncodeRFC3986Segment(seg))
		}
	}
	encodedKey := strings.Join(encodedSegs, "/")

	basePath := strings.TrimRight(u.Path, "/")
	if s.forcePathStyle || isIPOrLocalhost(u.Hostname()) {
		hostHeader = u.Host
		canonicalURI = path.Clean(fmt.Sprintf("%s/%s/%s", basePath, norm.EncodeRFC3986Segment(s.bucket), encodedKey))
		if !strings.HasPrefix(canonicalURI, "/") {
			canonicalURI = "/" + canonicalURI
		}
		targetURL = fmt.Sprintf("%s://%s%s", u.Scheme, hostHeader, canonicalURI)
	} else {
		hostHeader = fmt.Sprintf("%s.%s", s.bucket, u.Host)
		canonicalURI = path.Clean(fmt.Sprintf("%s/%s", basePath, encodedKey))
		if !strings.HasPrefix(canonicalURI, "/") {
			canonicalURI = "/" + canonicalURI
		}
		targetURL = fmt.Sprintf("%s://%s%s", u.Scheme, hostHeader, canonicalURI)
	}
	return targetURL, canonicalURI, hostHeader, nil
}

func isIPOrLocalhost(host string) bool {
	if host == "localhost" || host == "127.0.0.1" {
		return true
	}
	for i := 0; i < len(host); i++ {
		if (host[i] < '0' || host[i] > '9') && host[i] != '.' {
			return false
		}
	}
	return true
}

func (s *S3Storage) Exists(ctx context.Context, relPath string) (bool, error) {
	targetURL, canonicalURI, hostHeader, err := s.buildObjectURL(relPath)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, targetURL, nil)
	if err != nil {
		return false, err
	}
	req.Host = hostHeader
	s.signRequestV4(req, canonicalURI, hostHeader, nil, time.Now().UTC())

	resp, err := s.client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		return true, nil
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return false, fmt.Errorf("HEAD %s returned status %d", targetURL, resp.StatusCode)
}

// GetObject reads an object back so the provider can compare the manifest that is actually live
// in a bucket with the revision recorded in state.json. A missing object returns (nil, nil).
func (s *S3Storage) GetObject(ctx context.Context, relPath string) ([]byte, error) {
	targetURL, canonicalURI, hostHeader, err := s.buildObjectURL(relPath)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Host = hostHeader
	s.signRequestV4(req, canonicalURI, hostHeader, nil, time.Now().UTC())

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("GET %s failed with status %d: %s", targetURL, resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
	}
	// A manifest is bounded and small; refuse to buffer an unbounded body from a bucket that has
	// been replaced by something else.
	return io.ReadAll(io.LimitReader(resp.Body, 8<<20))
}

func (s *S3Storage) PutObject(ctx context.Context, relPath string, data []byte, contentType string) error {
	targetURL, canonicalURI, hostHeader, err := s.buildObjectURL(relPath)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, targetURL, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Host = hostHeader
	req.ContentLength = int64(len(data))
	req.Header.Set("Content-Length", strconv.Itoa(len(data)))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	s.signRequestV4(req, canonicalURI, hostHeader, data, time.Now().UTC())

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("PUT %s failed with status %d: %s", targetURL, resp.StatusCode, strings.TrimSpace(string(bodyBytes)))
}

func (s *S3Storage) signRequestV4(req *http.Request, canonicalURI, hostHeader string, payload []byte, now time.Time) {
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	payloadHash := sha256Hex(payload)
	req.Header.Set("User-Agent", s3UserAgent)
	req.Header.Set("Host", hostHeader)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	headersToSign := map[string]string{
		"host":                 hostHeader,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	if ct := req.Header.Get("Content-Type"); ct != "" {
		headersToSign["content-type"] = strings.TrimSpace(ct)
	}

	var signedHeaderNames []string
	for k := range headersToSign {
		signedHeaderNames = append(signedHeaderNames, k)
	}
	sort.Strings(signedHeaderNames)

	var canonicalHeaders strings.Builder
	for _, k := range signedHeaderNames {
		canonicalHeaders.WriteString(k)
		canonicalHeaders.WriteByte(':')
		canonicalHeaders.WriteString(headersToSign[k])
		canonicalHeaders.WriteByte('\n')
	}
	signedHeadersStr := strings.Join(signedHeaderNames, ";")

	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		"", // canonicalQueryString
		canonicalHeaders.String(),
		signedHeadersStr,
		payloadHash,
	}, "\n")

	credentialScope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, s.region)
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		credentialScope,
		sha256Hex([]byte(canonicalRequest)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+s.secretKey), []byte(dateStamp))
	kRegion := hmacSHA256(kDate, []byte(s.region))
	kService := hmacSHA256(kRegion, []byte("s3"))
	kSigning := hmacSHA256(kService, []byte("aws4_request"))
	signature := hex.EncodeToString(hmacSHA256(kSigning, []byte(stringToSign)))

	authHeader := fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.accessKey,
		credentialScope,
		signedHeadersStr,
		signature,
	)
	req.Header.Set("Authorization", authHeader)
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}
