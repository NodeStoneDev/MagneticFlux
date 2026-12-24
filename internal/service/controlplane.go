package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/NodeStoneDev/magneticflux/internal/controlplane"
	"github.com/NodeStoneDev/magneticflux/internal/protocol"
	"github.com/NodeStoneDev/magneticflux/internal/publisher"
	"github.com/NodeStoneDev/magneticflux/internal/signer"
)

const (
	defaultLeaseTTL       = 15 * time.Minute
	defaultHeartbeatEvery = 180 * time.Second
	heartbeatTimeout      = 15 * time.Second
)

// reconcileControlPlane checks that the configured identity matches the Worker token and that
// the Worker's revision watermarks never move backwards relative to local state. The Worker is
// the revision authority in control-plane mode, but state.json still records what this machine
// has built so a crash does not silently jump revisions.
func (s *ProviderService) reconcileControlPlane(ctx context.Context) error {
	status, err := s.control.Status(ctx)
	if err != nil {
		return fmt.Errorf("control plane status: %w", err)
	}
	if status.Namespace != s.cfg.Server.Namespace {
		return fmt.Errorf("control plane token belongs to namespace %q but config server.namespace is %q", status.Namespace, s.cfg.Server.Namespace)
	}
	if status.Machine.GeneratedBy != s.cfg.Server.WorkerID {
		return fmt.Errorf("control plane token is bound to generatedBy %q but config server.worker_id is %q; set server.worker_id to the token's generatedBy or issue a token for this machine",
			status.Machine.GeneratedBy, s.cfg.Server.WorkerID)
	}
	if status.Machine.Namespace != s.cfg.Server.Namespace {
		return fmt.Errorf("control plane token is bound to namespace %q but config server.namespace is %q", status.Machine.Namespace, s.cfg.Server.Namespace)
	}
	expectedBuckets := s.enabledBucketNames()
	if err := sameStringSet(status.Machine.Buckets, expectedBuckets); err != nil {
		return fmt.Errorf("control plane token bucket assignment does not match enabled config buckets: %w", err)
	}

	localPublished := s.store.PublishedRevision()
	if status.PublishedRevision < localPublished {
		return fmt.Errorf("control plane published revision %d is lower than local published revision %d; refusing to roll back. Restore the Worker D1 data or the matching local state.json",
			status.PublishedRevision, localPublished)
	}
	if status.PublishedRevision > localPublished {
		log.Printf("[ControlPlane] WARNING: Worker already serves revision %d but local state records published revision %d; adopting %d",
			status.PublishedRevision, localPublished, status.PublishedRevision)
		if err := s.store.AdoptPublishedRevision(status.PublishedRevision); err != nil {
			return fmt.Errorf("adopt control plane published revision %d: %w", status.PublishedRevision, err)
		}
	}
	return nil
}

func (s *ProviderService) enabledBucketNames() []string {
	names := make([]string, 0, len(s.buckets))
	for _, bp := range s.buckets {
		names = append(names, bp.Config.Name)
	}
	sort.Strings(names)
	return names
}

func sameStringSet(got, want []string) error {
	gotCopy := append([]string(nil), got...)
	wantCopy := append([]string(nil), want...)
	sort.Strings(gotCopy)
	sort.Strings(wantCopy)
	if len(gotCopy) == len(wantCopy) {
		equal := true
		for i := range gotCopy {
			if gotCopy[i] != wantCopy[i] {
				equal = false
				break
			}
		}
		if equal {
			return nil
		}
	}
	return fmt.Errorf("token has buckets %v, config enables %v", gotCopy, wantCopy)
}

func (s *ProviderService) manifestCycleNeedsRepack(cycle *manifestCycle) bool {
	for _, grp := range cycle.Groups {
		needs, _ := s.store.NeedsRepack(grp.Major, targetVersionIDs(grp), s.cfg.Packer.PieceLength, cycle.ConfigDigest)
		if needs {
			return true
		}
	}
	return false
}

func (s *ProviderService) controlPlaneTriggerDigest(cycle *manifestCycle) string {
	type versionSet struct {
		Major    string   `json:"major"`
		Versions []string `json:"versions"`
	}
	sets := make([]versionSet, 0, len(cycle.Groups))
	for _, grp := range cycle.Groups {
		versions := targetVersionIDs(grp)
		sort.Strings(versions)
		sets = append(sets, versionSet{Major: grp.Major, Versions: versions})
	}
	sort.Slice(sets, func(i, j int) bool { return sets[i].Major < sets[j].Major })
	protocols := append([]string(nil), s.cfg.Protocols.Enabled...)
	sort.Strings(protocols)

	payload := struct {
		ManifestSHA        string       `json:"manifest_sha256"`
		PackerConfigDigest string       `json:"packer_config_digest"`
		Namespace          string       `json:"namespace"`
		Protocols          []string     `json:"protocols"`
		VersionSets        []versionSet `json:"version_sets"`
	}{
		ManifestSHA:        cycle.ManifestSHA,
		PackerConfigDigest: cycle.ConfigDigest,
		Namespace:          s.cfg.Server.Namespace,
		Protocols:          protocols,
		VersionSets:        sets,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		// The payload only contains strings, slices and structs, so this cannot fail in practice.
		return "sha256:" + sha256SumHex([]byte(fmt.Sprintf("%#v", payload)))
	}
	return "sha256:" + sha256SumHex(raw)
}

// syncControlPlane implements the Worker-owned publish flow:
// fetch/filter -> acquire lease (Worker assigns revision) -> pack & upload immutable objects ->
// render manifests -> Worker signs -> Worker writes pointers and commits the revision.
func (s *ProviderService) syncControlPlane(ctx context.Context, forcePublish bool) (bool, int64, error) {
	cycle, err := s.fetchManifestCycle(ctx)
	if err != nil {
		return false, s.store.Revision(), err
	}
	if !forcePublish && s.store.Revision() > 0 && !s.store.PublishPending() && !s.manifestCycleNeedsRepack(cycle) {
		log.Printf("[ControlPlane] No new unpacked versions in whitelist (revision=%d, nothing pending). Skipping acquire/publish.", s.store.Revision())
		return false, s.store.Revision(), nil
	}

	triggerDigest := s.controlPlaneTriggerDigest(cycle)
	rawFiles := []protocol.RawFileArtifact{
		{
			NormalizedURL: cycle.NormalizedManifestURL,
			SHA256Hex:     cycle.ManifestSHA,
			Content:       cycle.ManifestBytes,
		},
	}
	return s.controlPlanePublish(ctx, forcePublish, triggerDigest, rawFiles, func(leaseCtx context.Context) ([]protocol.TorrentArtifact, error) {
		_, artifacts, err := s.packMajorGroups(leaseCtx, cycle.Groups, cycle.ConfigDigest)
		return artifacts, err
	})
}

// controlPlanePublish owns the Worker lease/publish protocol around a caller-supplied
// prepare callback. prepare builds and uploads nothing itself beyond the persistent cache
// and returns the torrent artifacts that belong into the revision's manifests.
func (s *ProviderService) controlPlanePublish(
	ctx context.Context,
	forcePublish bool,
	triggerDigest string,
	rawFiles []protocol.RawFileArtifact,
	prepare func(context.Context) ([]protocol.TorrentArtifact, error),
) (bool, int64, error) {
	acq, err := s.acquireWithRefresh(ctx, triggerDigest, forcePublish)
	if err != nil {
		if controlplane.IsCode(err, "lock_held") || controlplane.IsCode(err, "busy") {
			log.Printf("[ControlPlane] Another machine holds the build lease; waiting for next poll: %v", err)
			return false, s.store.Revision(), nil
		}
		return false, s.store.Revision(), fmt.Errorf("acquire control plane lease: %w", err)
	}

	switch acq.State {
	case "already_published":
		log.Printf("[ControlPlane] Trigger %s was already published at revision %d; skipping build", triggerDigest, acq.PublishedRevision)
		if acq.PublishedRevision < s.store.PublishedRevision() {
			return false, s.store.Revision(), fmt.Errorf("Worker reports already_published at revision %d but local published revision is %d; refusing to roll back",
				acq.PublishedRevision, s.store.PublishedRevision())
		}
		if err := s.store.AdoptPublishedRevision(acq.PublishedRevision); err != nil {
			return false, s.store.Revision(), fmt.Errorf("adopt already-published revision %d: %w", acq.PublishedRevision, err)
		}
		return false, s.store.Revision(), nil
	case "acquired":
		// Continue below.
	default:
		return false, s.store.Revision(), fmt.Errorf("unexpected control plane acquire state %q", acq.State)
	}

	if err := s.validateAcquiredLease(acq); err != nil {
		s.releaseLease(acq.LeaseID)
		return false, s.store.Revision(), err
	}
	if err := s.store.BeginControlPlaneRevision(acq.Revision); err != nil {
		s.releaseLease(acq.LeaseID)
		return false, s.store.Revision(), err
	}

	hb := startLeaseHeartbeat(ctx, s.control, acq.LeaseID, parseLeaseExpiry(acq.ExpiresAt, acq.LeaseTTLSeconds), acq.HeartbeatIntervalSeconds, acq.LeaseTTLSeconds)
	// leaseCtx is cancelled immediately if the heartbeat finds the lease lost, so downloads,
	// uploads and sign/complete calls stop instead of racing another machine.
	leaseCtx := hb.ctx

	log.Printf("[ControlPlane] Acquired revision %d (lease %s, expires %s)", acq.Revision, acq.LeaseID, acq.ExpiresAt)

	// fail records the pending revision as failed. Release the lease only when no signature or
	// pointer write could have happened yet; after that point the Worker owns recovery and
	// releasing would let the next machine skip an already-signed revision.
	fail := func(prefix string, cause error, release bool) (bool, int64, error) {
		hbErr := hb.Error()
		var err error
		if hbErr != nil {
			err = fmt.Errorf("%s: %w; lease heartbeat: %w", prefix, cause, hbErr)
		} else {
			err = fmt.Errorf("%s: %w", prefix, cause)
		}
		if recErr := s.store.RecordPublishFailure(err.Error()); recErr != nil {
			log.Printf("[ControlPlane] WARNING: failed to record publish failure: %v", recErr)
		}
		hb.stop()
		if release && hbErr == nil && acq.LeaseID != "" {
			s.releaseLease(acq.LeaseID)
		}
		return false, s.store.Revision(), err
	}

	majorArtifacts, err := prepare(leaseCtx)
	if err != nil {
		return fail(fmt.Sprintf("prepare revision %d", acq.Revision), err, true)
	}

	buildCtx := &protocol.BuildContext{
		Namespace:      s.cfg.Server.Namespace,
		Revision:       acq.Revision,
		GeneratedBy:    s.cfg.Server.WorkerID,
		GenerateDate:   time.Now().UTC(),
		RawFiles:       rawFiles,
		MajorTorrents:  majorArtifacts,
		WebSeedMirrors: s.webSeedMirrors(),
	}

	log.Printf("[ControlPlane] Uploading immutable torrents/side objects for revision %d ...", acq.Revision)
	if err := publisher.UploadImmutableObjects(leaseCtx, buildCtx, s.builders, s.buckets); err != nil {
		return fail(fmt.Sprintf("upload immutable objects for revision %d", acq.Revision), err, true)
	}

	// Generate the manifest only after the potentially long upload so its generateDate stays
	// inside the Worker's clock-skew window (the trusted signature comment is built from it).
	buildCtx.GenerateDate = time.Now().UTC()
	manifests, err := publisher.BuildManifests(buildCtx, s.builders, s.buckets, s.cfg.Packer.Trackers)
	if err != nil {
		return fail(fmt.Sprintf("build manifests for revision %d", acq.Revision), err, true)
	}

	signReq := controlplane.SignRequest{LeaseID: acq.LeaseID, Revision: acq.Revision, Items: make([]controlplane.SignItem, 0, len(manifests))}
	for _, m := range manifests {
		signReq.Items = append(signReq.Items, controlplane.SignItem{
			Bucket:   m.BucketName,
			Protocol: m.Protocol,
			NSCL:     base64.StdEncoding.EncodeToString(m.Content),
		})
	}
	signResp, err := s.signWithRetry(leaseCtx, signReq)
	if err != nil {
		return fail(fmt.Sprintf("sign revision %d", acq.Revision), err, signErrorIsSafeToRelease(err))
	}

	signatures, err := s.validateSignResponse(acq, manifests, signResp)
	if err != nil {
		return fail(fmt.Sprintf("verify control plane signatures for revision %d", acq.Revision), err, false)
	}

	completeReq := controlplane.CompleteRequest{LeaseID: acq.LeaseID, Revision: acq.Revision, Manifests: make([]controlplane.CompleteManifest, 0, len(manifests))}
	for _, m := range manifests {
		sig := signatures[m.BucketName+"\x00"+m.Protocol]
		completeReq.Manifests = append(completeReq.Manifests, controlplane.CompleteManifest{
			Bucket:   m.BucketName,
			Protocol: m.Protocol,
			NSCL:     base64.StdEncoding.EncodeToString(m.Content),
			Minisig:  base64.StdEncoding.EncodeToString(sig),
		})
	}

	log.Printf("[ControlPlane] Revision %d manifests are signed; requesting Worker pointer publication ...", acq.Revision)
	compResp, err := s.completeWithRetry(leaseCtx, completeReq)
	if err != nil {
		return fail(fmt.Sprintf("complete revision %d", acq.Revision), err, false)
	}
	if !compResp.Completed {
		return fail(fmt.Sprintf("complete revision %d", acq.Revision), errors.New("Worker did not confirm completion"), false)
	}
	if compResp.PublishedRevision < acq.Revision {
		return fail(fmt.Sprintf("complete revision %d", acq.Revision),
			fmt.Errorf("Worker reported published revision %d", compResp.PublishedRevision), false)
	}

	hb.stop()
	if err := s.store.MarkPublished(compResp.PublishedRevision); err != nil {
		return true, compResp.PublishedRevision, fmt.Errorf("record publish success: %w", err)
	}
	log.Printf("[ControlPlane] Successfully published revision %d through Worker (Minisign Public Key: %s)",
		compResp.PublishedRevision, s.PublicKeyString())

	if compResp.PublishedRevision == acq.Revision {
		s.pruneStaleTorrents(buildCtx)
	} else {
		log.Printf("[ControlPlane] Worker reported published revision %d after our revision %d; skipping local torrent prune to avoid deleting objects referenced by a newer manifest",
			compResp.PublishedRevision, acq.Revision)
	}
	return true, compResp.PublishedRevision, nil
}

func (s *ProviderService) validateAcquiredLease(acq *controlplane.AcquireResponse) error {
	if acq.LeaseID == "" {
		return errors.New("control plane acquire response has no leaseId")
	}
	if acq.Revision <= 0 {
		return fmt.Errorf("control plane acquire response has invalid revision %d", acq.Revision)
	}
	if acq.Namespace != s.cfg.Server.Namespace {
		return fmt.Errorf("control plane assigned namespace %q but config namespace is %q", acq.Namespace, s.cfg.Server.Namespace)
	}
	if acq.GeneratedBy != s.cfg.Server.WorkerID {
		return fmt.Errorf("control plane assigned generatedBy %q but config server.worker_id is %q", acq.GeneratedBy, s.cfg.Server.WorkerID)
	}
	if acq.Revision <= s.store.PublishedRevision() {
		return fmt.Errorf("control plane assigned revision %d at or below published revision %d; refusing to publish", acq.Revision, s.store.PublishedRevision())
	}
	return nil
}

func (s *ProviderService) acquireWithRefresh(ctx context.Context, triggerDigest string, force bool) (*controlplane.AcquireResponse, error) {
	for attempt := 0; attempt < 3; attempt++ {
		resp, err := s.control.Acquire(ctx, controlplane.AcquireRequest{
			Namespace:     s.cfg.Server.Namespace,
			TriggerDigest: triggerDigest,
			BaseRevision:  s.store.PublishedRevision(),
			Force:         force,
		})
		if err == nil {
			return resp, nil
		}
		if !controlplane.IsCode(err, "stale_revision") {
			return nil, err
		}
		var apiErr *controlplane.APIError
		if !errors.As(err, &apiErr) || len(apiErr.Details) == 0 {
			return nil, err
		}
		var details struct {
			PublishedRevision int64 `json:"publishedRevision"`
		}
		if unmarshalErr := json.Unmarshal(apiErr.Details, &details); unmarshalErr != nil {
			return nil, err
		}
		localPublished := s.store.PublishedRevision()
		if details.PublishedRevision < localPublished {
			return nil, fmt.Errorf("Worker reports published revision %d, lower than local published revision %d; refusing to roll back",
				details.PublishedRevision, localPublished)
		}
		if details.PublishedRevision == localPublished {
			return nil, err
		}
		log.Printf("[ControlPlane] Worker advanced published revision to %d while local state was at %d; adopting and retrying acquire",
			details.PublishedRevision, localPublished)
		if adoptErr := s.store.AdoptPublishedRevision(details.PublishedRevision); adoptErr != nil {
			return nil, fmt.Errorf("adopt Worker published revision %d: %w", details.PublishedRevision, adoptErr)
		}
	}
	return nil, errors.New("acquire failed after repeated stale_revision responses")
}

func (s *ProviderService) signWithRetry(ctx context.Context, req controlplane.SignRequest) (*controlplane.SignResponse, error) {
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt > 0 {
			if err := sleepContext(ctx, 2*time.Second); err != nil {
				return nil, err
			}
		}
		resp, err := s.control.Sign(ctx, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retryableWorkerCall(err) || ctx.Err() != nil {
			break
		}
		log.Printf("[ControlPlane] WARNING: sign request failed transiently (attempt %d/2): %v", attempt+1, err)
	}
	return nil, lastErr
}

func (s *ProviderService) completeWithRetry(ctx context.Context, req controlplane.CompleteRequest) (*controlplane.CompleteResponse, error) {
	backoffs := []time.Duration{2 * time.Second, 5 * time.Second}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			if err := sleepContext(ctx, backoffs[attempt-1]); err != nil {
				return nil, err
			}
		}
		resp, err := s.control.Complete(ctx, req)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retryableWorkerCall(err) || ctx.Err() != nil {
			break
		}
		log.Printf("[ControlPlane] WARNING: complete request failed transiently (attempt %d/3): %v", attempt+1, err)
	}
	return nil, lastErr
}

func retryableWorkerCall(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var apiErr *controlplane.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode < 500 {
			return false
		}
		switch apiErr.Code {
		case "r2_write_failed", "publish_commit_failed", "publish_in_progress",
			"signing_unavailable", "signing_self_check_failed", "lease_lost", "revision_mismatch":
			// Retrying these cannot help: the Worker has retained a publication claim or
			// deterministically rejected the request. Surface the operator-actionable error.
			return false
		}
		return true
	}
	// Transport errors (connection reset, timeout, DNS) are safe to retry because signing is
	// deterministic/idempotent and complete is designed to be idempotent for the same lease.
	return true
}

func signErrorIsSafeToRelease(err error) bool {
	var apiErr *controlplane.APIError
	if !errors.As(err, &apiErr) {
		// Network/transport ambiguity: the Worker may have signed before the response was lost.
		return false
	}
	if controlplane.IsCode(err, "lease_lost") || controlplane.IsCode(err, "revision_mismatch") {
		return false
	}
	// These conflict codes mean signing did not happen, but the Worker still considers the
	// lease/claim active (or another path owns publication). Releasing here would either be
	// rejected by the Worker or would race the publication claim; keep the pending revision
	// and let a later cycle/operator resolve it.
	for _, code := range []string{"publish_in_progress", "publish_claim_lost", "publish_commit_failed", "r2_write_failed", "busy"} {
		if controlplane.IsCode(err, code) {
			return false
		}
	}
	if apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 {
		// Validation/auth failures happen before signing. Releasing avoids blocking others.
		return true
	}
	if apiErr.StatusCode >= 500 {
		// Only release when the Worker explicitly says signing did not happen. Unknown 5xx
		// responses may have committed signatures, so keep the lease/pending revision for retry.
		return controlplane.IsCode(err, "signing_unavailable") ||
			controlplane.IsCode(err, "signing_self_check_failed") ||
			controlplane.IsCode(err, "validation_failed")
	}
	return false
}

func (s *ProviderService) validateSignResponse(acq *controlplane.AcquireResponse, manifests []publisher.ManifestArtifact, resp *controlplane.SignResponse) (map[string][]byte, error) {
	if resp == nil {
		return nil, errors.New("empty sign response")
	}
	if resp.LeaseID != acq.LeaseID {
		return nil, fmt.Errorf("sign response leaseId %q does not match %q", resp.LeaseID, acq.LeaseID)
	}
	if resp.Revision != acq.Revision {
		return nil, fmt.Errorf("sign response revision %d does not match %d", resp.Revision, acq.Revision)
	}

	expected := make(map[string]publisher.ManifestArtifact, len(manifests))
	for _, m := range manifests {
		expected[m.BucketName+"\x00"+m.Protocol] = m
	}
	if len(resp.Signatures) != len(manifests) {
		return nil, fmt.Errorf("Worker returned %d signature(s) for %d manifest(s)", len(resp.Signatures), len(manifests))
	}

	out := make(map[string][]byte, len(manifests))
	for _, sig := range resp.Signatures {
		key := sig.Bucket + "\x00" + sig.Protocol
		m, ok := expected[key]
		if !ok {
			return nil, fmt.Errorf("Worker returned signature for unexpected bucket/protocol %q/%q", sig.Bucket, sig.Protocol)
		}
		if _, duplicate := out[key]; duplicate {
			return nil, fmt.Errorf("Worker returned duplicate signature for %q/%q", sig.Bucket, sig.Protocol)
		}
		// The Worker returns the complete 4-line .minisig file content as a string
		// (matching its documented sign response), not a base64-encoded blob.
		if strings.TrimSpace(sig.Minisig) == "" {
			return nil, fmt.Errorf("empty minisig for %q/%q", sig.Bucket, sig.Protocol)
		}
		raw := []byte(sig.Minisig)
		if err := verifyManifestSignature(s.publicKey, m, raw); err != nil {
			return nil, fmt.Errorf("verify signature for %q/%q: %w", sig.Bucket, sig.Protocol, err)
		}
		out[key] = raw
	}
	if len(out) != len(manifests) {
		return nil, errors.New("Worker signature response does not cover every manifest")
	}
	return out, nil
}

func verifyManifestSignature(publicKey string, m publisher.ManifestArtifact, raw []byte) error {
	normalized := strings.ReplaceAll(strings.TrimSpace(string(raw)), "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	if len(lines) != 4 {
		return fmt.Errorf("signature must contain exactly 4 lines, got %d", len(lines))
	}
	wantUntrusted := "untrusted comment: " + m.UntrustedComment
	if lines[0] != wantUntrusted {
		return fmt.Errorf("untrusted comment %q does not match expected %q", lines[0], wantUntrusted)
	}
	sigLine, err := base64.StdEncoding.DecodeString(lines[1])
	if err != nil {
		return fmt.Errorf("decode signature line: %w", err)
	}
	if len(sigLine) != 74 || string(sigLine[:2]) != "ED" {
		return errors.New("signature algorithm is not ED (prehashed)")
	}
	trusted, err := signer.Verify(publicKey, m.Content, raw)
	if err != nil {
		return err
	}
	if trusted != m.TrustedComment {
		// v0.12 only makes the namespace mandatory in the trusted comment; the rest of the
		// recommended form may be extended by a Worker without invalidating the signature.
		// Still require the exact namespace token so a manifest cannot be replayed across
		// namespaces.
		if m.Protocol != "v012" {
			return fmt.Errorf("trusted comment %q does not match expected %q", trusted, m.TrustedComment)
		}
		namespace := trustedCommentNamespace(m.TrustedComment)
		if namespace == "" || !hasTrustedCommentField(trusted, "namespace", namespace) {
			return fmt.Errorf("trusted comment %q does not carry the required namespace %q (expected %q)", trusted, namespace, m.TrustedComment)
		}
	}
	return nil
}

// trustedCommentNamespace extracts the namespace field from a trusted comment generated by
// trustedCommentFor.
func trustedCommentNamespace(comment string) string {
	for _, field := range strings.Fields(comment) {
		if strings.HasPrefix(field, "namespace:") {
			return strings.TrimPrefix(field, "namespace:")
		}
	}
	return ""
}

// hasTrustedCommentField reports whether comment contains key:value as one whitespace-delimited
// field. Values containing spaces are not used by the trusted comment format.
func hasTrustedCommentField(comment, key, value string) bool {
	want := key + ":" + value
	for _, field := range strings.Fields(comment) {
		if field == want {
			return true
		}
	}
	return false
}

func (s *ProviderService) releaseLease(leaseID string) {
	if leaseID == "" || s.control == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.control.Release(ctx, leaseID); err != nil {
		if controlplane.IsCode(err, "lease_lost") || controlplane.IsCode(err, "not_found") {
			return
		}
		log.Printf("[ControlPlane] WARNING: release lease %s: %v", leaseID, err)
	}
}

func parseLeaseExpiry(raw string, ttlSeconds int) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); err == nil {
		return t
	}
	ttl := time.Duration(ttlSeconds) * time.Second
	if ttl <= 0 {
		ttl = defaultLeaseTTL
	}
	return time.Now().Add(ttl)
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

type leaseHeartbeat struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	err      error
	stopOnce sync.Once
}

func (h *leaseHeartbeat) Error() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

func (h *leaseHeartbeat) setError(err error) {
	h.mu.Lock()
	if h.err == nil {
		h.err = err
	}
	h.mu.Unlock()
}

func (h *leaseHeartbeat) stop() {
	h.stopOnce.Do(func() {
		h.cancel()
		<-h.done
	})
}

func startLeaseHeartbeat(parent context.Context, client *controlplane.Client, leaseID string, expires time.Time, intervalSeconds, ttlSeconds int) *leaseHeartbeat {
	ctx, cancel := context.WithCancel(parent)
	h := &leaseHeartbeat{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	interval := time.Duration(intervalSeconds) * time.Second
	ttl := time.Duration(ttlSeconds) * time.Second
	if ttl <= 0 {
		ttl = defaultLeaseTTL
	}
	if interval <= 0 {
		interval = defaultHeartbeatEvery
	}
	if max := ttl / 2; max > 0 && interval > max {
		interval = max
	}
	if interval < time.Second {
		interval = time.Second
	}
	go h.run(client, leaseID, expires, interval, ttl)
	return h
}

func (h *leaseHeartbeat) run(client *controlplane.Client, leaseID string, expires time.Time, interval, ttl time.Duration) {
	defer close(h.done)
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-h.ctx.Done():
			return
		case <-timer.C:
		}
		reqCtx, cancel := context.WithTimeout(h.ctx, heartbeatTimeout)
		resp, err := client.Heartbeat(reqCtx, leaseID)
		cancel()
		if err == nil {
			if resp.ExpiresAt != "" {
				if t, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(resp.ExpiresAt)); parseErr == nil {
					expires = t
				}
			}
			if resp.LeaseTTLSeconds > 0 {
				ttl = time.Duration(resp.LeaseTTLSeconds) * time.Second
			}
			if resp.HeartbeatIntervalSeconds > 0 {
				interval = time.Duration(resp.HeartbeatIntervalSeconds) * time.Second
			}
			if ttl > 0 {
				if max := ttl / 2; interval > max && max > 0 {
					interval = max
				}
			}
			if interval < time.Second {
				interval = time.Second
			}
			timer.Reset(interval)
			continue
		}
		if h.ctx.Err() != nil {
			return
		}
		if heartbeatIsFatal(err) {
			h.setError(fmt.Errorf("lease %s lost: %w", leaseID, err))
			h.cancel()
			return
		}
		log.Printf("[ControlPlane] WARNING: lease heartbeat failed (will retry): %v", err)
		if !time.Now().Before(expires.Add(-5 * time.Second)) {
			h.setError(fmt.Errorf("lease %s heartbeat failed and lease expired at %s: %w", leaseID, expires.Format(time.RFC3339), err))
			h.cancel()
			return
		}
		delay := heartbeatTimeout
		if interval < delay {
			delay = interval
		}
		if delay < time.Second {
			delay = time.Second
		}
		timer.Reset(delay)
	}
}

func heartbeatIsFatal(err error) bool {
	if controlplane.IsCode(err, "lease_lost") || controlplane.IsCode(err, "revision_mismatch") {
		return true
	}
	var apiErr *controlplane.APIError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == 401 || apiErr.StatusCode == 403)
}
