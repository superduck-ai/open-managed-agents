package gitlease

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/superduck-ai/open-managed-agents/internal/common/signingkey"
	"github.com/superduck-ai/open-managed-agents/internal/ids"
	"github.com/superduck-ai/open-managed-agents/internal/sessionresource"
)

const (
	issuer   = "oma"
	audience = "gitcas"
	leeway   = 30 * time.Second
)

type Grant struct {
	OrganizationUUID   string
	WorkspaceUUID      string
	SessionExternalID  string
	SandboxUUID        string
	ProviderSandboxID  string
	ResourceExternalID string
	RepositoryURL      string
}

type claims struct {
	jwt.RegisteredClaims
	OrganizationUUID   string `json:"org_uuid"`
	WorkspaceUUID      string `json:"workspace_uuid"`
	SandboxUUID        string `json:"sandbox_uuid"`
	ProviderSandboxID  string `json:"sbx"`
	ResourceExternalID string `json:"res"`
	RepositoryKey      string `json:"repo"`
	RepositoryURL      string `json:"url"`
}

type Credentials struct {
	privateKey ed25519.PrivateKey
	publicKey  ed25519.PublicKey
	now        func() time.Time
}

func NewCredentials(privateKeyFile string) (*Credentials, error) {
	privateKey, err := signingkey.ReadEd25519(privateKeyFile, "git lease")
	if err != nil {
		return nil, err
	}
	return newCredentials(privateKey), nil
}

func newCredentials(privateKey ed25519.PrivateKey) *Credentials {
	return &Credentials{privateKey: privateKey, publicKey: privateKey.Public().(ed25519.PublicKey), now: time.Now}
}

func (c *Credentials) Issue(grant Grant) (string, error) {
	if c == nil {
		return "", errSignerUnavailable
	}
	if !grant.complete() {
		return "", errGrantIncomplete
	}
	repositoryKey, err := sessionresource.GitRepositoryKey(grant.RepositoryURL)
	if err != nil {
		return "", err
	}
	leaseID, err := ids.New("gitlease_")
	if err != nil {
		return "", err
	}
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer:   issuer,
			Subject:  grant.SessionExternalID,
			Audience: jwt.ClaimStrings{audience},
			IssuedAt: jwt.NewNumericDate(c.now().UTC()),
			ID:       leaseID,
		},
		OrganizationUUID:   grant.OrganizationUUID,
		WorkspaceUUID:      grant.WorkspaceUUID,
		SandboxUUID:        grant.SandboxUUID,
		ProviderSandboxID:  grant.ProviderSandboxID,
		ResourceExternalID: grant.ResourceExternalID,
		RepositoryKey:      repositoryKey,
		RepositoryURL:      grant.RepositoryURL,
	})
	signed, err := token.SignedString(c.privateKey)
	if err != nil {
		return "", fmt.Errorf("sign git lease: %w", err)
	}
	return signed, nil
}

func (c *Credentials) Verify(rawToken string) (Grant, error) {
	if c == nil {
		return Grant{}, errSignerUnavailable
	}
	var verified claims
	_, err := jwt.NewParser(
		jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}),
		jwt.WithStrictDecoding(),
		jwt.WithIssuer(issuer),
		jwt.WithAudience(audience),
		jwt.WithIssuedAt(),
		jwt.WithLeeway(leeway),
		jwt.WithTimeFunc(c.now),
	).ParseWithClaims(rawToken, &verified, func(*jwt.Token) (any, error) { return c.publicKey, nil })
	if err != nil {
		return Grant{}, errors.Join(ErrInvalid, err)
	}
	grant := Grant{
		OrganizationUUID:   verified.OrganizationUUID,
		WorkspaceUUID:      verified.WorkspaceUUID,
		SessionExternalID:  verified.Subject,
		SandboxUUID:        verified.SandboxUUID,
		ProviderSandboxID:  verified.ProviderSandboxID,
		ResourceExternalID: verified.ResourceExternalID,
		RepositoryURL:      verified.RepositoryURL,
	}
	if !grant.complete() {
		return Grant{}, errors.Join(ErrInvalid, errGrantIncomplete)
	}
	repositoryKey, err := sessionresource.GitRepositoryKey(grant.RepositoryURL)
	if err != nil || repositoryKey != verified.RepositoryKey {
		return Grant{}, errors.Join(ErrInvalid, errRepositoryKey)
	}
	return grant, nil
}

func (g Grant) complete() bool {
	for _, value := range []string{
		g.OrganizationUUID, g.WorkspaceUUID, g.SessionExternalID, g.SandboxUUID,
		g.ProviderSandboxID, g.ResourceExternalID, g.RepositoryURL,
	} {
		if value == "" {
			return false
		}
	}
	return true
}
