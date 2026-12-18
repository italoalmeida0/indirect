package plugins

import (
	"encoding/base64"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestSecretStorePersistenceAndScopes(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mcp_secrets.json")
	st, err := NewSecretStore(path)
	if err != nil {
		t.Fatalf("NewSecretStore: %v", err)
	}
	scope := SecretScopePlugin("github-tools")
	if err := st.Set(scope, map[string]string{
		"GITHUB_TOKEN": "ghp_supersecret12345",
		"EXTRA":        "val-12345678",
	}, nil); err != nil {
		t.Fatalf("Set: %v", err)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("file mode = %o, want 0600", info.Mode().Perm())
		}
	}

	// Reload from disk
	st2, err := NewSecretStore(path)
	if err != nil {
		t.Fatalf("reload NewSecretStore: %v", err)
	}
	val, ok := st2.Get(scope, "GITHUB_TOKEN")
	if !ok || val != "ghp_supersecret12345" {
		t.Fatalf("Get = %q, %v", val, ok)
	}
	cfgKeys := st2.ConfiguredKeys(scope)
	if !cfgKeys["GITHUB_TOKEN"] || !cfgKeys["EXTRA"] {
		t.Fatalf("ConfiguredKeys = %+v", cfgKeys)
	}
	hasAll, missing := st2.HasAll(scope, []string{"GITHUB_TOKEN", "OTHER"})
	if hasAll || len(missing) != 1 || missing[0] != "OTHER" {
		t.Fatalf("HasAll = %v, %v", hasAll, missing)
	}

	// Unset one key and delete scope
	if err := st2.Set(scope, nil, []string{"EXTRA"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := st2.Get(scope, "EXTRA"); ok {
		t.Fatal("expected EXTRA to be unset")
	}
	if err := st2.DeleteScope(scope); err != nil {
		t.Fatal(err)
	}
	if len(st2.ConfiguredKeys(scope)) != 0 {
		t.Fatal("expected deleted scope to be empty")
	}
}

func TestSecretRedactor(t *testing.T) {
	t.Parallel()
	secret := "sk_live+abc/123=secret"
	short := "true" // < MinRedactSecretLen, must NOT be redacted
	red := NewSecretRedactor(secret, short)

	qEnc := url.QueryEscape(secret)
	b64 := base64.StdEncoding.EncodeToString([]byte(secret))

	line := "raw=" + secret +
		" url=" + qEnc +
		" b64=" + b64 +
		" hdr=Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9" +
		" basic=Basic dXNlcjpwYXNzMTIzNA==" +
		" flag=" + short

	out := red.Redact(line)
	for _, leak := range []string{secret, qEnc, b64, "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", "dXNlcjpwYXNzMTIzNA=="} {
		if strings.Contains(out, leak) {
			t.Fatalf("secret leaked in redacted output: %q\nfull: %s", leak, out)
		}
	}
	if !strings.Contains(out, "flag=true") {
		t.Fatalf("short string should not be redacted: %s", out)
	}
	if !strings.Contains(out, "Bearer [REDACTED]") || !strings.Contains(out, "Basic [REDACTED]") {
		t.Fatalf("expected Bearer/Basic redaction: %s", out)
	}
}
