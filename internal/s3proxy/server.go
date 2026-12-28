// Copyright (C) 2026 Damian van der Merwe
// SPDX-License-Identifier: AGPL-3.0-or-later

package s3proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/go-logr/logr"

	"github.com/stowage-dev/stowage/internal/audit"
	"github.com/stowage-dev/stowage/internal/sigv4verifier"
)

// QuotaEnforcer is the subset of the quotas service the proxy needs. Kept
// as a small interface so the package doesn't import the whole quotas
// package and so tests can plug in trivial mocks.
type QuotaEnforcer interface {
	CheckUpload(ctx context.Context, backendID, bucket string, addBytes int64) error
	Recorded(backendID, bucket string, addBytes int64)
}

// uploadOps is the set of classified S3 operations that consume bucket
// quota. CompleteMultipartUpload is intentionally omitted — its part
// uploads have already been quota-checked individually, and the final
// assembly carries no Content-Length we can pre-evaluate. PostObject
// runs through servePostObject which records quota inline, so it isn't
// included here either; the entry would never fire from the main
// dispatch path.
var uploadOps = map[string]struct{}{
	"PutObject":  {},
	"UploadPart": {},
}

func isUploadOp(op string) bool { _, ok := uploadOps[op]; return ok }

// Config governs server behavior. All fields are required unless noted.
type Config struct {
	// Source is the merged credential lookup. The proxy queries it for
	// every signed request (Lookup) and every unauthenticated request
	// (LookupAnon).
	Source    Source
	Backends  *BackendResolver
	Limiter   *Limiter
	IPLimiter *IPLimiter
	// Concurrency caps in-flight requests globally and per access key
	// (anonymous requests are keyed by client IP). nil means unlimited.
	Concurrency   *ConcurrencyLimiter
	Metrics       *Metrics
	Log           logr.Logger
	HostSuffixes  []string
	RequestIDFn   func() string
	BucketCreated time.Time

	// PublicHostname, when non-empty, replaces the inbound r.Host in
	// the Location header emitted by a successful POST Object upload
	// (success_action_status=201 / success_action_redirect). For
	// virtual-hosted requests the bucket subdomain is prepended; for
	// path-style the host is substituted directly. Scheme is unchanged
	// (still derived from r.TLS / X-Forwarded-Proto).
	PublicHostname string

	// AnonymousEnabled is the cluster-wide kill switch. When false, the
	// proxy never enters the anonymous path even if a binding exists.
	AnonymousEnabled bool

	// TrustedProxies, when non-nil, is the set of CIDRs whose
	// X-Forwarded-For values the proxy honors for client-IP extraction.
	// nil means trust X-Forwarded-For unconditionally.
	TrustedProxies []*net.IPNet

	// Audit, when non-nil, receives one event per request after the
	// upstream response has been streamed back. UserID is always empty —
	// proxy events never tie back to a session. The credential's
	// access_key (and, for K8s-sourced credentials, the claim namespace /
	// name) are written to Detail for attribution.
	Audit audit.Recorder

	// Quotas, when non-nil, is consulted before forwarding upload
	// operations and updated on success. PUT/UploadPart respect the
	// pre-check; CompleteMultipartUpload is not pre-checked because the
	// individual parts already were.
	Quotas QuotaEnforcer

	// SuccessReadAuditRate is the fraction of read-shaped (GET / HEAD)
	// requests with a successful response that are written to the audit
	// log. 0.0 skips every successful read; 1.0 records every event.
	// Writes, deletes, and any non-2xx response are always recorded
	// regardless. Out-of-range values are clamped to [0.0, 1.0].
	//
	// Default 0.0: per-request access trail for reads is rarely useful
	// for forensics versus the audit-pipeline CPU it costs at scale.
	SuccessReadAuditRate float64

	// AdminCredsOverride, if non-nil, bypasses the BackendResolver's admin
	// credential lookup. Used by tests so the proxy handler can run against
	// a real object-store backend without standing up stowage's full
	// backend registry.
	AdminCredsOverride func(context.Context, BackendSpec) (aws.Credentials, error)

	// CORSSource, when non-nil, lets the proxy answer browser CORS
	// preflights from per-bucket rules. The proxy resolves the inbound
	// bucket from the URL/Host, looks up its rules via LookupCORS, and
	// short-circuits the preflight before auth runs. Required for
	// browser-form POST Object uploads from a different origin. Leave
	// nil to fall through OPTIONS to the regular S3 dispatcher.
	CORSSource CORSSource
}

// Server implements http.Handler.
type Server struct {
	cfg       Config
	verifier  *sigv4verifier.Verifier
	transport http.RoundTripper

	admCredsForOverride func(context.Context, BackendSpec) (aws.Credentials, error)
}

// NewServer constructs a proxy server.
func NewServer(cfg Config) *Server {
	if cfg.RequestIDFn == nil {
		cfg.RequestIDFn = defaultRequestID
	}
	s := &Server{
		cfg: cfg,
		verifier: &sigv4verifier.Verifier{
			Resolver: sigv4verifier.ResolverFunc(func(akid string) (string, bool) {
				vc, ok := cfg.Source.Lookup(akid)
				if !ok {
					return "", false
				}
				return vc.SecretAccessKey, true
			}),
		},
		// Bespoke transport for the upstream pool. Go's DefaultTransport
		// caps idle conns per host at 2, which forces a fresh TCP dial on
		// almost every request once concurrency exceeds the cap; profiling
		// under bench load showed ~50% of CPU spent in syscall.connect().
		// Sizing the idle pool to the expected per-key concurrency avoids
		// that and lets keepalive carry steady-state load.
		transport: &http.Transport{
			MaxIdleConns:        512,
			MaxIdleConnsPerHost: 256,
			MaxConnsPerHost:     256,
			// Kept below the idle timeout of common backends/LBs (ELB 60s,
			// nginx 75s) so the pool ages out connections before the peer
			// does — a peer-closed keep-alive handed to a write is a 502.
			IdleConnTimeout:   30 * time.Second,
			ForceAttemptHTTP2: true,
		},
	}
	if cfg.AdminCredsOverride != nil {
		s.admCredsForOverride = cfg.AdminCredsOverride
	}
	return s
}

// InvalidateSigningKeys drops the verifier's cached SigV4 signing keys.
// Wired into SQLiteSource.SetOnReload by the surrounding server package
// so a deleted/disabled/expired credential's derived key cannot serve a
// subsequent forged request even within the same UTC day.
func (s *Server) InvalidateSigningKeys() {
	s.verifier.InvalidateSigningKeys()
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	reqID := s.cfg.RequestIDFn()
	w.Header().Set("x-amz-request-id", reqID)

	s.cfg.Metrics.Inflight.Inc()
	defer s.cfg.Metrics.Inflight.Dec()
	s.cfg.Metrics.CacheSize.Set(float64(s.cfg.Source.Size()))

	// CORS preflight: answer and short-circuit before any auth or
	// dispatch logic runs. Rules are looked up per-bucket via
	// CORSSource; an unknown bucket or one with no rules falls through
	// to the regular path (which will 4xx the OPTIONS, same as before).
	corsRoute := ClassifyRoute(r, s.cfg.HostSuffixes)
	var corsRules []BucketCORSRule
	if s.cfg.CORSSource != nil && corsRoute.Bucket != "" {
		if rules, ok := s.cfg.CORSSource.LookupCORS(corsRoute.Bucket); ok {
			corsRules = rules
		}
	}
	if handlePreflight(corsRules, w, r) {
		s.cfg.Metrics.Requests.WithLabelValues(r.Method, "CORSPreflight", strconv.Itoa(http.StatusNoContent), "ok", "cors").Inc()
		return
	}
	// Echo Origin on every actual response so cross-origin clients can
	// read it. Safe to call unconditionally — no-op when no rule matches.
	decorateCORS(corsRules, w, r)
	if len(corsRules) > 0 {
		// This bucket's CORS answer is ours: drop whatever the backend
		// says about CORS when its response is copied back.
		r = r.WithContext(withProxyCORS(r.Context()))
	}

	out := s.serve(w, r, reqID)
	elapsed := time.Since(start).Seconds()
	s.cfg.Metrics.Requests.WithLabelValues(r.Method, out.operation, strconv.Itoa(out.status), out.result, out.authMode).Inc()
	s.cfg.Metrics.Duration.WithLabelValues(out.operation).Observe(elapsed)

	// Successful responses are intentionally not logged — routine 2xx/3xx
	// traffic is captured in metrics and (sampled) audit; only errors get
	// a per-request line.
	if out.status >= 400 {
		s.cfg.Log.Info("request",
			"method", r.Method,
			"host", r.Host,
			"path", RedactPath(r.URL),
			"status", out.status,
			"operation", out.operation,
			"result", out.result,
			"auth_mode", out.authMode,
			"latency_ms", time.Since(start).Milliseconds(),
			"request_id", reqID,
		)
	}

	if s.cfg.Audit != nil && s.shouldRecordAudit(r, out) {
		s.recordAudit(r, reqID, out)
	}
}

// shouldRecordAudit decides whether an event reaches the audit pipeline.
// Events that fail (any non-ok result) and writes (non-GET/HEAD methods)
// are always recorded — those are the security-relevant rows. Successful
// reads are sampled at SuccessReadAuditRate.
func (s *Server) shouldRecordAudit(r *http.Request, out servedRequest) bool {
	if out.result != "ok" {
		return true
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		// fall through to the sampling roll
	default:
		return true
	}
	rate := s.cfg.SuccessReadAuditRate
	switch {
	case rate <= 0:
		return false
	case rate >= 1:
		return true
	default:
		return rand.Float64() < rate
	}
}

// servedRequest carries the per-request labels the proxy needs after the
// HTTP response is committed (metrics, logs, audit). Returned by serve()
// so ServeHTTP can do post-response bookkeeping without a long return
// tuple.
type servedRequest struct {
	operation string
	status    int
	result    string
	authMode  string

	// Audit context, populated when a credential or anonymous binding
	// resolved successfully. Fields stay empty when the request failed
	// before identification (auth failure, malformed request).
	akid      string
	backend   string
	bucket    string
	key       string
	source    string // "sqlite" | "kubernetes" | "anonymous"
	claimNS   string
	claimName string
}

func (s *Server) recordAudit(r *http.Request, reqID string, out servedRequest) {
	status := "ok"
	switch {
	case out.status >= 500:
		status = "error"
	case out.status >= 400:
		status = "denied"
	}
	detail := map[string]any{
		"auth_mode": out.authMode,
		"result":    out.result,
	}
	if out.akid != "" {
		detail["access_key"] = out.akid
	}
	if out.source != "" {
		detail["source"] = out.source
	}
	if out.claimNS != "" {
		detail["claim_ns"] = out.claimNS
		detail["claim_name"] = out.claimName
	}
	_ = s.cfg.Audit.Record(r.Context(), audit.Event{
		Timestamp: time.Now().UTC(),
		Action:    "s3.proxy." + strings.ToLower(out.operation),
		Backend:   out.backend,
		Bucket:    out.bucket,
		Key:       out.key,
		RequestID: reqID,
		IP:        ClientIP(r, s.cfg.TrustedProxies),
		UserAgent: r.UserAgent(),
		Status:    status,
		Detail:    detail,
	})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, reqID string) servedRequest {
	out := servedRequest{operation: "Unknown", authMode: "signed"}

	// PostObject: browser-form upload. Auth lives in the body (signed
	// policy doc), not in any header or query param, so the request looks
	// "unauthenticated" to both the SigV4 path and the anonymous fast-path.
	// Branch off here so neither misroutes it.
	if r.Method == http.MethodPost && isPostObjectRequest(r) {
		route := ClassifyRoute(r, s.cfg.HostSuffixes)
		if route.Bucket != "" && route.Key == "" {
			return s.servePostObject(w, r, route, reqID)
		}
	}

	// Anonymous fast-path: only consulted when (a) the request carries no
	// SigV4 credentials at all, and (b) the cluster opt-in is on. Malformed
	// Authorization headers stay on the signed path so SignatureDoesNotMatch
	// surfaces normally.
	if s.cfg.AnonymousEnabled && IsRequestUnauthenticated(r) {
		anon := s.serveAnonymous(w, r, reqID)
		anon.authMode = "anonymous"
		return anon
	}

	if r.URL.Query().Get("X-Amz-Signature") != "" {
		out.authMode = "presigned"
	}

	res, err := s.verifier.Verify(r)
	if err != nil {
		out.status, out.result = s.writeAuthFailure(w, err, reqID)
		return out
	}

	// For aws-chunked inbound bodies, swap r.Body for a decoding reader.
	// Outbound goes as UNSIGNED-PAYLOAD with Content-Length taken from
	// X-Amz-Decoded-Content-Length. The signed variant additionally
	// verifies per-chunk signatures; the unsigned-trailer variant (the
	// default for SDKs with flexible checksums) is decode-only.
	//
	// Presigned requests always verify against UNSIGNED-PAYLOAD, so the
	// payload-hash sentinel can't reveal chunked framing — Content-Encoding
	// is the only signal. Without this branch the framing would be forwarded
	// verbatim and stored as object bytes.
	presignedChunked := res.Presigned && HasAwsChunkedEncoding(r.Header)
	if res.PayloadHash == sigv4verifier.StreamingPayload || res.PayloadHash == sigv4verifier.StreamingUnsignedTrailer || presignedChunked {
		decoded, err := strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64)
		if err != nil {
			writeS3Error(w, http.StatusBadRequest, "InvalidRequest", "missing or bad X-Amz-Decoded-Content-Length", r.URL.Path, reqID)
			out.status, out.result = http.StatusBadRequest, "bad-chunked-header"
			return out
		}
		if res.PayloadHash == sigv4verifier.StreamingPayload {
			r.Body = io.NopCloser(sigv4verifier.NewChunkedReader(r.Body, res.SigningKey, res.SeedSignature, res.Region, res.Service, res.Date))
		} else {
			r.Body = io.NopCloser(sigv4verifier.NewUnsignedChunkedReader(r.Body))
		}
		r.ContentLength = decoded
		// The outbound body is the decoded payload: the forwarded
		// Content-Length must be the decoded length, and the aws-chunked
		// wrapper must come off Content-Encoding or the backend stores it
		// as the object's encoding.
		r.Header.Set("Content-Length", strconv.FormatInt(decoded, 10))
		StripAwsChunkedEncoding(r.Header)
	}

	vc, ok := s.cfg.Source.Lookup(res.AccessKeyID)
	if !ok {
		s.cfg.Metrics.AuthFailures.WithLabelValues("unknown-akid").Inc()
		writeS3Error(w, http.StatusForbidden, "InvalidAccessKeyId", "access key not recognized", r.URL.Path, reqID)
		out.akid = res.AccessKeyID
		out.status, out.result = http.StatusForbidden, "unknown-akid"
		return out
	}
	out.akid = vc.AccessKeyID
	out.backend = vc.BackendName
	out.source = vc.Source
	out.claimNS = vc.ClaimNamespace
	out.claimName = vc.ClaimName

	if !s.cfg.Limiter.Allow(vc.AccessKeyID) {
		writeS3Error(w, http.StatusServiceUnavailable, "SlowDown", "rate limit exceeded", r.URL.Path, reqID)
		out.status, out.result = http.StatusServiceUnavailable, "rate-limited"
		return out
	}

	release := s.acquireSlot(w, r, vc.AccessKeyID, reqID)
	if release == nil {
		out.status, out.result = http.StatusServiceUnavailable, "concurrency-limited"
		return out
	}
	defer release()

	route := ClassifyRoute(r, s.cfg.HostSuffixes)
	out.operation = classifyOperation(r, route)
	out.bucket = route.Bucket
	out.key = route.Key

	if route.Bucket == "" {
		// Service-level: ListBuckets synthesized per-tenant. Legacy 1:1
		// credentials carry a single-element BucketScopes; N:1 grants carry N.
		names := make([]string, 0, len(vc.BucketScopes))
		for _, sc := range vc.BucketScopes {
			names = append(names, sc.BucketName)
		}
		WriteSynthesizedListBuckets(w, names, s.cfg.BucketCreated)
		out.operation, out.status, out.result = "ListBuckets", http.StatusOK, "ok"
		return out
	}

	if !EnforceScope(vc.BucketScopes, route.Bucket) {
		s.cfg.Metrics.ScopeViolations.Inc()
		writeS3Error(w, http.StatusForbidden, "AccessDenied", "credential is not scoped to this bucket", r.URL.Path, reqID)
		out.status, out.result = http.StatusForbidden, "scope-violation"
		return out
	}

	// Pre-write quota check for upload ops with a known Content-Length.
	// Streaming uploads (StreamingPayload) get the decoded length above.
	if s.cfg.Quotas != nil && isUploadOp(out.operation) && r.ContentLength > 0 {
		if err := s.cfg.Quotas.CheckUpload(r.Context(), vc.BackendName, route.Bucket, r.ContentLength); err != nil {
			writeS3Error(w, http.StatusInsufficientStorage, "EntityTooLarge", err.Error(), r.URL.Path, reqID)
			out.status, out.result = http.StatusInsufficientStorage, "quota-exceeded"
			return out
		}
	}

	backendURL, spec, err := s.cfg.Backends.Backend(r.Context(), vc.BackendName)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), r.URL.Path, reqID)
		out.status, out.result = http.StatusBadGateway, "backend-unavailable"
		return out
	}

	outReq, err := s.buildOutbound(r, route, route.Bucket, backendURL, spec)
	if err != nil {
		writeS3Error(w, http.StatusBadRequest, "InvalidRequest", err.Error(), r.URL.Path, reqID)
		out.status, out.result = http.StatusBadRequest, "bad-request"
		return out
	}

	if err := s.signOutbound(r.Context(), outReq, vc.BackendName, spec); err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", fmt.Sprintf("sign outbound: %v", err), r.URL.Path, reqID)
		out.status, out.result = http.StatusBadGateway, "sign-error"
		return out
	}

	upStart := time.Now()
	resp, err := s.doUpstream(outReq)
	s.cfg.Metrics.Upstream.WithLabelValues(out.operation).Observe(time.Since(upStart).Seconds())
	if err != nil {
		if r.Context().Err() != nil {
			// The client went away; there is nothing to write and nothing
			// wrong with the backend.
			out.status, out.result = statusClientClosedRequest, "client-cancelled"
			return out
		}
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), r.URL.Path, reqID)
		out.status, out.result = http.StatusBadGateway, "upstream-error"
		return out
	}
	defer resp.Body.Close()

	// The upstream's CompleteMultipartUploadResult carries its own endpoint
	// in <Location>; swap in the proxy-facing object URL before streaming.
	if out.operation == "CompleteMultipartUpload" && resp.StatusCode == http.StatusOK {
		rewriteCompleteMultipartLocation(resp, r, route, s.cfg.PublicHostname)
	}

	s.streamResponse(w, resp, outReq, out.operation, reqID)

	// Post-write usage update on a successful upload. Recorded is in-memory
	// only so calling it here doesn't add a hot-path round-trip.
	if s.cfg.Quotas != nil && isUploadOp(out.operation) && r.ContentLength > 0 && resp.StatusCode < 400 {
		s.cfg.Quotas.Recorded(vc.BackendName, route.Bucket, r.ContentLength)
	}

	out.status, out.result = resp.StatusCode, "ok"
	return out
}

// streamResponse copies an upstream response back to the client, stripping
// hop-by-hop headers and capturing 5xx body snippets for logs. Shared by the
// signed and anonymous paths.
func (s *Server) streamResponse(w http.ResponseWriter, resp *http.Response, outReq *http.Request, op, reqID string) {
	ownsCORS := hasProxyCORS(outReq.Context())
	for k, vs := range resp.Header {
		lk := strings.ToLower(k)
		if _, strip := stripInbound[lk]; strip {
			continue
		}
		if lk == "server" {
			continue
		}
		if ownsCORS && isUpstreamCORSHeader(lk, vs) {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)

	var (
		n       int64
		copyErr error
	)
	if resp.StatusCode >= 500 {
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 4096))
		s.cfg.Log.Info("backend 5xx",
			"method", outReq.Method,
			"url", outReq.URL.String(),
			"status", resp.StatusCode,
			"body", string(body),
			"request_id", reqID,
		)
		var written int
		written, copyErr = w.Write(body)
		n = int64(written)
		if readErr == nil {
			extra, err := io.Copy(w, resp.Body)
			n += extra
			if err != nil {
				copyErr = err
			}
		}
	} else {
		n, copyErr = io.Copy(w, resp.Body)
	}
	s.cfg.Metrics.BytesOut.WithLabelValues(op).Add(float64(n))
	if copyErr != nil {
		s.cfg.Log.Info("stream response copy error", "err", copyErr.Error(), "request_id", reqID)
	}
}

// serveAnonymous handles requests that arrive without any SigV4 credentials.
// The cluster-level enable check has already been performed by the caller.
func (s *Server) serveAnonymous(w http.ResponseWriter, r *http.Request, reqID string) servedRequest {
	out := servedRequest{operation: "Unknown", source: "anonymous"}

	route := ClassifyRoute(r, s.cfg.HostSuffixes)
	out.operation = classifyOperation(r, route)
	out.bucket = route.Bucket
	out.key = route.Key

	if route.Bucket == "" {
		s.cfg.Metrics.AuthFailures.WithLabelValues("missing-auth").Inc()
		writeS3Error(w, http.StatusForbidden, "MissingAuthenticationToken", "anonymous service-level requests are not allowed", r.URL.Path, reqID)
		out.status, out.result = http.StatusForbidden, "missing-auth"
		return out
	}

	binding, ok := s.cfg.Source.LookupAnon(route.Bucket)
	if !ok {
		s.cfg.Metrics.AnonymousRejects.WithLabelValues("unconfigured-bucket").Inc()
		s.cfg.Metrics.AuthFailures.WithLabelValues("missing-auth").Inc()
		writeS3Error(w, http.StatusForbidden, "MissingAuthenticationToken", "request requires authentication", r.URL.Path, reqID)
		out.status, out.result = http.StatusForbidden, "missing-auth"
		return out
	}
	out.backend = binding.BackendName

	if !AnonymousOpAllowed(binding.Mode, out.operation, r.URL.Query()) {
		reason := "op-not-allowed"
		for _, k := range anonymousBlockedSubresources {
			if r.URL.Query().Has(k) {
				reason = "subresource-not-allowed"
				break
			}
		}
		s.cfg.Metrics.AnonymousRejects.WithLabelValues(reason).Inc()
		writeS3Error(w, http.StatusForbidden, "AccessDenied", "operation not permitted on anonymous bucket", r.URL.Path, reqID)
		out.status, out.result = http.StatusForbidden, reason
		return out
	}

	ip := ClientIP(r, s.cfg.TrustedProxies)
	if !s.cfg.IPLimiter.AllowAt(ip, binding.PerSourceIPRPS) {
		s.cfg.Metrics.AnonymousRejects.WithLabelValues("rate-limited").Inc()
		writeS3Error(w, http.StatusServiceUnavailable, "SlowDown", "rate limit exceeded", r.URL.Path, reqID)
		out.status, out.result = http.StatusServiceUnavailable, "rate-limited"
		return out
	}

	// Anonymous requests have no access key; the client IP is the
	// fairness unit, prefixed so it can never collide with a real AKID.
	release := s.acquireSlot(w, r, "anon:"+ip, reqID)
	if release == nil {
		s.cfg.Metrics.AnonymousRejects.WithLabelValues("concurrency-limited").Inc()
		out.status, out.result = http.StatusServiceUnavailable, "concurrency-limited"
		return out
	}
	defer release()

	backendURL, spec, err := s.cfg.Backends.Backend(r.Context(), binding.BackendName)
	if err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), r.URL.Path, reqID)
		out.status, out.result = http.StatusBadGateway, "backend-unavailable"
		return out
	}

	outReq, err := s.buildOutbound(r, route, binding.BucketName, backendURL, spec)
	if err != nil {
		writeS3Error(w, http.StatusBadRequest, "InvalidRequest", err.Error(), r.URL.Path, reqID)
		out.status, out.result = http.StatusBadRequest, "bad-request"
		return out
	}

	if err := s.signOutbound(r.Context(), outReq, binding.BackendName, spec); err != nil {
		writeS3Error(w, http.StatusBadGateway, "InternalError", fmt.Sprintf("sign outbound: %v", err), r.URL.Path, reqID)
		out.status, out.result = http.StatusBadGateway, "sign-error"
		return out
	}

	upStart := time.Now()
	resp, err := s.doUpstream(outReq)
	s.cfg.Metrics.Upstream.WithLabelValues(out.operation).Observe(time.Since(upStart).Seconds())
	if err != nil {
		if r.Context().Err() != nil {
			out.status, out.result = statusClientClosedRequest, "client-cancelled"
			return out
		}
		writeS3Error(w, http.StatusBadGateway, "InternalError", err.Error(), r.URL.Path, reqID)
		out.status, out.result = http.StatusBadGateway, "upstream-error"
		return out
	}
	defer resp.Body.Close()

	s.streamResponse(w, resp, outReq, out.operation, reqID)
	s.cfg.Metrics.AnonymousRequests.WithLabelValues(out.operation, strconv.Itoa(resp.StatusCode)).Inc()
	out.status, out.result = resp.StatusCode, "ok"
	return out
}

func (s *Server) writeAuthFailure(w http.ResponseWriter, err error, reqID string) (int, string) {
	var code, reason string
	switch {
	case errors.Is(err, sigv4verifier.ErrMissingAuth):
		code, reason = "MissingAuthenticationToken", "missing-auth"
	case errors.Is(err, sigv4verifier.ErrInvalidAccessKey):
		code, reason = "InvalidAccessKeyId", "unknown-akid"
	case errors.Is(err, sigv4verifier.ErrSignatureMismatch):
		code, reason = "SignatureDoesNotMatch", "bad-sig"
	case errors.Is(err, sigv4verifier.ErrRequestExpired):
		code, reason = "AccessDenied", "expired"
	case errors.Is(err, sigv4verifier.ErrRequestTimeSkewed):
		code, reason = "RequestTimeTooSkewed", "skew"
	default:
		code, reason = "AccessDenied", "auth-error"
	}
	s.cfg.Metrics.AuthFailures.WithLabelValues(reason).Inc()
	writeS3Error(w, http.StatusForbidden, code, err.Error(), "", reqID)
	return http.StatusForbidden, reason
}

// acquireSlot reserves an in-flight concurrency slot for key, writing the
// SlowDown response and bumping the reject metric on refusal. A nil return
// means the response is already committed and the caller must bail out;
// otherwise the caller must defer the returned release.
func (s *Server) acquireSlot(w http.ResponseWriter, r *http.Request, key, reqID string) func() {
	release, scope := s.cfg.Concurrency.Acquire(r.Context(), key)
	if release == nil {
		s.cfg.Metrics.ConcurrencyRejects.WithLabelValues(scope).Inc()
		writeS3Error(w, http.StatusServiceUnavailable, "SlowDown", "too many requests in flight, retry with backoff", r.URL.Path, reqID)
	}
	return release
}

func (s *Server) buildOutbound(r *http.Request, route RouteInfo, realBucket string, backendURL *url.URL, spec BackendSpec) (*http.Request, error) {
	// Always go path-style outbound to the backend, regardless of inbound style.
	path := BuildOutboundPath(realBucket, route.Key)
	rawPath := BuildOutboundRawPath(realBucket, route.Key)
	outURL := *backendURL
	basePath := strings.TrimRight(outURL.Path, "/")
	outURL.Path = basePath + path
	// Carry the AWS-canonical encoding in RawPath so reserved characters in
	// the key (`+`, `=`, spaces, etc.) are `%XX` on the wire — otherwise the
	// proxy-side signature (computed over the literal path) and the strict
	// backend-side canonical URI disagree and the backend 403s.
	outURL.RawPath = basePath + rawPath
	// Drop the inbound SigV4 presigned query params — we re-sign via the
	// Authorization header below, and leaving them in makes the backend treat
	// the outbound as a query-string-signed request against the VC's AKID.
	outURL.RawQuery = StripPresignedQuery(r.URL.RawQuery)

	// Bodies up to maxReplayableBody are buffered into memory so the
	// outbound request gains a GetBody rewinder. Without one, a write that
	// lands on a pooled connection the backend already closed cannot be
	// replayed on a fresh dial and surfaces as an instant 502.
	var body io.Reader = r.Body
	if r.Body != nil && r.ContentLength > 0 && r.ContentLength <= maxReplayableBody {
		buf, err := io.ReadAll(io.LimitReader(r.Body, r.ContentLength))
		if err != nil {
			return nil, err
		}
		if int64(len(buf)) != r.ContentLength {
			return nil, fmt.Errorf("request body shorter than declared length %d", r.ContentLength)
		}
		body = bytes.NewReader(buf)
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, outURL.String(), body)
	if err != nil {
		return nil, err
	}
	out.Header = PrepareOutboundHeaders(r.Header)
	out.Header.Set("Host", backendURL.Host)
	out.Host = backendURL.Host
	if r.ContentLength > 0 {
		out.ContentLength = r.ContentLength
	}
	_ = spec
	return out, nil
}

// maxReplayableBody caps how much of an inbound body buildOutbound buffers
// to make the outbound request replayable. Larger bodies stream directly
// and forgo the stale-connection retry.
const maxReplayableBody = 1 << 20

// statusClientClosedRequest is nginx's non-standard 499 for requests
// abandoned by the client. It never reaches the client (which is gone); it
// exists so logs, metrics, and audit don't misreport a backend failure.
const statusClientClosedRequest = 499

// upstreamIdempotentAttempts bounds retries of idempotent (bodyless)
// operations against a backend that answers 502/503/504 or drops the
// connection. Writes are never retried this way.
const upstreamIdempotentAttempts = 3

func isIdempotentMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodDelete
}

func isRetryableStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

// doUpstream performs the outbound round trip. Idempotent methods are
// retried up to upstreamIdempotentAttempts times with exponential backoff
// on transport errors and 502/503/504. Everything else is retried once on a
// fresh connection when the pooled keep-alive turned out to be dead and the
// body can be replayed (or there is none). Go's transport only self-retries
// idempotent methods, which excludes every S3 write.
func (s *Server) doUpstream(outReq *http.Request) (*http.Response, error) {
	if isIdempotentMethod(outReq.Method) && outReq.Body == nil {
		return s.doUpstreamIdempotent(outReq)
	}
	resp, err := s.transport.RoundTrip(outReq)
	if err == nil || outReq.Context().Err() != nil || !isStaleConnErr(err) {
		return resp, err
	}
	if outReq.Body != nil && outReq.GetBody == nil {
		return resp, err
	}
	retry := outReq.Clone(outReq.Context())
	if outReq.GetBody != nil {
		body, gerr := outReq.GetBody()
		if gerr != nil {
			return resp, err
		}
		retry.Body = body
	}
	return s.transport.RoundTrip(retry)
}

func (s *Server) doUpstreamIdempotent(outReq *http.Request) (*http.Response, error) {
	var (
		resp *http.Response
		err  error
	)
	for attempt := 0; attempt < upstreamIdempotentAttempts; attempt++ {
		if attempt > 0 {
			if resp != nil {
				resp.Body.Close()
			}
			delay := time.Duration(100<<uint(attempt-1))*time.Millisecond +
				time.Duration(rand.IntN(100))*time.Millisecond
			select {
			case <-outReq.Context().Done():
				return nil, outReq.Context().Err()
			case <-time.After(delay):
			}
		}
		resp, err = s.transport.RoundTrip(outReq.Clone(outReq.Context()))
		if err != nil {
			if outReq.Context().Err() != nil {
				return nil, err
			}
			continue
		}
		if !isRetryableStatus(resp.StatusCode) {
			return resp, nil
		}
	}
	return resp, err
}

// isStaleConnErr reports whether err looks like the reused keep-alive
// connection died under us before any response arrived.
func isStaleConnErr(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) {
		return true
	}
	return strings.Contains(err.Error(), "server closed idle connection")
}

func (s *Server) signOutbound(ctx context.Context, req *http.Request, backendName string, spec BackendSpec) error {
	region := spec.Region
	if region == "" {
		region = "us-east-1"
	}
	creds, err := s.admCredsFor(ctx, backendName, spec)
	if err != nil {
		return err
	}
	// Some S3 backends reject requests that don't carry x-amz-content-sha256
	// in SignedHeaders (Swift-based backends are the canonical case).
	// aws-sdk-go-v2's signer is supposed to add the header itself but in
	// practice doesn't always put it in SignedHeaders, so we set it
	// explicitly first — the canonicalizer then picks it up unconditionally.
	req.Header.Set("X-Amz-Content-Sha256", sigv4verifier.UnsignedPayload)
	signer := v4.NewSigner(func(o *v4.SignerOptions) {
		o.DisableURIPathEscaping = true
	})
	return signer.SignHTTP(ctx, creds, req, sigv4verifier.UnsignedPayload, "s3", region, time.Now().UTC())
}

func (s *Server) admCredsFor(ctx context.Context, backendName string, spec BackendSpec) (aws.Credentials, error) {
	if s.admCredsForOverride != nil {
		return s.admCredsForOverride(ctx, spec)
	}
	admin, _, err := s.cfg.Backends.AdminCreds(ctx, backendName)
	if err != nil {
		return aws.Credentials{}, err
	}
	return admin, nil
}

func defaultRequestID() string {
	return strconv.FormatInt(time.Now().UnixNano(), 36)
}

// classifyOperation is a best-effort mapping from HTTP method+query to the
// S3 operation name for metric labeling. Cardinality stays bounded; unknown
// shapes fall through to "Unknown".
func classifyOperation(r *http.Request, route RouteInfo) string {
	q := r.URL.Query()
	switch r.Method {
	case http.MethodGet:
		switch {
		case route.Bucket == "":
			return "ListBuckets"
		case route.Key == "" && q.Has("location"):
			return "GetBucketLocation"
		case route.Key == "" && q.Has("uploads"):
			return "ListMultipartUploads"
		case route.Key == "":
			return "ListObjects"
		case q.Has("uploadId"):
			return "ListParts"
		default:
			return "GetObject"
		}
	case http.MethodPut:
		switch {
		case route.Key == "":
			return "PutBucket"
		case q.Has("partNumber") && q.Has("uploadId"):
			return "UploadPart"
		default:
			return "PutObject"
		}
	case http.MethodHead:
		if route.Key == "" {
			return "HeadBucket"
		}
		return "HeadObject"
	case http.MethodDelete:
		switch {
		case route.Key == "":
			return "DeleteBucket"
		case q.Has("uploadId"):
			return "AbortMultipart"
		default:
			return "DeleteObject"
		}
	case http.MethodPost:
		switch {
		case q.Has("uploads"):
			return "CreateMultipartUpload"
		case q.Has("uploadId"):
			return "CompleteMultipartUpload"
		case q.Has("delete"):
			return "DeleteObjects"
		case route.Key == "" && isPostObjectRequest(r):
			// Browser-form upload: POST to the bucket root with a
			// multipart/form-data body carrying a `policy` field.
			// Distinct from the SigV4 header/presigned paths; auth and
			// the target key live in the body.
			return "PostObject"
		}
	}
	return "Unknown"
}

// isPostObjectRequest reports whether r matches the wire shape of an S3
// POST Object form upload. Cheap to evaluate — it inspects only the
// Content-Type header. Callers must already have established the method
// is POST and the path resolves to a bucket with no key.
func isPostObjectRequest(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return false
	}
	// Content-Type may carry a boundary parameter, e.g.
	// "multipart/form-data; boundary=----WebKitFormBoundary...".
	// A case-insensitive prefix match is sufficient — the multipart
	// parser will reject malformed bodies later.
	semi := strings.IndexByte(ct, ';')
	if semi >= 0 {
		ct = ct[:semi]
	}
	return strings.EqualFold(strings.TrimSpace(ct), "multipart/form-data")
}
