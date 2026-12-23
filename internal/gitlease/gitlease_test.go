package gitlease

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testCredentials(t *testing.T) *Credentials {
	t.Helper()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return newCredentials(privateKey)
}

func testGrant() Grant {
	return Grant{
		OrganizationUUID: "org", WorkspaceUUID: "workspace", SessionExternalID: "sesn_1",
		SandboxUUID: "sandbox-uuid", ProviderSandboxID: "provider-sandbox",
		ResourceExternalID: "sesrsc_1", RepositoryURL: "https://GitHub.com/acme/Widgets.git",
	}
}

func TestIssueRejectsIncompleteGrants(t *testing.T) {
	credentials := testCredentials(t)
	for name, edit := range map[string]func(*Grant){
		"organization":     func(g *Grant) { g.OrganizationUUID = "" },
		"workspace":        func(g *Grant) { g.WorkspaceUUID = "" },
		"session":          func(g *Grant) { g.SessionExternalID = "" },
		"sandbox":          func(g *Grant) { g.SandboxUUID = "" },
		"provider sandbox": func(g *Grant) { g.ProviderSandboxID = "" },
		"resource":         func(g *Grant) { g.ResourceExternalID = "" },
		"repository":       func(g *Grant) { g.RepositoryURL = "" },
	} {
		grant := testGrant()
		edit(&grant)
		if _, err := credentials.Issue(grant); !errors.Is(err, errGrantIncomplete) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	if _, err := (*Credentials)(nil).Issue(testGrant()); !errors.Is(err, errSignerUnavailable) {
		t.Errorf("nil credentials error = %v", err)
	}
}

func TestVerifyRejectsForeignTokens(t *testing.T) {
	credentials := testCredentials(t)
	valid := claims{
		RegisteredClaims: jwt.RegisteredClaims{
			Issuer: issuer, Subject: "sesn_1", Audience: jwt.ClaimStrings{audience},
			IssuedAt: jwt.NewNumericDate(time.Now()),
		},
		OrganizationUUID: "org", WorkspaceUUID: "workspace", SandboxUUID: "sandbox-uuid", ProviderSandboxID: "provider-sandbox",
		ResourceExternalID: "sesrsc_1", RepositoryKey: "github.com:443/acme/Widgets.git", RepositoryURL: "https://GitHub.com/acme/Widgets.git",
	}
	sign := func(edit func(*claims)) string {
		c := valid
		edit(&c)
		token, err := jwt.NewWithClaims(jwt.SigningMethodEdDSA, c).SignedString(credentials.privateKey)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	if _, err := credentials.Verify(sign(func(*claims) {})); err != nil {
		t.Fatalf("valid token: %v", err)
	}
	other, err := testCredentials(t).Issue(testGrant())
	if err != nil {
		t.Fatal(err)
	}
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, valid).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	for name, token := range map[string]string{
		"empty":                "",
		"other key":            other,
		"unsigned":             unsigned,
		"filestore audience":   sign(func(c *claims) { c.Audience = jwt.ClaimStrings{"filestore"} }),
		"other issuer":         sign(func(c *claims) { c.Issuer = "open-managed-agents" }),
		"expired":              sign(func(c *claims) { c.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Hour)) }),
		"no sandbox":           sign(func(c *claims) { c.SandboxUUID = "" }),
		"another repository":   sign(func(c *claims) { c.RepositoryURL = "https://evil.example/acme/Widgets.git" }),
		"issued in the future": sign(func(c *claims) { c.IssuedAt = jwt.NewNumericDate(time.Now().Add(time.Hour)) }),
	} {
		if _, err := credentials.Verify(token); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}

func TestVerifyToleratesClockSkewBetweenReplicas(t *testing.T) {
	credentials := testCredentials(t)
	token, err := credentials.Issue(testGrant())
	if err != nil {
		t.Fatal(err)
	}
	credentials.now = func() time.Time { return time.Now().Add(-20 * time.Second) }
	if _, err := credentials.Verify(token); err != nil {
		t.Fatalf("replica 20s behind: %v", err)
	}
	credentials.now = func() time.Time { return time.Now().Add(-time.Minute) }
	if _, err := credentials.Verify(token); !errors.Is(err, ErrInvalid) {
		t.Fatalf("replica 60s behind: %v", err)
	}
}

func TestLeaseLastsAsLongAsItsSandbox(t *testing.T) {
	credentials := testCredentials(t)
	token, err := credentials.Issue(testGrant())
	if err != nil {
		t.Fatal(err)
	}
	credentials.now = func() time.Time { return time.Now().Add(90 * 24 * time.Hour) }
	grant, err := credentials.Verify(token)
	if err != nil {
		t.Fatal(err)
	}
	if grant != testGrant() {
		t.Fatalf("grant = %+v", grant)
	}
}

func TestNewCredentialsRequiresKeyFile(t *testing.T) {
	if _, err := NewCredentials(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing key file accepted")
	}
}
