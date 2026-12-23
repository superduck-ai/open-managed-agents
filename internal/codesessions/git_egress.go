package codesessions

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/gitlease"
	"github.com/superduck-ai/open-managed-agents/internal/networkpolicy"
)

const (
	gitEgressMaxRequestBytes = 1 << 20
	gitEgressHeaderTimeout   = time.Minute
	gitEgressIdleTimeout     = 90 * time.Second
	gitEgressIdleConnections = 16
	gitUploadPackService     = "git-upload-pack"
)

type gitLeaseVerifier interface {
	Verify(rawToken string) (gitlease.Grant, error)
}

type gitEgress struct {
	leases    gitLeaseVerifier
	loadScope func(context.Context, gitlease.Grant) (db.GitLeaseScope, error)
	authorize func(context.Context, gitlease.Grant, http.Header) error
	transport http.RoundTripper
}

type gitEgressTarget struct {
	url    *url.URL
	header http.Header
}

func (h *Handler) WithGitEgress(leases *gitlease.Credentials) *Handler {
	h.gitEgress = &gitEgress{
		leases: leases,
		loadScope: func(ctx context.Context, grant gitlease.Grant) (db.GitLeaseScope, error) {
			return h.db.GetGitLeaseScope(ctx, grant.OrganizationUUID, grant.WorkspaceUUID, grant.SessionExternalID, grant.SandboxUUID)
		},
		authorize: h.mitmEgress.AuthorizeGitLease,
		transport: &http.Transport{
			DialTLSContext:        h.dialGitEgressTarget,
			DisableCompression:    true,
			MaxIdleConnsPerHost:   gitEgressIdleConnections,
			ResponseHeaderTimeout: gitEgressHeaderTimeout,
			IdleConnTimeout:       gitEgressIdleTimeout,
		},
	}
	return h
}

func (h *Handler) RegisterGitEgressRoutes(router chi.Router) {
	router.Get("/advertise", h.handleGitEgress)
	router.Post("/upload-pack", h.handleGitEgress)
}

func (h *Handler) dialGitEgressTarget(ctx context.Context, _, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	resolved, err := resolveUpstreamProxyTarget(
		ctx,
		address,
		h.cfg.CodeSession.UpstreamProxyDisableSSRFProtection,
		h.cfg.EnvironmentPackages.RegistryHosts()...,
	)
	if err != nil {
		return nil, err
	}
	return h.upstreamProxy.dialTLS(ctx, resolved, host)
}

func (h *Handler) handleGitEgress(w http.ResponseWriter, r *http.Request) {
	token, found := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !found {
		h.errorAdapter.Write(w, r, gitEgressLeaseInvalid(nil))
		return
	}
	grant, err := h.gitEgress.leases.Verify(token)
	if err != nil {
		h.errorAdapter.Write(w, r, gitEgressLeaseInvalid(err))
		return
	}
	target, err := h.authorizeGitEgress(r, grant)
	if err != nil {
		h.errorAdapter.Write(w, r, err)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, gitEgressMaxRequestBytes))
	if err != nil {
		h.errorAdapter.Write(w, r, gitEgressRequestInvalid(err))
		return
	}
	h.logger.InfoContext(r.Context(), "git egress request received",
		"session_id", grant.SessionExternalID,
		"resource_id", grant.ResourceExternalID,
		"host", target.url.Hostname(),
		"operation", target.operation(),
	)
	h.forwardGitEgress(w, r, target, body)
}

func (h *Handler) authorizeGitEgress(r *http.Request, grant gitlease.Grant) (gitEgressTarget, error) {
	ctx := r.Context()
	scope, err := h.gitEgress.loadScope(ctx, grant)
	if err != nil {
		return gitEgressTarget{}, gitEgressScopeFailure(err)
	}
	repository, err := url.Parse(grant.RepositoryURL)
	if err != nil {
		return gitEgressTarget{}, gitEgressLeaseInvalid(err)
	}
	policy, err := networkpolicy.ParsePolicy(scope.EnvironmentConfig, scope.AgentSnapshot, h.cfg.EnvironmentPackages.RegistryHosts()...)
	if err != nil {
		return gitEgressTarget{}, gitEgressPolicyUnavailable(err)
	}
	decision := policy.AuthorizeHTTPS(net.JoinHostPort(repository.Hostname(), "443"))
	if !decision.Allow {
		h.logger.WarnContext(ctx, "git egress policy denied",
			"session_id", grant.SessionExternalID,
			"environment_id", scope.EnvironmentExternalID,
			"reason", string(decision.Reason),
			"host", decision.Host,
		)
		return gitEgressTarget{}, gitEgressDenied(nil)
	}
	header := http.Header{
		"Git-Protocol": {"version=2"},
		"User-Agent":   {"git/open-managed-agents"},
	}
	if err := h.gitEgress.authorize(ctx, grant, header); err != nil {
		return gitEgressTarget{}, gitEgressAuthorizationFailure(err)
	}
	return newGitEgressTarget(repository, r.Method, header), nil
}

func newGitEgressTarget(repository *url.URL, method string, header http.Header) gitEgressTarget {
	target := *repository
	if method == http.MethodGet {
		target.Path += "/info/refs"
		target.RawQuery = "service=" + gitUploadPackService
	} else {
		target.Path += "/" + gitUploadPackService
		header.Set("Content-Type", "application/x-git-upload-pack-request")
		header.Set("Accept", "application/x-git-upload-pack-result")
	}
	return gitEgressTarget{url: &target, header: header}
}

func (t gitEgressTarget) operation() string {
	if t.url.RawQuery != "" {
		return "advertise"
	}
	return "upload-pack"
}

func (h *Handler) forwardGitEgress(w http.ResponseWriter, r *http.Request, target gitEgressTarget, body []byte) {
	proxy := &httputil.ReverseProxy{
		Transport:     h.gitEgress.transport,
		FlushInterval: -1,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL = target.url
			request.Out.Host = target.url.Host
			request.Out.Header = target.header
			request.Out.Body = io.NopCloser(bytes.NewReader(body))
			request.Out.ContentLength = int64(len(body))
		},
		ModifyResponse: func(response *http.Response) error {
			if response.StatusCode != http.StatusOK {
				return gitEgressUpstreamFailure(response.StatusCode)
			}
			contentType := response.Header.Get("Content-Type")
			response.Header = http.Header{"Content-Type": {contentType}}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			h.errorAdapter.Write(w, r, gitEgressForwardFailure(err))
		},
	}
	proxy.ServeHTTP(w, r)
}
