package plugins

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"

	"indirect/indirect-code-daemon/internal/durable"
)

// SecretScopePlugin builds the canonical secret-store scope key for a plugin.
func SecretScopePlugin(dir string) string { return "plugin:" + strings.TrimSpace(dir) }

// SecretScopeStandalone builds the canonical secret-store scope key for a standalone MCP server.
func SecretScopeStandalone(server string) string { return "standalone:" + strings.TrimSpace(server) }

// SecretStore manages <slot>/mcp_secrets.json (0600 atomic writes).
// Raw secret values are strictly daemon-internal and never echoed to clients.
type SecretStore struct {
	mu     sync.RWMutex
	path   string
	scopes map[string]map[string]string
}

type secretFileFormat struct {
	Scopes map[string]map[string]string `json:"scopes"`
}

// NewSecretStore loads an existing secrets file (if present) or initializes an
// empty store backed by path.
func NewSecretStore(path string) (*SecretStore, error) {
	st := &SecretStore{
		path:   path,
		scopes: map[string]map[string]string{},
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return st, nil
	}
	var doc secretFileFormat
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse mcp_secrets.json: %w", err)
	}
	if doc.Scopes != nil {
		st.scopes = doc.Scopes
	}
	return st, nil
}

// Set atomically updates values and removes unset keys within scope, persisting
// the file with 0600 permissions before publishing in memory.
func (s *SecretStore) Set(scope string, values map[string]string, unset []string) error {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return fmt.Errorf("secret scope cannot be empty")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	next := s.cloneScopesLocked()
	cur := next[scope]
	if cur == nil {
		cur = map[string]string{}
	}
	for _, k := range unset {
		delete(cur, strings.TrimSpace(k))
	}
	for k, v := range values {
		k = strings.TrimSpace(k)
		if k == "" {
			continue
		}
		if v == "" {
			delete(cur, k)
		} else {
			cur[k] = v
		}
	}
	if len(cur) == 0 {
		delete(next, scope)
	} else {
		next[scope] = cur
	}
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.scopes = next
	return nil
}

// DeleteScope removes every stored secret for scope and persists atomically.
func (s *SecretStore) DeleteScope(scope string) error {
	scope = strings.TrimSpace(scope)
	if scope == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.scopes[scope]; !ok {
		return nil
	}
	next := s.cloneScopesLocked()
	delete(next, scope)
	if err := s.persistLocked(next); err != nil {
		return err
	}
	s.scopes = next
	return nil
}

// Get returns a single secret value for internal daemon runtime use.
func (s *SecretStore) Get(scope, key string) (string, bool) {
	if s == nil {
		return "", false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.scopes[scope]
	if m == nil {
		return "", false
	}
	v, ok := m[key]
	return v, ok && v != ""
}

// GetScope returns a defensive copy of all secret key->value pairs in scope.
func (s *SecretStore) GetScope(scope string) map[string]string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	m := s.scopes[scope]
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if v != "" {
			out[k] = v
		}
	}
	return out
}

// ConfiguredKeys returns only the set of configured variable names for scope
// (never the secret values), safe for UI/mirror snapshots.
func (s *SecretStore) ConfiguredKeys(scope string) map[string]bool {
	out := map[string]bool{}
	if s == nil {
		return out
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for k, v := range s.scopes[scope] {
		if v != "" {
			out[k] = true
		}
	}
	return out
}

// HasAll checks whether every name in required has a non-empty value in scope
// and returns (ok, missingNames).
func (s *SecretStore) HasAll(scope string, required []string) (bool, []string) {
	if len(required) == 0 {
		return true, nil
	}
	cfg := s.ConfiguredKeys(scope)
	var missing []string
	seen := map[string]bool{}
	for _, name := range required {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		if !cfg[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	return len(missing) == 0, missing
}

// AllValues returns every non-empty secret value across all scopes to seed a
// SecretRedactor.
func (s *SecretStore) AllValues() []string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var vals []string
	for _, m := range s.scopes {
		for _, v := range m {
			if v != "" {
				vals = append(vals, v)
			}
		}
	}
	return vals
}

func (s *SecretStore) cloneScopesLocked() map[string]map[string]string {
	out := make(map[string]map[string]string, len(s.scopes))
	for scope, m := range s.scopes {
		cp := make(map[string]string, len(m))
		for k, v := range m {
			cp[k] = v
		}
		out[scope] = cp
	}
	return out
}

func (s *SecretStore) persistLocked(next map[string]map[string]string) error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(secretFileFormat{Scopes: next}, "", "  ")
	if err != nil {
		return err
	}
	return durable.Write(s.path, data)
}

// MinRedactSecretLen is the minimum secret length eligible for literal/encoded
// scrubbing so short strings (e.g. "true", "dev") never corrupt logs.
const MinRedactSecretLen = 8

const redactedPlaceholder = "[REDACTED]"

var (
	authBearerRe = regexp.MustCompile(`(?i)\b(Bearer)\s+[A-Za-z0-9._~+/=-]{8,}`)
	authBasicRe  = regexp.MustCompile(`(?i)\b(Basic)\s+[A-Za-z0-9+/=]{8,}`)
)

// SecretRedactor scrubs configured secret values (raw, URL-encoded, base64)
// and Bearer/Basic auth tokens from diagnostic output, stderr logs, errors,
// traces, and debug payloads.
type SecretRedactor struct {
	mu       sync.RWMutex
	patterns []string // sorted longest-first
}

// NewSecretRedactor constructs a SecretRedactor seeded with secrets.
func NewSecretRedactor(secrets ...string) *SecretRedactor {
	r := &SecretRedactor{}
	r.Update(secrets)
	return r
}

// Update atomically replaces the active secret set.
func (r *SecretRedactor) Update(secrets []string) {
	if r == nil {
		return
	}
	pats := buildRedactionPatterns(secrets)
	r.mu.Lock()
	r.patterns = pats
	r.mu.Unlock()
}

// Add registers additional secret values into the redactor.
func (r *SecretRedactor) Add(secrets ...string) {
	if r == nil || len(secrets) == 0 {
		return
	}
	extra := buildRedactionPatterns(secrets)
	if len(extra) == 0 {
		return
	}
	r.mu.Lock()
	seen := make(map[string]bool, len(r.patterns)+len(extra))
	merged := make([]string, 0, len(r.patterns)+len(extra))
	for _, p := range r.patterns {
		if !seen[p] {
			seen[p] = true
			merged = append(merged, p)
		}
	}
	for _, p := range extra {
		if !seen[p] {
			seen[p] = true
			merged = append(merged, p)
		}
	}
	sort.Slice(merged, func(i, j int) bool {
		if len(merged[i]) != len(merged[j]) {
			return len(merged[i]) > len(merged[j])
		}
		return merged[i] < merged[j]
	})
	r.patterns = merged
	r.mu.Unlock()
}

// Redact replaces every known secret representation and Bearer/Basic token in s.
func (r *SecretRedactor) Redact(s string) string {
	if s == "" {
		return s
	}
	var pats []string
	if r != nil {
		r.mu.RLock()
		pats = r.patterns
		r.mu.RUnlock()
	}
	out := s
	for _, p := range pats {
		if strings.Contains(out, p) {
			out = strings.ReplaceAll(out, p, redactedPlaceholder)
		}
	}
	out = authBearerRe.ReplaceAllString(out, "$1 "+redactedPlaceholder)
	out = authBasicRe.ReplaceAllString(out, "$1 "+redactedPlaceholder)
	return out
}

func buildRedactionPatterns(secrets []string) []string {
	seen := map[string]bool{}
	add := func(v string) {
		if len(v) < MinRedactSecretLen || seen[v] {
			return
		}
		seen[v] = true
	}
	for _, raw := range secrets {
		if len(raw) < MinRedactSecretLen {
			continue
		}
		add(raw)
		if qe := url.QueryEscape(raw); qe != raw {
			add(qe)
		}
		if pe := url.PathEscape(raw); pe != raw {
			add(pe)
		}
		b := []byte(raw)
		add(base64.StdEncoding.EncodeToString(b))
		add(base64.RawStdEncoding.EncodeToString(b))
		add(base64.URLEncoding.EncodeToString(b))
		add(base64.RawURLEncoding.EncodeToString(b))
	}
	pats := make([]string, 0, len(seen))
	for p := range seen {
		pats = append(pats, p)
	}
	sort.Slice(pats, func(i, j int) bool {
		if len(pats[i]) != len(pats[j]) {
			return len(pats[i]) > len(pats[j])
		}
		return pats[i] < pats[j]
	})
	return pats
}
