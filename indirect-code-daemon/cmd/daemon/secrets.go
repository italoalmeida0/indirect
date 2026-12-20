package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/provider"
)

const (
	secretsFileName                = "secrets.json"
	secretsTransportKeyFileName    = "secrets_transport.key"
	secretsVaultVersion            = 3
	secretsVaultLegacyVersion      = 2
	secretsVaultKDF                = "pbkdf2-sha256"
	secretsVaultCipher             = "aes-256-gcm"
	secretsVaultAAD                = "indirect-code-secrets-v3"
	secretsVaultLegacyAAD          = "indirect-code-secrets-v2"
	secretsVaultPWWrapAAD          = "indirect-vault-dek-pw-v3"
	secretsVaultRecoveryWrapAAD    = "indirect-vault-dek-recovery-v3"
	secretsSaltBytes               = 16
	secretsNonceBytes              = 12
	secretsKeyBytes                = 32
	secretsRecoveryKeyIDBytes      = 8 // 16 hex chars
	secretsRecoveryHTTPTimeout     = 8 * time.Second
	minVaultPasswordLen            = 6
	maxSecretNameLen               = 128
	defaultSecretsPBKDF2Iterations = 600_000
	maxSecretsPBKDF2Iterations     = 10_000_000

	vaultHandoffFlag       = "--vault-handoff-stdin"
	vaultHandoffWrapPrefix = "INDWRAP1:"
	vaultHandoffSealEnv    = "INDIRECT_VAULT_HANDOFF_SEAL"
	vaultHandoffWrapAAD    = "indirect-vault-handoff-v1"

	secretsTransportMaxEntries = 32
	secretsTransportTTL        = 10 * time.Minute
	secretsTransportKDFPrefix  = "indirect-secrets-transport-v1:"
	secretsTransportAADPrefix  = "indirect-secrets-rpc-v1:"
)

// secretsPBKDF2IterationsOverride allows unit tests to lower the PBKDF2-SHA256
// iteration count for speed while production always uses 600,000.
var secretsPBKDF2IterationsOverride atomic.Int64

// SecretEntry is one user-configured secret in the encrypted vault.
type SecretEntry struct {
	Name  string `json:"name"`
	Value string `json:"value"`
	Ask   bool   `json:"ask"`
}

type secretsDiskEnvelope struct {
	Version    int    `json:"version"`
	KDF        string `json:"kdf"`
	Iterations int    `json:"iterations"`
	Salt       string `json:"salt"`
	Cipher     string `json:"cipher"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`

	// v3 Slot 1: DEK wrapped under PBKDF2-SHA256(password, salt, iterations).
	PWWrapNonce string `json:"pw_wrap_nonce,omitempty"`
	PWWrapCT    string `json:"pw_wrap_ct,omitempty"`

	// v3 Slot 2: DEK wrapped under a random 32-byte recovery key pushed ONLY to the gateway.
	RecoveryKeyID     string `json:"recovery_key_id,omitempty"`
	RecoveryWrapNonce string `json:"recovery_wrap_nonce,omitempty"`
	RecoveryWrapCT    string `json:"recovery_wrap_ct,omitempty"`
}

func envelopeHasRecoverySlot(env *secretsDiskEnvelope) bool {
	return env != nil &&
		env.Version == secretsVaultVersion &&
		strings.TrimSpace(env.RecoveryKeyID) != "" &&
		strings.TrimSpace(env.RecoveryWrapNonce) != "" &&
		strings.TrimSpace(env.RecoveryWrapCT) != ""
}

type secretsDiskPayload struct {
	Secrets []SecretEntry `json:"secrets"`
}

// secretsRecoveryClient pushes/deletes the split-trust Slot 2 recovery key on
// the gateway. The recovery key is NEVER written to daemon disk or logged.
type secretsRecoveryClient interface {
	PushRecoveryKey(ctx context.Context, keyID string, recoveryKeyB64 string) error
	DeleteRecoveryKey(ctx context.Context) error
}

type gatewayRecoveryClient struct {
	cfg *configCell
}

func newGatewayRecoveryClient(cfg *configCell) secretsRecoveryClient {
	if cfg == nil {
		return nil
	}
	return &gatewayRecoveryClient{cfg: cfg}
}

func (c *gatewayRecoveryClient) endpoint() (string, string, error) {
	if c == nil || c.cfg == nil {
		return "", "", errors.New("gateway config unavailable")
	}
	cfg := c.cfg.load()
	if cfg == nil || strings.TrimSpace(cfg.GatewayURL) == "" || strings.TrimSpace(cfg.DaemonToken) == "" {
		return "", "", errors.New("gateway recovery endpoint unconfigured")
	}
	base, err := gatewayHTTPBaseURL(cfg.GatewayURL)
	if err != nil {
		return "", "", err
	}
	return base + "/api/indirect-code/daemon/vault-recovery", cfg.DaemonToken, nil
}

func (c *gatewayRecoveryClient) PushRecoveryKey(ctx context.Context, keyID string, recoveryKeyB64 string) error {
	urlStr, token, err := c.endpoint()
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]string{
		"recoveryKey": recoveryKeyB64,
		"keyId":       keyID,
	})
	if err != nil {
		return err
	}
	defer clear(body)
	reqCtx, cancel := context.WithTimeout(ctx, secretsRecoveryHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut, urlStr, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: secretsRecoveryHTTPTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gateway vault-recovery returned status %d", resp.StatusCode)
	}
	return nil
}

func (c *gatewayRecoveryClient) DeleteRecoveryKey(ctx context.Context) error {
	urlStr, token, err := c.endpoint()
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, secretsRecoveryHTTPTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodDelete, urlStr, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: secretsRecoveryHTTPTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("gateway vault-recovery delete returned status %d", resp.StatusCode)
	}
	return nil
}

// secretsSnapshot is an immutable point-in-time view of the vault for lock-free
// reads on the hot tool-execution and prompt-preparation paths.
type secretsSnapshot struct {
	configured        bool
	locked            bool
	recoveryAvailable bool
	rev               uint64
	entries           []SecretEntry
	byName            map[string]SecretEntry
	redactOrdered     []SecretEntry // non-empty values sorted longest-first
}

type secretUnlockSnapshot struct {
	RequestID   string
	SessionID   string
	ToolName    string
	SecretNames []string
}

type secretUnlockWaiter struct {
	snap secretUnlockSnapshot
	ch   chan string // buffered(1): "unlocked" | "cancelled" | "reset"
}

// secretsStore owns the on-disk encrypted vault (<configDir>/secrets.json) and
// the in-memory unlocked state. Decrypted entries and the 32-byte vault DEK
// live ONLY in daemon RAM while unlocked and are never logged or persisted in
// plaintext.
type secretsStore struct {
	mu                sync.Mutex
	path              string
	configured        bool
	locked            bool
	version           int
	key               []byte // 32-byte DEK (v3) or password-derived key (legacy v2)
	salt              []byte
	iterations        int
	pwWrapNonce       []byte
	pwWrapCT          []byte
	recoveryKeyID     string
	recoveryWrapNonce []byte
	recoveryWrapCT    []byte
	recoveryAvailable bool
	recoveryClient    secretsRecoveryClient
	entries           []SecretEntry
	rev               uint64
	snap              atomic.Pointer[secretsSnapshot]

	waitersMu sync.Mutex
	waiters   map[string]*secretUnlockWaiter
}

func readSecretsEnvelopeRecoveryAvailable(path string) bool {
	if path == "" {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var env secretsDiskEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return false
	}
	return envelopeHasRecoverySlot(&env)
}

func newSecretsStore(configDir string) *secretsStore {
	s := &secretsStore{}
	if strings.TrimSpace(configDir) != "" {
		s.path = filepath.Join(configDir, secretsFileName)
		if st, err := os.Stat(s.path); err == nil && !st.IsDir() {
			s.configured = true
			s.locked = true
			s.recoveryAvailable = readSecretsEnvelopeRecoveryAvailable(s.path)
		}
	}
	s.publishLocked()
	return s
}

func (s *secretsStore) SetRecoveryClient(rc secretsRecoveryClient) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.recoveryClient = rc
	s.mu.Unlock()
}

func (s *secretsStore) ensureRecoveryClient(rc secretsRecoveryClient) {
	if s == nil || rc == nil {
		return
	}
	s.mu.Lock()
	if s.recoveryClient == nil {
		s.recoveryClient = rc
	}
	s.mu.Unlock()
}

func (s *secretsStore) publishLocked() {
	s.rev++
	snap := &secretsSnapshot{
		configured:        s.configured,
		locked:            s.locked,
		recoveryAvailable: s.configured && s.recoveryAvailable,
		rev:               s.rev,
	}
	if s.configured && !s.locked && len(s.entries) > 0 {
		entries := make([]SecretEntry, len(s.entries))
		copy(entries, s.entries)
		byName := make(map[string]SecretEntry, len(entries))
		redact := make([]SecretEntry, 0, len(entries))
		for _, e := range entries {
			byName[e.Name] = e
			if e.Value != "" {
				redact = append(redact, e)
			}
		}
		sort.Slice(redact, func(i, j int) bool {
			if len(redact[i].Value) != len(redact[j].Value) {
				return len(redact[i].Value) > len(redact[j].Value)
			}
			return redact[i].Name < redact[j].Name
		})
		snap.entries = entries
		snap.byName = byName
		snap.redactOrdered = redact
	}
	s.snap.Store(snap)
}

func (s *secretsStore) snapshot() *secretsSnapshot {
	if s == nil {
		return nil
	}
	return s.snap.Load()
}

// Status returns vault lock status and active secret count (0 when locked or
// unconfigured). Safe for lock-free concurrent callers.
func (s *secretsStore) Status() (configured bool, locked bool, count int) {
	snap := s.snapshot()
	if snap == nil {
		return false, false, 0
	}
	return snap.configured, snap.locked, len(snap.entries)
}

// RecoveryAvailable reports whether the configured vault has a gateway account
// recovery slot (true even while locked). Safe for lock-free concurrent callers.
func (s *secretsStore) RecoveryAvailable() bool {
	snap := s.snapshot()
	return snap != nil && snap.configured && snap.recoveryAvailable
}

// Revision returns a monotonic revision incremented on every vault state/content
// change (setup, unlock, lock, edit, reset, recovery) so other browser tabs
// reconcile even when secret count stays unchanged.
func (s *secretsStore) Revision() uint64 {
	snap := s.snapshot()
	if snap == nil {
		return 0
	}
	return snap.rev
}

// Count returns the number of active unlocked secrets (0 when locked or unconfigured).
func (s *secretsStore) Count() int {
	snap := s.snapshot()
	if snap == nil {
		return 0
	}
	return len(snap.entries)
}

// IsLocked reports whether the vault is configured on disk and currently locked.
func (s *secretsStore) IsLocked() bool {
	snap := s.snapshot()
	return snap != nil && snap.configured && snap.locked
}

// State returns vault status and a defensive copy of entries (non-nil empty
// slice when unlocked with 0 secrets; nil when locked or unconfigured).
func (s *secretsStore) State() (configured bool, locked bool, entries []SecretEntry) {
	snap := s.snapshot()
	if snap == nil {
		return false, false, nil
	}
	if !snap.configured || snap.locked {
		return snap.configured, snap.locked, nil
	}
	out := make([]SecretEntry, len(snap.entries))
	copy(out, snap.entries)
	return true, false, out
}

func (s *secretsStore) zeroSecretsLocked() {
	if len(s.key) > 0 {
		clear(s.key)
		s.key = nil
	}
	if len(s.salt) > 0 {
		clear(s.salt)
		s.salt = nil
	}
	if len(s.pwWrapNonce) > 0 {
		clear(s.pwWrapNonce)
		s.pwWrapNonce = nil
	}
	if len(s.pwWrapCT) > 0 {
		clear(s.pwWrapCT)
		s.pwWrapCT = nil
	}
	s.recoveryKeyID = ""
	if len(s.recoveryWrapNonce) > 0 {
		clear(s.recoveryWrapNonce)
		s.recoveryWrapNonce = nil
	}
	if len(s.recoveryWrapCT) > 0 {
		clear(s.recoveryWrapCT)
		s.recoveryWrapCT = nil
	}
	s.version = 0
	s.iterations = 0
	for i := range s.entries {
		s.entries[i] = SecretEntry{}
	}
	s.entries = nil
}

func currentSecretsIterations() int {
	if v := int(secretsPBKDF2IterationsOverride.Load()); v > 0 && v <= maxSecretsPBKDF2Iterations {
		return v
	}
	return defaultSecretsPBKDF2Iterations
}

// NormalizeSecretName enforces strict ASCII-only SCREAMING_SNAKE_CASE secret
// names. Non-ASCII characters (accents, Unicode, emojis), control characters,
// disallowed punctuation, empty names, leading digits, and names exceeding 128
// characters are rejected with clear error messages.
func NormalizeSecretName(raw string) (string, error) {
	s := strings.Trim(raw, " \t\r\n")
	if s == "" {
		return "", errors.New("secret name cannot be empty")
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b >= 0x80 || b < 0x20 || b == 0x7f {
			return "", errors.New("secret name must use ASCII characters only (no accents or special Unicode)")
		}
		isLetter := (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
		isDigit := b >= '0' && b <= '9'
		isSep := b == '_' || b == '-' || b == '.' || b == ' '
		if !isLetter && !isDigit && !isSep {
			return "", fmt.Errorf("secret name contains unsupported character %q (use ASCII letters, digits, _, -, ., or space)", b)
		}
	}

	var b strings.Builder
	b.Grow(len(s) + 8)
	lastUnderscore := true // suppresses leading underscores
	writeUnderscore := func() {
		if !lastUnderscore {
			b.WriteByte('_')
			lastUnderscore = true
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '_' || c == '-' || c == '.' || c == ' ' {
			writeUnderscore()
			continue
		}
		isUpper := c >= 'A' && c <= 'Z'
		isLower := c >= 'a' && c <= 'z'
		if isUpper && i > 0 {
			prev := s[i-1]
			prevLower := prev >= 'a' && prev <= 'z'
			prevDigit := prev >= '0' && prev <= '9'
			prevUpper := prev >= 'A' && prev <= 'Z'
			nextLower := i+1 < len(s) && s[i+1] >= 'a' && s[i+1] <= 'z'
			if prevLower || prevDigit || (prevUpper && nextLower) {
				writeUnderscore()
			}
		}
		if isLower {
			c -= 'a' - 'A'
		}
		b.WriteByte(c)
		lastUnderscore = false
	}

	norm := strings.Trim(b.String(), "_")
	if norm == "" {
		return "", errors.New("secret name cannot be empty")
	}
	if norm[0] < 'A' || norm[0] > 'Z' {
		return "", errors.New("secret name must start with an ASCII letter (A-Z)")
	}
	if len(norm) > maxSecretNameLen {
		return "", fmt.Errorf("secret name exceeds maximum length of %d characters", maxSecretNameLen)
	}
	for i := 0; i < len(norm); i++ {
		c := norm[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return "", errors.New("secret name must match ^[A-Z][A-Z0-9_]*$")
		}
	}
	return norm, nil
}

func validateAndNormalizeSecrets(raw []SecretEntry) ([]SecretEntry, error) {
	out := make([]SecretEntry, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		norm, err := NormalizeSecretName(entry.Name)
		if err != nil {
			return nil, fmt.Errorf("invalid secret name %q: %w", entry.Name, err)
		}
		if _, dup := seen[norm]; dup {
			return nil, fmt.Errorf("duplicate secret name %q", norm)
		}
		seen[norm] = struct{}{}
		out = append(out, SecretEntry{
			Name:  norm,
			Value: entry.Value,
			Ask:   entry.Ask,
		})
	}
	return out, nil
}

func wrapVaultDEK(kek, dek []byte, aad string) (nonce, ct []byte, err error) {
	if len(kek) != secretsKeyBytes || len(dek) != secretsKeyBytes {
		return nil, nil, errors.New("invalid vault wrapping key length")
	}
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, secretsNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	ct = gcm.Seal(nil, nonce, dek, []byte(aad))
	return nonce, ct, nil
}

func unwrapVaultDEK(kek, nonce, ct []byte, aad string) ([]byte, error) {
	if len(kek) != secretsKeyBytes || len(nonce) != secretsNonceBytes || len(ct) == 0 {
		return nil, errors.New("invalid vault wrap parameters")
	}
	block, err := aes.NewCipher(kek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	dek, err := gcm.Open(nil, nonce, ct, []byte(aad))
	if err != nil || len(dek) != secretsKeyBytes {
		clear(dek)
		return nil, errors.New("vault key unwrap failed")
	}
	return dek, nil
}

func sealVaultPayload(dek []byte, entries []SecretEntry, aad string) (nonce, ct []byte, err error) {
	if len(dek) != secretsKeyBytes {
		return nil, nil, errors.New("invalid vault key length")
	}
	payloadList := entries
	if payloadList == nil {
		payloadList = []SecretEntry{}
	}
	plain, err := json.Marshal(secretsDiskPayload{Secrets: payloadList})
	if err != nil {
		return nil, nil, err
	}
	defer clear(plain)

	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, err
	}
	nonce = make([]byte, secretsNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return nil, nil, err
	}
	ct = gcm.Seal(nil, nonce, plain, []byte(aad))
	return nonce, ct, nil
}

func openVaultPayload(dek, nonce, ct []byte, aad string) ([]SecretEntry, error) {
	if len(dek) != secretsKeyBytes || len(nonce) != secretsNonceBytes || len(ct) == 0 {
		return nil, errors.New("invalid vault payload parameters")
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, nonce, ct, []byte(aad))
	if err != nil {
		return nil, err
	}
	defer clear(plain)

	var payload secretsDiskPayload
	if err := json.Unmarshal(plain, &payload); err != nil {
		return nil, errors.New("secrets vault payload is corrupted")
	}
	norm, err := validateAndNormalizeSecrets(payload.Secrets)
	if err != nil {
		return nil, fmt.Errorf("secrets vault contains invalid entries: %w", err)
	}
	return norm, nil
}

func marshalV2Envelope(key, salt []byte, iterations int, entries []SecretEntry) ([]byte, error) {
	if len(salt) != secretsSaltBytes {
		return nil, errors.New("invalid vault salt length")
	}
	nonce, ciphertext, err := sealVaultPayload(key, entries, secretsVaultLegacyAAD)
	if err != nil {
		return nil, err
	}
	env := secretsDiskEnvelope{
		Version:    secretsVaultLegacyVersion,
		KDF:        secretsVaultKDF,
		Iterations: iterations,
		Salt:       base64.StdEncoding.EncodeToString(salt),
		Cipher:     secretsVaultCipher,
		Nonce:      base64.StdEncoding.EncodeToString(nonce),
		Ciphertext: base64.StdEncoding.EncodeToString(ciphertext),
	}
	return json.MarshalIndent(env, "", "  ")
}

func marshalV3Envelope(dek, salt []byte, iterations int, pwNonce, pwCT []byte, recID string, recNonce, recCT []byte, entries []SecretEntry) ([]byte, error) {
	if len(salt) != secretsSaltBytes {
		return nil, errors.New("invalid vault salt length")
	}
	if len(pwNonce) != secretsNonceBytes || len(pwCT) == 0 {
		return nil, errors.New("invalid vault password wrap slot")
	}
	nonce, ciphertext, err := sealVaultPayload(dek, entries, secretsVaultAAD)
	if err != nil {
		return nil, err
	}
	env := secretsDiskEnvelope{
		Version:     secretsVaultVersion,
		KDF:         secretsVaultKDF,
		Iterations:  iterations,
		Salt:        base64.StdEncoding.EncodeToString(salt),
		Cipher:      secretsVaultCipher,
		Nonce:       base64.StdEncoding.EncodeToString(nonce),
		Ciphertext:  base64.StdEncoding.EncodeToString(ciphertext),
		PWWrapNonce: base64.StdEncoding.EncodeToString(pwNonce),
		PWWrapCT:    base64.StdEncoding.EncodeToString(pwCT),
	}
	if recID != "" && len(recNonce) == secretsNonceBytes && len(recCT) > 0 {
		env.RecoveryKeyID = recID
		env.RecoveryWrapNonce = base64.StdEncoding.EncodeToString(recNonce)
		env.RecoveryWrapCT = base64.StdEncoding.EncodeToString(recCT)
	}
	return json.MarshalIndent(env, "", "  ")
}

// provisionRecoverySlot generates a fresh 32-byte recovery key + 16-hex key ID,
// wraps dek under it (AAD="indirect-vault-dek-recovery-v3"), pushes the raw
// recovery key ONLY to the gateway, and zeroes the recovery key immediately.
// Returns ok=false gracefully when no gateway client is configured or reachable.
func provisionRecoverySlot(ctx context.Context, rc secretsRecoveryClient, dek []byte) (keyID string, wrapNonce, wrapCT []byte, ok bool) {
	if rc == nil || len(dek) != secretsKeyBytes {
		return "", nil, nil, false
	}
	recKey := make([]byte, secretsKeyBytes)
	if _, err := rand.Read(recKey); err != nil {
		return "", nil, nil, false
	}
	defer clear(recKey)

	var idBytes [secretsRecoveryKeyIDBytes]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", nil, nil, false
	}
	keyID = hex.EncodeToString(idBytes[:])

	wrapNonce, wrapCT, err := wrapVaultDEK(recKey, dek, secretsVaultRecoveryWrapAAD)
	if err != nil {
		return "", nil, nil, false
	}
	recKeyB64 := base64.StdEncoding.EncodeToString(recKey)
	if err := rc.PushRecoveryKey(ctx, keyID, recKeyB64); err != nil {
		clear(wrapNonce)
		clear(wrapCT)
		return "", nil, nil, false
	}
	return keyID, wrapNonce, wrapCT, true
}

type decodedVaultState struct {
	version           int
	entries           []SecretEntry
	key               []byte
	salt              []byte
	iterations        int
	pwWrapNonce       []byte
	pwWrapCT          []byte
	recoveryKeyID     string
	recoveryWrapNonce []byte
	recoveryWrapCT    []byte
	recoveryAvailable bool
}

func (d *decodedVaultState) clearSensitive() {
	if d == nil {
		return
	}
	clear(d.key)
	clear(d.salt)
	clear(d.pwWrapNonce)
	clear(d.pwWrapCT)
	clear(d.recoveryWrapNonce)
	clear(d.recoveryWrapCT)
}

func decodeV3SlotMetadata(env *secretsDiskEnvelope) (pwNonce, pwCT []byte, recID string, recNonce, recCT []byte, hasRec bool, err error) {
	pwNonce, err = base64.StdEncoding.DecodeString(env.PWWrapNonce)
	if err != nil || len(pwNonce) != secretsNonceBytes {
		return nil, nil, "", nil, nil, false, errors.New("invalid secrets vault password slot nonce")
	}
	pwCT, err = base64.StdEncoding.DecodeString(env.PWWrapCT)
	if err != nil || len(pwCT) == 0 {
		return nil, nil, "", nil, nil, false, errors.New("invalid secrets vault password slot ciphertext")
	}
	if envelopeHasRecoverySlot(env) {
		rn, rerr := base64.StdEncoding.DecodeString(env.RecoveryWrapNonce)
		rct, rctErr := base64.StdEncoding.DecodeString(env.RecoveryWrapCT)
		if rerr == nil && len(rn) == secretsNonceBytes && rctErr == nil && len(rct) > 0 {
			recID = strings.TrimSpace(env.RecoveryKeyID)
			recNonce = rn
			recCT = rct
			hasRec = true
		}
	}
	return pwNonce, pwCT, recID, recNonce, recCT, hasRec, nil
}

func decryptSecretsEnvelope(raw []byte, password string) (*decodedVaultState, error) {
	var env secretsDiskEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, errors.New("secrets vault file is corrupted")
	}
	if (env.Version != secretsVaultVersion && env.Version != secretsVaultLegacyVersion) ||
		env.KDF != secretsVaultKDF || env.Cipher != secretsVaultCipher {
		return nil, errors.New("unsupported secrets vault format")
	}
	if env.Iterations < 1 || env.Iterations > maxSecretsPBKDF2Iterations {
		return nil, errors.New("invalid secrets vault KDF parameters")
	}
	salt, err := base64.StdEncoding.DecodeString(env.Salt)
	if err != nil || len(salt) != secretsSaltBytes {
		return nil, errors.New("invalid secrets vault salt")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil || len(nonce) != secretsNonceBytes {
		return nil, errors.New("invalid secrets vault nonce")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil || len(ciphertext) == 0 {
		return nil, errors.New("invalid secrets vault ciphertext")
	}

	derivedKey, err := pbkdf2.Key(sha256.New, password, salt, env.Iterations, secretsKeyBytes)
	if err != nil {
		clear(salt)
		return nil, fmt.Errorf("vault key derivation failed: %w", err)
	}

	if env.Version == secretsVaultLegacyVersion {
		entries, err := openVaultPayload(derivedKey, nonce, ciphertext, secretsVaultLegacyAAD)
		if err != nil {
			clear(derivedKey)
			clear(salt)
			if strings.Contains(err.Error(), "secrets vault") {
				return nil, err
			}
			return nil, errors.New("Incorrect vault password")
		}
		return &decodedVaultState{
			version:    secretsVaultLegacyVersion,
			entries:    entries,
			key:        derivedKey,
			salt:       salt,
			iterations: env.Iterations,
		}, nil
	}

	// v3 multi-slot envelope: derivedKey is userKEK that unwraps DEK from Slot 1.
	defer clear(derivedKey)
	pwNonce, pwCT, recID, recNonce, recCT, hasRec, err := decodeV3SlotMetadata(&env)
	if err != nil {
		clear(salt)
		return nil, err
	}
	dek, err := unwrapVaultDEK(derivedKey, pwNonce, pwCT, secretsVaultPWWrapAAD)
	if err != nil {
		clear(salt)
		clear(pwNonce)
		clear(pwCT)
		clear(recNonce)
		clear(recCT)
		return nil, errors.New("Incorrect vault password")
	}
	entries, err := openVaultPayload(dek, nonce, ciphertext, secretsVaultAAD)
	if err != nil {
		clear(dek)
		clear(salt)
		clear(pwNonce)
		clear(pwCT)
		clear(recNonce)
		clear(recCT)
		if strings.Contains(err.Error(), "secrets vault") {
			return nil, err
		}
		return nil, errors.New("secrets vault payload is corrupted")
	}
	return &decodedVaultState{
		version:           secretsVaultVersion,
		entries:           entries,
		key:               dek,
		salt:              salt,
		iterations:        env.Iterations,
		pwWrapNonce:       pwNonce,
		pwWrapCT:          pwCT,
		recoveryKeyID:     recID,
		recoveryWrapNonce: recNonce,
		recoveryWrapCT:    recCT,
		recoveryAvailable: hasRec,
	}, nil
}

func writeSecretsFileAtomic(path string, data []byte) error {
	if path == "" {
		return errors.New("secrets vault path unavailable")
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".secrets-*")
	if err != nil {
		return err
	}
	tmpPath := f.Name()
	defer os.Remove(tmpPath)
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return err
		}
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := durable.Rename(tmpPath, path); err != nil {
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func (s *secretsStore) applyUnlockedStateLocked(st *decodedVaultState) {
	s.zeroSecretsLocked()
	s.configured = true
	s.locked = false
	s.version = st.version
	s.key = st.key
	s.salt = st.salt
	s.iterations = st.iterations
	s.pwWrapNonce = st.pwWrapNonce
	s.pwWrapCT = st.pwWrapCT
	s.recoveryKeyID = st.recoveryKeyID
	s.recoveryWrapNonce = st.recoveryWrapNonce
	s.recoveryWrapCT = st.recoveryWrapCT
	s.recoveryAvailable = st.recoveryAvailable
	s.entries = st.entries
	s.publishLocked()
}

// provisionAndCommitRecoverySlot pushes a fresh Slot 2 recovery key to the
// gateway WITHOUT holding s.mu, then atomically re-persists secrets.json with
// the new Slot 2 if the vault is still unlocked on the same DEK.
func (s *secretsStore) provisionAndCommitRecoverySlot(dekCopy []byte) {
	defer clear(dekCopy)
	s.mu.Lock()
	rc := s.recoveryClient
	s.mu.Unlock()
	if rc == nil || len(dekCopy) != secretsKeyBytes {
		return
	}
	rotID, rotNonce, rotCT, ok := provisionRecoverySlot(context.Background(), rc, dekCopy)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.configured || s.locked || s.version != secretsVaultVersion || !bytes.Equal(s.key, dekCopy) {
		clear(rotNonce)
		clear(rotCT)
		return
	}
	encoded, err := marshalV3Envelope(s.key, s.salt, s.iterations, s.pwWrapNonce, s.pwWrapCT, rotID, rotNonce, rotCT, s.entries)
	if err != nil {
		clear(rotNonce)
		clear(rotCT)
		return
	}
	if err := writeSecretsFileAtomic(s.path, encoded); err != nil {
		clear(rotNonce)
		clear(rotCT)
		return
	}
	clear(s.recoveryWrapNonce)
	clear(s.recoveryWrapCT)
	s.recoveryKeyID = rotID
	s.recoveryWrapNonce = rotNonce
	s.recoveryWrapCT = rotCT
	s.recoveryAvailable = true
	s.publishLocked()
}

// Setup initializes a new encrypted empty v3 vault with a random 32-byte DEK,
// wraps DEK under password (Slot 1) and best-effort gateway recovery key
// (Slot 2), and leaves the vault unlocked in RAM. Fails if a vault already
// exists on disk.
func (s *secretsStore) Setup(password string) ([]SecretEntry, error) {
	if s == nil || s.path == "" {
		return nil, errors.New("secrets store unavailable")
	}
	if utf8.RuneCountInString(password) < minVaultPasswordLen {
		return nil, fmt.Errorf("Vault password must be at least %d characters", minVaultPasswordLen)
	}
	s.mu.Lock()
	muHeld := true
	defer func() {
		if muHeld {
			s.mu.Unlock()
		}
	}()

	if s.configured {
		return nil, errors.New("Secrets vault is already configured")
	}
	if st, err := os.Stat(s.path); err == nil && !st.IsDir() {
		s.configured = true
		s.locked = true
		s.recoveryAvailable = readSecretsEnvelopeRecoveryAvailable(s.path)
		s.publishLocked()
		return nil, errors.New("Secrets vault is already configured")
	}

	dek := make([]byte, secretsKeyBytes)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	salt := make([]byte, secretsSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		clear(dek)
		return nil, err
	}
	iters := currentSecretsIterations()
	userKEK, err := pbkdf2.Key(sha256.New, password, salt, iters, secretsKeyBytes)
	if err != nil {
		clear(dek)
		clear(salt)
		return nil, err
	}
	pwNonce, pwCT, err := wrapVaultDEK(userKEK, dek, secretsVaultPWWrapAAD)
	clear(userKEK)
	if err != nil {
		clear(dek)
		clear(salt)
		return nil, err
	}

	encoded, err := marshalV3Envelope(dek, salt, iters, pwNonce, pwCT, "", nil, nil, []SecretEntry{})
	if err != nil {
		clear(dek)
		clear(salt)
		clear(pwNonce)
		clear(pwCT)
		return nil, err
	}
	if err := writeSecretsFileAtomic(s.path, encoded); err != nil {
		clear(dek)
		clear(salt)
		clear(pwNonce)
		clear(pwCT)
		return nil, err
	}
	dekCopy := append([]byte(nil), dek...)
	s.applyUnlockedStateLocked(&decodedVaultState{
		version:           secretsVaultVersion,
		entries:           []SecretEntry{},
		key:               dek,
		salt:              salt,
		iterations:        iters,
		pwWrapNonce:       pwNonce,
		pwWrapCT:          pwCT,
		recoveryAvailable: false,
	})
	muHeld = false
	s.mu.Unlock()

	s.provisionAndCommitRecoverySlot(dekCopy)
	return []SecretEntry{}, nil
}

// Unlock verifies and decrypts the on-disk vault into RAM (supports v3 and
// backwards-compatible v2 envelopes).
func (s *secretsStore) Unlock(password string) ([]SecretEntry, error) {
	if s == nil || s.path == "" {
		return nil, errors.New("secrets store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.zeroSecretsLocked()
			s.configured = false
			s.locked = false
			s.recoveryAvailable = false
			s.publishLocked()
			return nil, errors.New("Secrets vault is not configured")
		}
		return nil, err
	}
	decoded, err := decryptSecretsEnvelope(raw, password)
	if err != nil {
		return nil, err
	}
	s.applyUnlockedStateLocked(decoded)
	out := make([]SecretEntry, len(decoded.entries))
	copy(out, decoded.entries)
	return out, nil
}

// ExportKeyForUpdate returns a fresh 32-byte copy of the vault DEK (or legacy
// v2 key) ONLY when the vault is configured and currently unlocked. Callers
// MUST clear() the returned slice immediately after wrapping/forwarding it.
func (s *secretsStore) ExportKeyForUpdate() []byte {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.configured || s.locked || len(s.key) != secretsKeyBytes {
		return nil
	}
	cp := make([]byte, secretsKeyBytes)
	copy(cp, s.key)
	return cp
}

// UnlockWithKey decrypts the on-disk vault directly using a 32-byte vault DEK
// (v3) or derived key (legacy v2) received over the split-channel update
// handoff. Verifies the AES-GCM authentication tag and schema, loads entries
// into RAM, zeroes temp buffers, and emits ZERO logs.
func (s *secretsStore) UnlockWithKey(key []byte) error {
	if s == nil || s.path == "" || len(key) != secretsKeyBytes {
		return errors.New("invalid vault handoff key")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	var env secretsDiskEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return errors.New("corrupted vault envelope")
	}
	if (env.Version != secretsVaultVersion && env.Version != secretsVaultLegacyVersion) ||
		env.KDF != secretsVaultKDF || env.Cipher != secretsVaultCipher {
		return errors.New("unsupported vault format")
	}
	if env.Iterations < 1 || env.Iterations > maxSecretsPBKDF2Iterations {
		return errors.New("invalid vault KDF parameters")
	}
	salt, err := base64.StdEncoding.DecodeString(env.Salt)
	if err != nil || len(salt) != secretsSaltBytes {
		return errors.New("invalid vault salt")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil || len(nonce) != secretsNonceBytes {
		return errors.New("invalid vault nonce")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil || len(ciphertext) == 0 {
		return errors.New("invalid vault ciphertext")
	}

	aad := secretsVaultAAD
	var pwNonce, pwCT []byte
	var recID string
	var recNonce, recCT []byte
	var hasRec bool
	if env.Version == secretsVaultLegacyVersion {
		aad = secretsVaultLegacyAAD
	} else {
		pwNonce, pwCT, recID, recNonce, recCT, hasRec, err = decodeV3SlotMetadata(&env)
		if err != nil {
			clear(salt)
			return err
		}
	}

	norm, err := openVaultPayload(key, nonce, ciphertext, aad)
	if err != nil {
		clear(salt)
		clear(pwNonce)
		clear(pwCT)
		clear(recNonce)
		clear(recCT)
		return errors.New("vault key verification failed")
	}
	keyCopy := make([]byte, secretsKeyBytes)
	copy(keyCopy, key)
	s.applyUnlockedStateLocked(&decodedVaultState{
		version:           env.Version,
		entries:           norm,
		key:               keyCopy,
		salt:              salt,
		iterations:        env.Iterations,
		pwWrapNonce:       pwNonce,
		pwWrapCT:          pwCT,
		recoveryKeyID:     recID,
		recoveryWrapNonce: recNonce,
		recoveryWrapCT:    recCT,
		recoveryAvailable: hasRec,
	})
	return nil
}

// RegisterUnlockWaiter registers a mid-turn tool waiter when the vault is
// locked. If the vault was already unlocked concurrently before registration,
// returns ("", prefilledUnlockedCh, noop) with zero lost-wakeup race.
func (s *secretsStore) RegisterUnlockWaiter(sessionID, toolName string, secretNames []string) (string, <-chan string, func()) {
	ch := make(chan string, 1)
	if s == nil {
		ch <- "cancelled"
		return "", ch, func() {}
	}
	s.waitersMu.Lock()
	if !s.IsLocked() {
		s.waitersMu.Unlock()
		ch <- "unlocked"
		return "", ch, func() {}
	}
	reqID := "su_" + randomID8()
	namesCopy := append([]string(nil), secretNames...)
	w := &secretUnlockWaiter{
		snap: secretUnlockSnapshot{
			RequestID:   reqID,
			SessionID:   sessionID,
			ToolName:    toolName,
			SecretNames: namesCopy,
		},
		ch: ch,
	}
	if s.waiters == nil {
		s.waiters = make(map[string]*secretUnlockWaiter)
	}
	s.waiters[reqID] = w
	s.waitersMu.Unlock()

	cleanup := func() {
		s.waitersMu.Lock()
		delete(s.waiters, reqID)
		s.waitersMu.Unlock()
	}
	return reqID, ch, cleanup
}

// PendingUnlocksForSession returns active mid-turn tool unlock requests for
// sessionID so get_session can re-emit secrets_unlock_required after a reload.
func (s *secretsStore) PendingUnlocksForSession(sessionID string) []secretUnlockSnapshot {
	if s == nil || sessionID == "" {
		return nil
	}
	s.waitersMu.Lock()
	defer s.waitersMu.Unlock()
	var out []secretUnlockSnapshot
	for _, w := range s.waiters {
		if w.snap.SessionID == sessionID {
			cp := w.snap
			cp.SecretNames = append([]string(nil), w.snap.SecretNames...)
			out = append(out, cp)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RequestID < out[j].RequestID })
	return out
}

// WakeAllWaiters wakes and removes all pending mid-turn unlock waiters with
// outcome ("unlocked" or "reset") and returns their snapshots for WS emission.
func (s *secretsStore) WakeAllWaiters(outcome string) []secretUnlockSnapshot {
	if s == nil {
		return nil
	}
	s.waitersMu.Lock()
	if len(s.waiters) == 0 {
		s.waitersMu.Unlock()
		return nil
	}
	out := make([]secretUnlockSnapshot, 0, len(s.waiters))
	for id, w := range s.waiters {
		delete(s.waiters, id)
		cp := w.snap
		cp.SecretNames = append([]string(nil), w.snap.SecretNames...)
		out = append(out, cp)
		select {
		case w.ch <- outcome:
		default:
		}
	}
	s.waitersMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].RequestID < out[j].RequestID })
	return out
}

// CancelUnlockWaiters cancels pending mid-turn unlock waiter(s) matching
// requestID (if set), sessionID (if set), or all waiters (if both empty).
func (s *secretsStore) CancelUnlockWaiters(requestID, sessionID string) []secretUnlockSnapshot {
	if s == nil {
		return nil
	}
	s.waitersMu.Lock()
	if len(s.waiters) == 0 {
		s.waitersMu.Unlock()
		return nil
	}
	var out []secretUnlockSnapshot
	for id, w := range s.waiters {
		match := false
		switch {
		case requestID != "":
			match = id == requestID
		case sessionID != "":
			match = w.snap.SessionID == sessionID
		default:
			match = true
		}
		if !match {
			continue
		}
		delete(s.waiters, id)
		cp := w.snap
		cp.SecretNames = append([]string(nil), w.snap.SecretNames...)
		out = append(out, cp)
		select {
		case w.ch <- "cancelled":
		default:
		}
	}
	s.waitersMu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].RequestID < out[j].RequestID })
	return out
}

// Lock zeroes the DEK and decrypted secrets in RAM and marks the vault locked
// while preserving recoveryAvailable so the UI can offer account recovery.
func (s *secretsStore) Lock() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.zeroSecretsLocked()
	if s.configured {
		s.locked = true
	} else if s.path != "" {
		if st, err := os.Stat(s.path); err == nil && !st.IsDir() {
			s.configured = true
			s.locked = true
			s.recoveryAvailable = readSecretsEnvelopeRecoveryAvailable(s.path)
		}
	}
	s.publishLocked()
}

// ChangePassword verifies currentPassword against the disk vault, re-wraps the
// vault DEK in Slot 1 under newPassword + fresh salt/nonce (preserving Slot 2
// intact, or upgrading legacy v2 vaults to v3), and keeps the vault unlocked.
func (s *secretsStore) ChangePassword(currentPassword, newPassword string) ([]SecretEntry, error) {
	if s == nil || s.path == "" {
		return nil, errors.New("secrets store unavailable")
	}
	if utf8.RuneCountInString(newPassword) < minVaultPasswordLen {
		return nil, fmt.Errorf("New vault password must be at least %d characters", minVaultPasswordLen)
	}
	s.mu.Lock()
	muHeld := true
	defer func() {
		if muHeld {
			s.mu.Unlock()
		}
	}()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.zeroSecretsLocked()
			s.configured = false
			s.locked = false
			s.recoveryAvailable = false
			s.publishLocked()
			return nil, errors.New("Secrets vault is not configured")
		}
		return nil, err
	}
	decoded, err := decryptSecretsEnvelope(raw, currentPassword)
	if err != nil {
		return nil, err
	}

	var dek []byte
	recID := decoded.recoveryKeyID
	recNonce := decoded.recoveryWrapNonce
	recCT := decoded.recoveryWrapCT
	hasRec := decoded.recoveryAvailable
	upgradedFromLegacy := false
	if decoded.version == secretsVaultVersion {
		dek = decoded.key
		decoded.key = nil
		// Keep Slot 2 intact; clear only obsolete Slot 1 buffers.
		clear(decoded.salt)
		clear(decoded.pwWrapNonce)
		clear(decoded.pwWrapCT)
	} else {
		// Upgrade legacy v2 vault to v3 with a fresh random DEK + best-effort Slot 2
		// provisioned outside s.mu after committing Slot 1.
		decoded.clearSensitive()
		dek = make([]byte, secretsKeyBytes)
		if _, err := rand.Read(dek); err != nil {
			return nil, err
		}
		recID = ""
		recNonce = nil
		recCT = nil
		hasRec = false
		upgradedFromLegacy = true
	}

	newSalt := make([]byte, secretsSaltBytes)
	if _, err := rand.Read(newSalt); err != nil {
		clear(dek)
		clear(recNonce)
		clear(recCT)
		return nil, err
	}
	iters := currentSecretsIterations()
	newUserKEK, err := pbkdf2.Key(sha256.New, newPassword, newSalt, iters, secretsKeyBytes)
	if err != nil {
		clear(dek)
		clear(newSalt)
		clear(recNonce)
		clear(recCT)
		return nil, err
	}
	newPWNonce, newPWCT, err := wrapVaultDEK(newUserKEK, dek, secretsVaultPWWrapAAD)
	clear(newUserKEK)
	if err != nil {
		clear(dek)
		clear(newSalt)
		clear(recNonce)
		clear(recCT)
		return nil, err
	}
	encoded, err := marshalV3Envelope(dek, newSalt, iters, newPWNonce, newPWCT, recID, recNonce, recCT, decoded.entries)
	if err != nil {
		clear(dek)
		clear(newSalt)
		clear(newPWNonce)
		clear(newPWCT)
		clear(recNonce)
		clear(recCT)
		return nil, err
	}
	if err := writeSecretsFileAtomic(s.path, encoded); err != nil {
		clear(dek)
		clear(newSalt)
		clear(newPWNonce)
		clear(newPWCT)
		clear(recNonce)
		clear(recCT)
		return nil, err
	}
	var dekCopy []byte
	if upgradedFromLegacy {
		dekCopy = append([]byte(nil), dek...)
	}
	s.applyUnlockedStateLocked(&decodedVaultState{
		version:           secretsVaultVersion,
		entries:           decoded.entries,
		key:               dek,
		salt:              newSalt,
		iterations:        iters,
		pwWrapNonce:       newPWNonce,
		pwWrapCT:          newPWCT,
		recoveryKeyID:     recID,
		recoveryWrapNonce: recNonce,
		recoveryWrapCT:    recCT,
		recoveryAvailable: hasRec,
	})
	out := make([]SecretEntry, len(decoded.entries))
	copy(out, decoded.entries)
	muHeld = false
	s.mu.Unlock()

	if upgradedFromLegacy {
		s.provisionAndCommitRecoverySlot(dekCopy)
	}
	return out, nil
}

// Recover unwraps the vault DEK from Slot 2 using the gateway-provided 32-byte
// recoveryKey (base64), decrypts all existing secrets without loss, re-wraps
// the DEK in Slot 1 under newPassword, rotates Slot 2 to a fresh recovery key
// pushed to the gateway, atomically writes secrets.json (0600), and leaves the
// vault unlocked in RAM.
func (s *secretsStore) Recover(recoveryKeyB64, newPassword string) ([]SecretEntry, error) {
	if s == nil || s.path == "" {
		return nil, errors.New("secrets store unavailable")
	}
	if utf8.RuneCountInString(newPassword) < minVaultPasswordLen {
		return nil, fmt.Errorf("New vault password must be at least %d characters", minVaultPasswordLen)
	}
	recKey, err := decodeBase64Flexible(recoveryKeyB64)
	if err != nil || len(recKey) != secretsKeyBytes {
		clear(recKey)
		return nil, errors.New("Invalid or expired recovery key")
	}
	defer clear(recKey)

	s.mu.Lock()
	muHeld := true
	defer func() {
		if muHeld {
			s.mu.Unlock()
		}
	}()

	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			s.zeroSecretsLocked()
			s.configured = false
			s.locked = false
			s.recoveryAvailable = false
			s.publishLocked()
			return nil, errors.New("Secrets vault is not configured")
		}
		return nil, err
	}
	var env secretsDiskEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, errors.New("secrets vault file is corrupted")
	}
	if env.Version != secretsVaultVersion || env.KDF != secretsVaultKDF || env.Cipher != secretsVaultCipher {
		return nil, errors.New("Account recovery is not available for this vault")
	}
	if !envelopeHasRecoverySlot(&env) {
		return nil, errors.New("Account recovery is not available for this vault")
	}
	nonce, err := base64.StdEncoding.DecodeString(env.Nonce)
	if err != nil || len(nonce) != secretsNonceBytes {
		return nil, errors.New("invalid secrets vault nonce")
	}
	ciphertext, err := base64.StdEncoding.DecodeString(env.Ciphertext)
	if err != nil || len(ciphertext) == 0 {
		return nil, errors.New("invalid secrets vault ciphertext")
	}
	oldRecNonce, err := base64.StdEncoding.DecodeString(env.RecoveryWrapNonce)
	if err != nil || len(oldRecNonce) != secretsNonceBytes {
		return nil, errors.New("Invalid or expired recovery key")
	}
	oldRecCT, err := base64.StdEncoding.DecodeString(env.RecoveryWrapCT)
	if err != nil || len(oldRecCT) == 0 {
		return nil, errors.New("Invalid or expired recovery key")
	}

	dek, err := unwrapVaultDEK(recKey, oldRecNonce, oldRecCT, secretsVaultRecoveryWrapAAD)
	if err != nil {
		return nil, errors.New("Invalid or expired recovery key")
	}
	entries, err := openVaultPayload(dek, nonce, ciphertext, secretsVaultAAD)
	if err != nil {
		clear(dek)
		return nil, errors.New("secrets vault payload is corrupted")
	}

	newSalt := make([]byte, secretsSaltBytes)
	if _, err := rand.Read(newSalt); err != nil {
		clear(dek)
		return nil, err
	}
	iters := currentSecretsIterations()
	newUserKEK, err := pbkdf2.Key(sha256.New, newPassword, newSalt, iters, secretsKeyBytes)
	if err != nil {
		clear(dek)
		clear(newSalt)
		return nil, err
	}
	newPWNonce, newPWCT, err := wrapVaultDEK(newUserKEK, dek, secretsVaultPWWrapAAD)
	clear(newUserKEK)
	if err != nil {
		clear(dek)
		clear(newSalt)
		return nil, err
	}

	// Commit the password-rewrapped v3 vault FIRST while preserving existing
	// Slot 2 so a disk failure or crash can never strand recovery behind a
	// rotated gateway key; rotate Slot 2 outside s.mu immediately afterward.
	oldRecID := strings.TrimSpace(env.RecoveryKeyID)
	encoded, err := marshalV3Envelope(dek, newSalt, iters, newPWNonce, newPWCT, oldRecID, oldRecNonce, oldRecCT, entries)
	if err != nil {
		clear(dek)
		clear(newSalt)
		clear(newPWNonce)
		clear(newPWCT)
		return nil, err
	}
	if err := writeSecretsFileAtomic(s.path, encoded); err != nil {
		clear(dek)
		clear(newSalt)
		clear(newPWNonce)
		clear(newPWCT)
		return nil, err
	}
	dekCopy := append([]byte(nil), dek...)
	s.applyUnlockedStateLocked(&decodedVaultState{
		version:           secretsVaultVersion,
		entries:           entries,
		key:               dek,
		salt:              newSalt,
		iterations:        iters,
		pwWrapNonce:       newPWNonce,
		pwWrapCT:          newPWCT,
		recoveryKeyID:     oldRecID,
		recoveryWrapNonce: oldRecNonce,
		recoveryWrapCT:    oldRecCT,
		recoveryAvailable: oldRecID != "",
	})
	out := make([]SecretEntry, len(entries))
	copy(out, entries)
	muHeld = false
	s.mu.Unlock()

	s.provisionAndCommitRecoverySlot(dekCopy)
	return out, nil
}

// Reset deletes the on-disk encrypted vault, zeroes all RAM state, and
// best-effort deletes the gateway recovery key.
func (s *secretsStore) Reset() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.path != "" {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			s.mu.Unlock()
			return err
		}
	}
	s.zeroSecretsLocked()
	s.configured = false
	s.locked = false
	s.recoveryAvailable = false
	s.publishLocked()
	rc := s.recoveryClient
	s.mu.Unlock()

	if rc != nil {
		_ = rc.DeleteRecoveryKey(context.Background())
	}
	return nil
}

// SetSecrets validates & normalizes entries, encrypts them with a fresh nonce
// under the vault DEK (preserving Slot 1 and Slot 2), atomically writes
// secrets.json (0600), and publishes the new snapshot. Requires the vault to
// be configured and unlocked.
func (s *secretsStore) SetSecrets(raw []SecretEntry) ([]SecretEntry, error) {
	if s == nil || s.path == "" {
		return nil, errors.New("secrets store unavailable")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.configured {
		return nil, errors.New("Secrets vault is not configured")
	}
	if s.locked || len(s.key) != secretsKeyBytes {
		return nil, errors.New("Secrets vault is locked")
	}
	normalized, err := validateAndNormalizeSecrets(raw)
	if err != nil {
		return nil, err
	}
	iters := s.iterations
	if iters < 1 {
		iters = currentSecretsIterations()
	}
	var encoded []byte
	if s.version == secretsVaultLegacyVersion {
		encoded, err = marshalV2Envelope(s.key, s.salt, iters, normalized)
	} else {
		encoded, err = marshalV3Envelope(s.key, s.salt, iters, s.pwWrapNonce, s.pwWrapCT, s.recoveryKeyID, s.recoveryWrapNonce, s.recoveryWrapCT, normalized)
	}
	if err != nil {
		return nil, err
	}
	if err := writeSecretsFileAtomic(s.path, encoded); err != nil {
		return nil, err
	}
	for i := range s.entries {
		s.entries[i] = SecretEntry{}
	}
	s.entries = normalized
	s.publishLocked()
	out := make([]SecretEntry, len(normalized))
	copy(out, normalized)
	return out, nil
}

// ---- Tool-Boundary Placeholder Substitution & Reverse Redaction ----

var (
	secretPlaceholderRe    = regexp.MustCompile(`\$\[SECRET:([A-Za-z0-9_]+)\]\$`)
	secretAnyPlaceholderRe = regexp.MustCompile(`\$\[SECRET:([A-Za-z][A-Za-z0-9_]{0,127})\]\$`)
)

// extractAnySecretPlaceholders detects any syntactically valid $[SECRET:NAME]$
// placeholders in text (used while the vault is locked so the daemon cannot
// inspect encrypted key names) and returns deduplicated key names in first-seen
// order.
func extractAnySecretPlaceholders(text string) []string {
	if !strings.Contains(text, "$[SECRET:") {
		return nil
	}
	matches := secretAnyPlaceholderRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		name := m[1]
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func formatSecretPlaceholder(name string) string {
	return "$[SECRET:" + name + "]$"
}

// isSecretSubstitutionExemptTool reports tools whose arguments are sent to an
// LLM, persisted directly into user-visible transcript/board/plan/widget state,
// or forwarded to another agent rather than executed locally against external
// systems. Keeping $[SECRET:NAME]$ verbatim in those arguments ensures raw
// secret values never leak into child prompts, swarm boards, summaries, todos,
// widgets, or final user responses — while allowing subagents and swarm workers
// to receive $[SECRET:NAME]$ and substitute it at their own tool boundary.
func isSecretSubstitutionExemptTool(toolName string) bool {
	switch toolName {
	case "finish_entire_request",
		"checkpoint",
		"message_user",
		"question",
		"todo",
		"goal",
		"explore",
		"inspect_images",
		"invoke_subagent",
		"send_message",
		"await_subagents",
		"manage_subagents",
		"swarm",
		"post_message",
		"read_board",
		"swarm_wait",
		"swarm_plan",
		"widget_set",
		"widget_edit",
		"widget_lint",
		"widget_read",
		"widget_list",
		"use_skill",
		"session_history",
		"bg_check",
		"bg_await",
		"bg_cancel":
		return true
	}
	return false
}

// substituteSecretsInString performs a single-pass substitution of exact
// $[SECRET:NAME]$ placeholders that exist in snap.byName. Single-pass matching
// guarantees a secret value containing another $[SECRET:...]$ string can never
// trigger second-order expansion.
func substituteSecretsInString(s string, snap *secretsSnapshot, matched map[string]SecretEntry, matchOrder *[]string) (string, bool) {
	if !strings.Contains(s, "$[SECRET:") {
		return s, false
	}
	changed := false
	out := secretPlaceholderRe.ReplaceAllStringFunc(s, func(full string) string {
		// full has shape "$[SECRET:<NAME>]$"
		name := full[len("$[SECRET:") : len(full)-len("]$")]
		sec, ok := snap.byName[name]
		if !ok {
			return full
		}
		changed = true
		if _, seen := matched[sec.Name]; !seen {
			matched[sec.Name] = sec
			*matchOrder = append(*matchOrder, sec.Name)
		}
		return sec.Value
	})
	return out, changed
}

func substituteSecretsInValue(v any, snap *secretsSnapshot, matched map[string]SecretEntry, matchOrder *[]string) (any, bool) {
	switch x := v.(type) {
	case string:
		return substituteSecretsInString(x, snap, matched, matchOrder)
	case []any:
		var out []any
		changed := false
		for i, elem := range x {
			nv, c := substituteSecretsInValue(elem, snap, matched, matchOrder)
			if c {
				if !changed {
					out = make([]any, len(x))
					copy(out, x)
					changed = true
				}
				out[i] = nv
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	case map[string]any:
		var out map[string]any
		changed := false
		for k, val := range x {
			nv, c := substituteSecretsInValue(val, snap, matched, matchOrder)
			if c {
				if !changed {
					out = make(map[string]any, len(x))
					for ok, ov := range x {
						out[ok] = ov
					}
					changed = true
				}
				out[k] = nv
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	default:
		return v, false
	}
}

// substituteSecretsInJSON recursively replaces existing $[SECRET:NAME]$
// placeholders inside JSON string values and returns valid re-marshaled JSON
// alongside the deduplicated list of matched secrets in deterministic order.
// When zero secrets exist or none match, returns the original args untouched.
func substituteSecretsInJSON(args json.RawMessage, snap *secretsSnapshot) (json.RawMessage, []SecretEntry, error) {
	if snap == nil || len(snap.entries) == 0 || len(args) == 0 || !bytes.Contains(args, []byte("$[SECRET:")) {
		return args, nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return args, nil, err
	}
	matched := make(map[string]SecretEntry)
	var matchOrder []string
	walked, changed := substituteSecretsInValue(parsed, snap, matched, &matchOrder)
	if !changed || len(matchOrder) == 0 {
		return args, nil, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(walked); err != nil {
		return args, nil, err
	}
	outBytes := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	outList := make([]SecretEntry, 0, len(matchOrder))
	for _, name := range matchOrder {
		outList = append(outList, matched[name])
	}
	return json.RawMessage(outBytes), outList, nil
}

type redactSegment struct {
	text     string
	redacted bool
}

// redactTextWithSnap replaces all non-empty secret values in s back to their
// $[SECRET:NAME]$ placeholders, longest value first, without allowing shorter
// secrets to re-match inside already-substituted placeholders.
func redactTextWithSnap(s string, snap *secretsSnapshot) string {
	if s == "" || snap == nil || len(snap.redactOrdered) == 0 {
		return s
	}
	// Zero-allocation fast path when no configured secret value occurs in s.
	firstMatch := -1
	for i, sec := range snap.redactOrdered {
		if strings.Contains(s, sec.Value) {
			firstMatch = i
			break
		}
	}
	if firstMatch < 0 {
		return s
	}
	// Single-secret fast path when this is the last entry in redactOrdered.
	if firstMatch == len(snap.redactOrdered)-1 {
		sec := snap.redactOrdered[firstMatch]
		return strings.ReplaceAll(s, sec.Value, formatSecretPlaceholder(sec.Name))
	}

	segs := []redactSegment{{text: s}}
	for _, sec := range snap.redactOrdered[firstMatch:] {
		val := sec.Value
		hasMatch := false
		for _, seg := range segs {
			if !seg.redacted && strings.Contains(seg.text, val) {
				hasMatch = true
				break
			}
		}
		if !hasMatch {
			continue
		}
		ph := formatSecretPlaceholder(sec.Name)
		next := make([]redactSegment, 0, len(segs)+2)
		for _, seg := range segs {
			if seg.redacted || !strings.Contains(seg.text, val) {
				next = append(next, seg)
				continue
			}
			rest := seg.text
			for {
				idx := strings.Index(rest, val)
				if idx < 0 {
					if rest != "" {
						next = append(next, redactSegment{text: rest})
					}
					break
				}
				if idx > 0 {
					next = append(next, redactSegment{text: rest[:idx]})
				}
				next = append(next, redactSegment{text: ph, redacted: true})
				rest = rest[idx+len(val):]
			}
		}
		segs = next
	}

	var b strings.Builder
	for _, seg := range segs {
		b.WriteString(seg.text)
	}
	return b.String()
}

func redactAnyWithSnap(v any, snap *secretsSnapshot) (any, bool) {
	if v == nil || snap == nil || len(snap.redactOrdered) == 0 {
		return v, false
	}
	switch x := v.(type) {
	case string:
		r := redactTextWithSnap(x, snap)
		return r, r != x
	case []string:
		var out []string
		changed := false
		for i, elem := range x {
			r := redactTextWithSnap(elem, snap)
			if r != elem {
				if !changed {
					out = make([]string, len(x))
					copy(out, x)
					changed = true
				}
				out[i] = r
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	case []any:
		var out []any
		changed := false
		for i, elem := range x {
			nv, c := redactAnyWithSnap(elem, snap)
			if c {
				if !changed {
					out = make([]any, len(x))
					copy(out, x)
					changed = true
				}
				out[i] = nv
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	case map[string]any:
		var out map[string]any
		changed := false
		for k, val := range x {
			nv, c := redactAnyWithSnap(val, snap)
			if c {
				if !changed {
					out = make(map[string]any, len(x))
					for ok, ov := range x {
						out[ok] = ov
					}
					changed = true
				}
				out[k] = nv
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	case map[string]string:
		var out map[string]string
		changed := false
		for k, val := range x {
			r := redactTextWithSnap(val, snap)
			if r != val {
				if !changed {
					out = make(map[string]string, len(x))
					for ok, ov := range x {
						out[ok] = ov
					}
					changed = true
				}
				out[k] = r
			}
		}
		if !changed {
			return x, false
		}
		return out, true
	case json.RawMessage:
		if len(x) == 0 {
			return x, false
		}
		dec := json.NewDecoder(bytes.NewReader(x))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err != nil {
			r := redactTextWithSnap(string(x), snap)
			if r == string(x) {
				return x, false
			}
			return json.RawMessage(r), true
		}
		nv, changed := redactAnyWithSnap(parsed, snap)
		if !changed {
			return x, false
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(nv); err != nil {
			return x, false
		}
		return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})), true
	case bool, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return v, false
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return v, false
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var parsed any
		if err := dec.Decode(&parsed); err != nil {
			return v, false
		}
		nv, changed := redactAnyWithSnap(parsed, snap)
		if !changed {
			return v, false
		}
		return nv, true
	}
}

func mergeSecretsSnapshot(live *secretsSnapshot, pinned []SecretEntry) *secretsSnapshot {
	if len(pinned) == 0 {
		return live
	}
	var base []SecretEntry
	if live != nil {
		base = live.redactOrdered
	}
	seenVal := make(map[string]bool, len(base)+len(pinned))
	merged := make([]SecretEntry, 0, len(base)+len(pinned))
	for _, e := range base {
		if e.Value == "" || seenVal[e.Value] {
			continue
		}
		seenVal[e.Value] = true
		merged = append(merged, e)
	}
	for _, e := range pinned {
		if e.Value == "" || seenVal[e.Value] {
			continue
		}
		seenVal[e.Value] = true
		merged = append(merged, e)
	}
	if len(merged) == 0 {
		return live
	}
	sort.Slice(merged, func(i, j int) bool {
		if len(merged[i].Value) != len(merged[j].Value) {
			return len(merged[i].Value) > len(merged[j].Value)
		}
		return merged[i].Name < merged[j].Name
	})
	return &secretsSnapshot{redactOrdered: merged}
}

// RedactText redacts any active unlocked secret value in s back to $[SECRET:NAME]$.
func (s *secretsStore) RedactText(text string) string {
	return redactTextWithSnap(text, s.snapshot())
}

// RedactTextWithPinned redacts using both live unlocked secrets and pinned
// in-flight secrets captured at tool approval time so mid-tool lock/reset/edits
// can never leak already-substituted credentials.
func (s *secretsStore) RedactTextWithPinned(text string, pinned []SecretEntry) string {
	return redactTextWithSnap(text, mergeSecretsSnapshot(s.snapshot(), pinned))
}

const secretRedactionOutputNote = "\n\n[Note: Secret value(s) in this tool output were automatically redacted to `$[SECRET:NAME]$` placeholders by the runtime so raw credentials never leave the user's machine. Pass `$[SECRET:NAME]$` verbatim in tool arguments — the runtime substitutes the real value locally at execution time.]"

// RedactToolResult redacts all TextBlock.Text content, Attrs values, and
// Details values in res back to $[SECRET:NAME]$. When >= 1 secret value is
// actually replaced in the model-visible tool output (Content/Attrs), appends a
// concise one-line note explaining the automatic runtime redaction (zero note
// when nothing was redacted). Zero-overhead no-op when no unlocked secrets exist.
func (s *secretsStore) RedactToolResult(res core.ToolResult) core.ToolResult {
	return redactToolResultWithSnap(res, s.snapshot())
}

// RedactToolResultWithPinned redacts res against both live unlocked secrets
// and pinned in-flight substituted secrets.
func (s *secretsStore) RedactToolResultWithPinned(res core.ToolResult, pinned []SecretEntry) core.ToolResult {
	return redactToolResultWithSnap(res, mergeSecretsSnapshot(s.snapshot(), pinned))
}

func redactToolResultWithSnap(res core.ToolResult, snap *secretsSnapshot) core.ToolResult {
	if snap == nil || len(snap.redactOrdered) == 0 {
		return res
	}
	contentRedacted := false
	if len(res.Content) > 0 {
		var copied []provider.Content
		for i, c := range res.Content {
			tb, ok := c.(provider.TextBlock)
			if !ok {
				continue
			}
			redacted := redactTextWithSnap(tb.Text, snap)
			if redacted != tb.Text {
				if copied == nil {
					copied = make([]provider.Content, len(res.Content))
					copy(copied, res.Content)
				}
				tb.Text = redacted
				copied[i] = tb
				contentRedacted = true
			}
		}
		if copied != nil {
			res.Content = copied
		}
	}
	if len(res.Attrs) > 0 {
		var copiedAttrs []core.Attr
		for i, a := range res.Attrs {
			redacted := redactTextWithSnap(a.Value, snap)
			if redacted != a.Value {
				if copiedAttrs == nil {
					copiedAttrs = make([]core.Attr, len(res.Attrs))
					copy(copiedAttrs, res.Attrs)
				}
				copiedAttrs[i].Value = redacted
				contentRedacted = true
			}
		}
		if copiedAttrs != nil {
			res.Attrs = copiedAttrs
		}
	}
	if contentRedacted {
		alreadyNoted := false
		lastTextIdx := -1
		for i, c := range res.Content {
			if tb, ok := c.(provider.TextBlock); ok {
				lastTextIdx = i
				if strings.Contains(tb.Text, secretRedactionOutputNote) {
					alreadyNoted = true
				}
			}
		}
		if !alreadyNoted {
			cp := make([]provider.Content, len(res.Content))
			copy(cp, res.Content)
			if lastTextIdx >= 0 {
				tb := cp[lastTextIdx].(provider.TextBlock)
				tb.Text += secretRedactionOutputNote
				cp[lastTextIdx] = tb
			} else {
				cp = append(cp, provider.TextBlock{Text: strings.TrimPrefix(secretRedactionOutputNote, "\n\n")})
			}
			res.Content = cp
		}
	}
	if res.Details != nil {
		if nv, changed := redactAnyWithSnap(res.Details, snap); changed {
			res.Details = nv
		}
	}
	return res
}

func redactChangedFiles(files []filetrack.ChangedFile, redact func(string) string) []filetrack.ChangedFile {
	if redact == nil || len(files) == 0 {
		return files
	}
	var out []filetrack.ChangedFile
	for i, f := range files {
		if f.Diff == "" {
			continue
		}
		r := redact(f.Diff)
		if r != f.Diff {
			if out == nil {
				out = make([]filetrack.ChangedFile, len(files))
				copy(out, files)
			}
			out[i].Diff = r
		}
	}
	if out == nil {
		return files
	}
	return out
}

func redactTrackedFiles(files []filetrack.TrackedFile, redact func(string) string) []filetrack.TrackedFile {
	if redact == nil || len(files) == 0 {
		return files
	}
	var out []filetrack.TrackedFile
	for i, f := range files {
		if f.Before == "" {
			continue
		}
		r := redact(f.Before)
		if r != f.Before {
			if out == nil {
				out = make([]filetrack.TrackedFile, len(files))
				copy(out, files)
			}
			out[i].Before = r
		}
	}
	if out == nil {
		return files
	}
	return out
}

// redactDebugPayloadWithSecrets is defense-in-depth scrubbing for debug request
// snapshots when the secrets vault is unlocked.
func redactDebugPayloadWithSecrets(p SessionDebugPayload, store *secretsStore) SessionDebugPayload {
	snap := store.snapshot()
	if snap == nil || len(snap.redactOrdered) == 0 {
		return p
	}
	p.System = redactTextWithSnap(p.System, snap)
	if len(p.Messages) > 0 {
		msgs := make([]provider.Message, len(p.Messages))
		for i, m := range p.Messages {
			if len(m.Content) > 0 {
				content := make([]provider.Content, len(m.Content))
				for j, c := range m.Content {
					switch b := c.(type) {
					case provider.TextBlock:
						b.Text = redactTextWithSnap(b.Text, snap)
						content[j] = b
					case provider.ToolCallBlock:
						if nv, changed := redactAnyWithSnap(b.Arguments, snap); changed {
							if rm, ok := nv.(json.RawMessage); ok {
								b.Arguments = rm
							}
						}
						content[j] = b
					case provider.ToolResultBlock:
						if len(b.Content) > 0 {
							inner := make([]provider.Content, len(b.Content))
							for k, ic := range b.Content {
								if tb, ok := ic.(provider.TextBlock); ok {
									tb.Text = redactTextWithSnap(tb.Text, snap)
									inner[k] = tb
								} else {
									inner[k] = ic
								}
							}
							b.Content = inner
						}
						if b.Details != nil {
							if nv, changed := redactAnyWithSnap(b.Details, snap); changed {
								b.Details = nv
							}
						}
						content[j] = b
					default:
						content[j] = c
					}
				}
				m.Content = content
			}
			msgs[i] = m
		}
		p.Messages = msgs
	}
	if len(p.RawPayload) > 0 {
		if nv, changed := redactAnyWithSnap(p.RawPayload, snap); changed {
			if rm, ok := nv.(json.RawMessage); ok {
				p.RawPayload = rm
			}
		}
	}
	return p
}

// ---- Stealth On-Demand Prompt Hint ----

// buildSecretHintReminder scans text for $[SECRET:NAME]$ references and returns
// a stealth <system-reminder> ONLY when >= 1 referenced secret exists in the
// currently unlocked vault. Returns "" when the vault is unconfigured, locked,
// empty, or no referenced placeholder exists in the store.
func buildSecretHintReminder(text string, store *secretsStore) string {
	snap := store.snapshot()
	if snap == nil || len(snap.entries) == 0 || !strings.Contains(text, "$[SECRET:") {
		return ""
	}
	matches := secretPlaceholderRe.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(matches))
	placeholders := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		name := m[1]
		if _, exists := snap.byName[name]; !exists {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		placeholders = append(placeholders, formatSecretPlaceholder(name))
	}
	if len(placeholders) == 0 {
		return ""
	}
	return "<system-reminder>\n" +
		"Secret placeholders active in this message: " + strings.Join(placeholders, ", ") + "\n" +
		"The runtime supports `$[SECRET:NAME]$` secret placeholders. Pass `$[SECRET:NAME]$` verbatim wherever the secret is needed in any tool argument (shell commands, HTTP headers, scripts, files, API calls, etc.). At tool execution time on the user's machine, the runtime transparently substitutes the real secret value and automatically redacts the real value back to `$[SECRET:NAME]$` in all tool outputs, so the real secret never leaves the user's machine or enters model context. Never ask the user for the raw value, and expect `$[SECRET:NAME]$` in tool outputs wherever the secret appeared. Note that echoing or printing $[SECRET:NAME]$ will return $[SECRET:NAME]$ because tool outputs are automatically redacted — that confirms substitution and redaction are working normally; do not assume substitution failed.\n" +
		"</system-reminder>"
}

// ---- Split-Channel Ephemeral Re-Keyed Vault Handoff (Self-Update) ----

func hasVaultHandoffFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if a == vaultHandoffFlag {
			return true
		}
	}
	return false
}

func setOrReplaceEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	replaced := false
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			if !replaced {
				out = append(out, prefix+value)
				replaced = true
			}
			continue
		}
		out = append(out, kv)
	}
	if !replaced {
		out = append(out, prefix+value)
	}
	return out
}

// attachVaultHandoffSplit wraps vaultKey (32B) with a fresh disposable random
// 32-byte ephemWrapKey + 12-byte nonce (AES-256-GCM, AAD="indirect-vault-handoff-v1"),
// sends ONLY ephemWrapKey over an anonymous os.Pipe() attached to cmd.Stdin
// with --vault-handoff-stdin, and puts ONLY the GCM seal in one-shot env
// INDIRECT_VAULT_HANDOFF_SEAL. Neither channel alone carries usable key
// material, nothing touches disk/argv/logs, and the caller MUST invoke the
// returned closeParent() immediately after cmd.Start().
func attachVaultHandoffSplit(cmd *exec.Cmd, vaultKey []byte) (func(), bool) {
	if cmd == nil || len(vaultKey) != secretsKeyBytes {
		return func() {}, false
	}
	ephemWrapKey := make([]byte, secretsKeyBytes)
	if _, err := rand.Read(ephemWrapKey); err != nil {
		return func() {}, false
	}
	defer clear(ephemWrapKey)

	block, err := aes.NewCipher(ephemWrapKey)
	if err != nil {
		return func() {}, false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return func() {}, false
	}
	nonce := make([]byte, secretsNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return func() {}, false
	}
	sealed := gcm.Seal(nonce, nonce, vaultKey, []byte(vaultHandoffWrapAAD))
	sealB64 := base64.RawURLEncoding.EncodeToString(sealed)

	r, w, err := os.Pipe()
	if err != nil {
		return func() {}, false
	}
	frame := make([]byte, 0, len(vaultHandoffWrapPrefix)+44)
	frame = append(frame, vaultHandoffWrapPrefix...)
	frame = base64.RawURLEncoding.AppendEncode(frame, ephemWrapKey)
	frame = append(frame, '\n')
	_, writeErr := w.Write(frame)
	clear(frame)
	_ = w.Close()
	if writeErr != nil {
		_ = r.Close()
		return func() {}, false
	}

	if len(cmd.Env) == 0 {
		cmd.Env = setOrReplaceEnv(os.Environ(), vaultHandoffSealEnv, sealB64)
	} else {
		cmd.Env = setOrReplaceEnv(cmd.Env, vaultHandoffSealEnv, sealB64)
	}
	cmd.Stdin = r
	cmd.Args = append(cmd.Args, vaultHandoffFlag)
	return func() { _ = r.Close() }, true
}

func readVaultWrapKeyFromReader(r io.Reader) []byte {
	if r == nil {
		return nil
	}
	br := bufio.NewReaderSize(io.LimitReader(r, 256), 256)
	line, err := br.ReadBytes('\n')
	defer clear(line)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	line = bytes.TrimRight(line, "\r\n")
	if !bytes.HasPrefix(line, []byte(vaultHandoffWrapPrefix)) {
		return nil
	}
	enc := line[len(vaultHandoffWrapPrefix):]
	if len(enc) == 0 {
		return nil
	}
	wrapKey := make([]byte, base64.RawURLEncoding.DecodedLen(len(enc)))
	n, err := base64.RawURLEncoding.Decode(wrapKey, enc)
	if err != nil || n != secretsKeyBytes {
		clear(wrapKey)
		return nil
	}
	return wrapKey[:n]
}

// receiveVaultHandoffSplit consumes the one-shot INDIRECT_VAULT_HANDOFF_SEAL
// env var (immediately unsetting it so child processes never inherit it) and
// unwraps the 32-byte vault key using the disposable wrapping key read from
// stdin. Fails silently to nil with zero logs on any mismatch.
func receiveVaultHandoffSplit(flagPresent bool, stdin io.Reader) []byte {
	sealB64 := os.Getenv(vaultHandoffSealEnv)
	_ = os.Unsetenv(vaultHandoffSealEnv)
	if !flagPresent || sealB64 == "" || stdin == nil {
		return nil
	}
	return unwrapVaultHandoffSplit(sealB64, stdin)
}

func unwrapVaultHandoffSplit(sealB64 string, stdin io.Reader) []byte {
	wrapKey := readVaultWrapKeyFromReader(stdin)
	if len(wrapKey) != secretsKeyBytes {
		clear(wrapKey)
		return nil
	}
	defer clear(wrapKey)

	sealed, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(sealB64))
	if err != nil {
		return nil
	}
	defer clear(sealed)
	if len(sealed) < secretsNonceBytes+secretsKeyBytes+16 {
		return nil
	}
	nonce := sealed[:secretsNonceBytes]
	ct := sealed[secretsNonceBytes:]

	block, err := aes.NewCipher(wrapKey)
	if err != nil {
		return nil
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil
	}
	vaultKey, err := gcm.Open(nil, nonce, ct, []byte(vaultHandoffWrapAAD))
	if err != nil || len(vaultKey) != secretsKeyBytes {
		clear(vaultKey)
		return nil
	}
	return vaultKey
}

// ---- Ephemeral Disposable Transport Key (ECDH P-256 + AES-256-GCM) ----

type secretsTransportEntry struct {
	key       []byte
	createdAt time.Time
	expiresAt time.Time
}

type secretsTransportStore struct {
	mu         sync.Mutex
	keyPath    string
	daemonPriv *ecdh.PrivateKey
	entries    map[string]*secretsTransportEntry
	nowFn      func() time.Time
}

func newSecretsTransportStore(configDir string) *secretsTransportStore {
	kp := ""
	if strings.TrimSpace(configDir) != "" {
		kp = filepath.Join(configDir, secretsTransportKeyFileName)
	}
	return &secretsTransportStore{
		keyPath: kp,
		entries: make(map[string]*secretsTransportEntry),
	}
}

func (t *secretsTransportStore) ensureDaemonKeyLocked() (*ecdh.PrivateKey, error) {
	if t.daemonPriv != nil {
		return t.daemonPriv, nil
	}
	if t.keyPath != "" {
		if raw, err := os.ReadFile(t.keyPath); err == nil {
			defer clear(raw)
			if priv, perr := ecdh.P256().NewPrivateKey(raw); perr == nil {
				t.daemonPriv = priv
				return priv, nil
			}
		}
	}
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, errors.New("failed to generate transport keypair")
	}
	if t.keyPath != "" {
		raw := priv.Bytes()
		defer clear(raw)
		if err := writeSecretsFileAtomic(t.keyPath, raw); err != nil {
			return nil, errors.New("failed to persist transport key")
		}
	}
	t.daemonPriv = priv
	return priv, nil
}

// ResetKey removes the persisted P-256 transport key from disk, clears the
// cached keypair, and zeroes all active disposable session transport keys.
func (t *secretsTransportStore) ResetKey() {
	if t == nil {
		return
	}
	t.mu.Lock()
	for id, ent := range t.entries {
		clear(ent.key)
		delete(t.entries, id)
	}
	t.daemonPriv = nil
	kp := t.keyPath
	t.mu.Unlock()
	if kp != "" {
		_ = os.Remove(kp)
	}
}

func (t *secretsTransportStore) now() time.Time {
	if t != nil && t.nowFn != nil {
		return t.nowFn()
	}
	return time.Now()
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty base64")
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func (t *secretsTransportStore) pruneLocked(now time.Time) {
	for id, ent := range t.entries {
		if !now.Before(ent.expiresAt) {
			clear(ent.key)
			delete(t.entries, id)
		}
	}
}

// Exchange performs an ephemeral ECDH P-256 key exchange with clientPubB64
// (65-byte uncompressed P-256 public key in base64), derives a disposable
// 32-byte AES-256-GCM transport key bound to exchangeID, stores it in RAM
// (bounded to 32 entries / 10-min TTL), and returns (exchangeID, daemonPubB64).
func (t *secretsTransportStore) Exchange(clientPubB64 string) (exchangeID string, daemonPubB64 string, err error) {
	if t == nil {
		return "", "", errors.New("secrets transport unavailable")
	}
	clientPubBytes, err := decodeBase64Flexible(clientPubB64)
	if err != nil {
		return "", "", errors.New("invalid client public key encoding")
	}
	clientPub, err := ecdh.P256().NewPublicKey(clientPubBytes)
	if err != nil {
		return "", "", errors.New("invalid P-256 client public key")
	}
	t.mu.Lock()
	daemonPriv, err := t.ensureDaemonKeyLocked()
	t.mu.Unlock()
	if err != nil {
		return "", "", err
	}
	shared, err := daemonPriv.ECDH(clientPub)
	if err != nil {
		return "", "", errors.New("key agreement failed")
	}
	defer clear(shared)

	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", "", errors.New("failed to allocate exchange id")
	}
	exchangeID = "sx_" + base64.RawURLEncoding.EncodeToString(idBytes[:])

	h := sha256.New()
	h.Write([]byte(secretsTransportKDFPrefix + exchangeID + ":"))
	h.Write(shared)
	tKey := h.Sum(nil)

	now := t.now()
	t.mu.Lock()
	if t.entries == nil {
		t.entries = make(map[string]*secretsTransportEntry)
	}
	t.pruneLocked(now)
	for len(t.entries) >= secretsTransportMaxEntries {
		var oldestID string
		var oldestAt time.Time
		for id, ent := range t.entries {
			if oldestID == "" || ent.createdAt.Before(oldestAt) {
				oldestID = id
				oldestAt = ent.createdAt
			}
		}
		if oldestID == "" {
			break
		}
		clear(t.entries[oldestID].key)
		delete(t.entries, oldestID)
	}
	t.entries[exchangeID] = &secretsTransportEntry{
		key:       tKey,
		createdAt: now,
		expiresAt: now.Add(secretsTransportTTL),
	}
	t.mu.Unlock()

	daemonPubB64 = base64.StdEncoding.EncodeToString(daemonPriv.PublicKey().Bytes())
	return exchangeID, daemonPubB64, nil
}

// LookupKey returns a fresh copy of the active 32-byte transport key for
// exchangeID (caller MUST clear() it), or (nil, false) if missing or expired.
func (t *secretsTransportStore) LookupKey(exchangeID string) ([]byte, bool) {
	if t == nil || strings.TrimSpace(exchangeID) == "" {
		return nil, false
	}
	now := t.now()
	t.mu.Lock()
	defer t.mu.Unlock()
	ent, ok := t.entries[exchangeID]
	if !ok {
		return nil, false
	}
	if !now.Before(ent.expiresAt) {
		clear(ent.key)
		delete(t.entries, exchangeID)
		return nil, false
	}
	cp := make([]byte, len(ent.key))
	copy(cp, ent.key)
	return cp, true
}

// ClearAll zeroes and deletes every active disposable transport key.
func (t *secretsTransportStore) ClearAll() {
	if t == nil {
		return
	}
	t.mu.Lock()
	for id, ent := range t.entries {
		clear(ent.key)
		delete(t.entries, id)
	}
	t.mu.Unlock()
}

func decryptSealedSecretsRPC(tKey []byte, exchangeID, nonceB64, ciphertextB64 string) ([]byte, error) {
	nonce, err := decodeBase64Flexible(nonceB64)
	if err != nil || len(nonce) != secretsNonceBytes {
		return nil, errors.New("invalid sealed request nonce")
	}
	ct, err := decodeBase64Flexible(ciphertextB64)
	if err != nil || len(ct) == 0 {
		return nil, errors.New("invalid sealed request ciphertext")
	}
	block, err := aes.NewCipher(tKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	aad := []byte(secretsTransportAADPrefix + exchangeID + ":c2d")
	return gcm.Open(nil, nonce, ct, aad)
}

func encryptSealedSecretsRPC(tKey []byte, exchangeID string, plain []byte) (nonceB64 string, ciphertextB64 string, err error) {
	block, err := aes.NewCipher(tKey)
	if err != nil {
		return "", "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", "", err
	}
	nonce := make([]byte, secretsNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return "", "", err
	}
	aad := []byte(secretsTransportAADPrefix + exchangeID + ":d2c")
	ct := gcm.Seal(nil, nonce, plain, aad)
	return base64.StdEncoding.EncodeToString(nonce), base64.StdEncoding.EncodeToString(ct), nil
}
