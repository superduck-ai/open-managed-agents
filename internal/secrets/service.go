package secrets

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
)

// envelopeFormatVersion is the on-disk format of the envelope and the AAD
// derivation. Bumping it changes the AAD bytes, so existing ciphertext must be
// re-sealed. It is bound into the AAD so an attacker cannot swap versions.
const envelopeFormatVersion = 1

// Binding is the per-credential context bound into the authenticated associated
// data (AAD). All four fields are required and non-empty. A ciphertext moved to
// another org/workspace/vault/credential fails to decrypt, so a stolen row is
// useless elsewhere.
type Binding struct {
	OrganizationUUID     string
	WorkspaceUUID        string
	VaultExternalID      string
	CredentialExternalID string
}

// TunnelBinding is the authenticated context for one MCP tunnel connector
// token. It deliberately has its own schema instead of overloading the
// vault-specific Binding fields; existing vault ciphertext therefore keeps
// exactly the same AAD bytes and remains decryptable.
type TunnelBinding struct {
	OrganizationUUID string
	WorkspaceUUID    string
	TunnelExternalID string
	TokenExternalID  string
}

// Envelope is the sealed form of a secret. Vault credentials map these fields
// to columns; Git resources store their JSON form. All fields are required for Open.
type Envelope struct {
	Ciphertext    []byte `json:"ciphertext"`
	Nonce         []byte `json:"nonce"`
	WrappedDEK    []byte `json:"wrapped_dek"`
	FormatVersion int    `json:"format_version"`
	KeyProvider   string `json:"key_provider"`
	KeyVersion    int64  `json:"key_version"`
}

// Service seals and opens credential secrets using envelope encryption. It
// holds no plaintext or DEK between calls; Seal/Open materialize a DEK only for
// the duration of one operation and wipe it before returning.
type ServiceOption func(*Service)

func WithDEKCache(cfg DEKCacheConfig) ServiceOption {
	return func(s *Service) {
		s.dekCache = newDEKCache(cfg)
	}
}

type Service struct {
	writeProvider KeyProvider
	readProviders map[string]KeyProvider
	dekCache      *dekCache
}

func NewService(writer KeyProvider, readers ...KeyProvider) *Service {
	return NewServiceWithOptions(writer, nil, readers...)
}

func NewServiceWithOptions(writer KeyProvider, opts []ServiceOption, readers ...KeyProvider) *Service {
	providers := make(map[string]KeyProvider, len(readers)+1)
	for _, reader := range readers {
		providers[reader.Name()] = reader
	}
	providers[writer.Name()] = writer
	service := &Service{writeProvider: writer, readProviders: providers}
	for _, opt := range opts {
		if opt != nil {
			opt(service)
		}
	}
	return service
}

func (s *Service) Invalidate(envelope Envelope) {
	if s == nil || s.dekCache == nil || len(envelope.WrappedDEK) == 0 {
		return
	}
	provider, ok := s.readProviders[envelope.KeyProvider]
	if !ok {
		return
	}
	s.dekCache.invalidate(provider, WrappedKey{Ciphertext: envelope.WrappedDEK, KeyVersion: envelope.KeyVersion})
}

func (s *Service) ClearCache() {
	if s == nil || s.dekCache == nil {
		return
	}
	s.dekCache.clearAll()
}

// Seal encrypts plaintext under a fresh one-time DEK and returns the envelope.
func (s *Service) Seal(ctx context.Context, binding Binding, plaintext []byte) (Envelope, error) {
	if err := validateBinding(binding); err != nil {
		return Envelope{}, err
	}
	return s.sealWithAAD(ctx, plaintext, aadBytes(binding, envelopeFormatVersion))
}

// Open decrypts an envelope back to plaintext. Any tamper with the ciphertext,
// nonce, wrapped DEK, AAD binding, format version, or provider/version mismatch
// fails closed and returns an error; there is never a plaintext fallback.
func (s *Service) Open(ctx context.Context, binding Binding, envelope Envelope) ([]byte, error) {
	if err := validateBinding(binding); err != nil {
		return nil, err
	}
	return s.openWithAAD(ctx, envelope, aadBytes(binding, envelope.FormatVersion))
}

// SealTunnel encrypts a connector token under a fresh DEK and binds the
// ciphertext to its organization, workspace, tunnel, and token identities.
func (s *Service) SealTunnel(ctx context.Context, binding TunnelBinding, plaintext []byte) (Envelope, error) {
	if err := validateTunnelBinding(binding); err != nil {
		return Envelope{}, err
	}
	return s.sealWithAAD(ctx, plaintext, tunnelAADBytes(binding, envelopeFormatVersion))
}

// OpenTunnel decrypts a connector token and fails closed if any tunnel binding
// field or envelope metadata was changed.
func (s *Service) OpenTunnel(ctx context.Context, binding TunnelBinding, envelope Envelope) ([]byte, error) {
	if err := validateTunnelBinding(binding); err != nil {
		return nil, err
	}
	return s.openWithAAD(ctx, envelope, tunnelAADBytes(binding, envelope.FormatVersion))
}

func (s *Service) sealWithAAD(ctx context.Context, plaintext, aad []byte) (Envelope, error) {
	dek, err := randomBytes(32)
	if err != nil {
		return Envelope{}, fmt.Errorf("secrets: generate DEK: %w", err)
	}
	defer clear(dek)
	gcm, err := newAESGCM(dek)
	if err != nil {
		return Envelope{}, err
	}
	nonce, err := randomBytes(gcm.NonceSize())
	if err != nil {
		return Envelope{}, fmt.Errorf("secrets: generate nonce: %w", err)
	}
	wrapped, err := s.writeProvider.WrapDEK(ctx, dek)
	if err != nil {
		return Envelope{}, fmt.Errorf("secrets: wrap DEK: %w", err)
	}
	return Envelope{
		Ciphertext:    gcm.Seal(nil, nonce, plaintext, aad),
		Nonce:         nonce,
		WrappedDEK:    wrapped.Ciphertext,
		FormatVersion: envelopeFormatVersion,
		KeyProvider:   s.writeProvider.Name(),
		KeyVersion:    wrapped.KeyVersion,
	}, nil
}

func (s *Service) openWithAAD(ctx context.Context, envelope Envelope, aad []byte) ([]byte, error) {
	if envelope.FormatVersion != envelopeFormatVersion {
		return nil, fmt.Errorf("%w: %d", ErrUnknownEnvelopeFormat, envelope.FormatVersion)
	}
	provider, ok := s.readProviders[envelope.KeyProvider]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrKeyProviderUnavailable, envelope.KeyProvider)
	}
	wrapped := WrappedKey{Ciphertext: envelope.WrappedDEK, KeyVersion: envelope.KeyVersion}
	var dek []byte
	var err error
	if s.dekCache != nil && envelope.KeyProvider != "local" {
		dek, err = s.dekCache.unwrap(ctx, provider, wrapped)
	} else {
		dek, err = provider.UnwrapDEK(ctx, wrapped)
	}
	defer clear(dek)
	if err != nil {
		return nil, err
	}
	if len(dek) != 32 {
		return nil, errors.New("secrets: unwrapped DEK must be 32 bytes")
	}
	gcm, err := newAESGCM(dek)
	if err != nil {
		return nil, err
	}
	if len(envelope.Nonce) != gcm.NonceSize() {
		return nil, fmt.Errorf("secrets: nonce size mismatch: got %d want %d", len(envelope.Nonce), gcm.NonceSize())
	}
	plaintext, err := gcm.Open(nil, envelope.Nonce, envelope.Ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("secrets: open ciphertext: %w", err)
	}
	return plaintext, nil
}

func validateBinding(b Binding) error {
	switch {
	case strings.TrimSpace(b.OrganizationUUID) == "":
		return fmt.Errorf("%w: organization_uuid", ErrIncompleteBinding)
	case strings.TrimSpace(b.WorkspaceUUID) == "":
		return fmt.Errorf("%w: workspace_uuid", ErrIncompleteBinding)
	case strings.TrimSpace(b.VaultExternalID) == "":
		return fmt.Errorf("%w: vault_external_id", ErrIncompleteBinding)
	case strings.TrimSpace(b.CredentialExternalID) == "":
		return fmt.Errorf("%w: credential_external_id", ErrIncompleteBinding)
	default:
		return nil
	}
}

func validateTunnelBinding(b TunnelBinding) error {
	switch {
	case b.OrganizationUUID == "":
		return fmt.Errorf("%w: organization_uuid", ErrIncompleteBinding)
	case b.WorkspaceUUID == "":
		return fmt.Errorf("%w: workspace_uuid", ErrIncompleteBinding)
	case b.TunnelExternalID == "":
		return fmt.Errorf("%w: tunnel_external_id", ErrIncompleteBinding)
	case b.TokenExternalID == "":
		return fmt.Errorf("%w: token_external_id", ErrIncompleteBinding)
	default:
		return nil
	}
}

// aadBytes derives the deterministic AAD from the binding and format version.
// UUID and external ID strings are length-prefixed so different field values
// cannot collide. The format version is included so it is integrity-protected;
// the KEK version is intentionally excluded to allow re-wrapping DEKs without
// touching the ciphertext.
func aadBytes(b Binding, formatVersion int) []byte {
	var buf bytes.Buffer
	writePrefixString(&buf, b.OrganizationUUID)
	writePrefixString(&buf, b.WorkspaceUUID)
	writePrefixString(&buf, b.VaultExternalID)
	writePrefixString(&buf, b.CredentialExternalID)
	_ = binary.Write(&buf, binary.BigEndian, int32(formatVersion))
	return buf.Bytes()
}

func tunnelAADBytes(b TunnelBinding, formatVersion int) []byte {
	var buf bytes.Buffer
	writePrefixString(&buf, "mcp_tunnel_token")
	writePrefixString(&buf, b.OrganizationUUID)
	writePrefixString(&buf, b.WorkspaceUUID)
	writePrefixString(&buf, b.TunnelExternalID)
	writePrefixString(&buf, b.TokenExternalID)
	_ = binary.Write(&buf, binary.BigEndian, int32(formatVersion))
	return buf.Bytes()
}

func writePrefixString(buf *bytes.Buffer, s string) {
	_ = binary.Write(buf, binary.BigEndian, int32(len(s)))
	buf.WriteString(s)
}
