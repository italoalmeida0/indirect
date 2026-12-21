package apps

import (
	"strings"
	"testing"
)

func TestValidateManifest(t *testing.T) {
	t.Parallel()

	m := AppManifest{
		ID:          "task-board",
		Name:        "Task Board",
		Description: "Personal kanban board",
		Category:    CategoryProductivity,
		Backend: AppBackendSpec{
			Mode: BackendOnDemand,
			Schedules: []AppScheduleSpec{
				{ID: "daily-digest", Cron: "0 9 * * 1-5", Handler: "digest", Label: "Weekday 9am"},
			},
		},
		Capabilities: AppCapabilities{
			Storage: true,
			Network: AppNetworkCapabilities{
				Domains: []string{"API.GitHub.com", "api.github.com", "*.openai.com"},
			},
			FS: AppFsCapabilities{
				Mode: FsModeFolders,
				Paths: []AppFsPathRule{
					{Path: "~/Documents", Access: "read"},
					{Path: "~/Documents", Access: "read-write"},
				},
			},
			Secrets: []string{"GITHUB_TOKEN", "GITHUB_TOKEN"},
		},
	}

	if err := ValidateManifest(&m); err != nil {
		t.Fatalf("expected valid manifest, got error: %v", err)
	}
	if m.SchemaVersion != CurrentManifestSchemaVersion {
		t.Fatalf("expected default schemaVersion %d, got %d", CurrentManifestSchemaVersion, m.SchemaVersion)
	}
	if m.Icon != "icon.svg" || m.Frontend.Entry != "App.tsx" || m.Backend.Entry != "server.js" {
		t.Fatalf("unexpected defaults: icon=%q fe=%q be=%q", m.Icon, m.Frontend.Entry, m.Backend.Entry)
	}
	if m.Backend.MemoryMB != DefaultMemoryMB || m.Backend.IdleTimeoutSec != DefaultIdleSec {
		t.Fatalf("unexpected backend defaults: mem=%d idle=%d", m.Backend.MemoryMB, m.Backend.IdleTimeoutSec)
	}
	if len(m.Capabilities.Network.Domains) != 2 || m.Capabilities.Network.Domains[0] != "*.openai.com" || m.Capabilities.Network.Domains[1] != "api.github.com" {
		t.Fatalf("domains not normalized/deduplicated: %#v", m.Capabilities.Network.Domains)
	}
	if len(m.Capabilities.FS.Paths) != 1 || m.Capabilities.FS.Paths[0].Access != "read-write" {
		t.Fatalf("fs paths not merged cleanly: %#v", m.Capabilities.FS.Paths)
	}
	if len(m.Capabilities.Secrets) != 1 || m.Capabilities.Secrets[0] != "GITHUB_TOKEN" {
		t.Fatalf("secrets not deduplicated: %#v", m.Capabilities.Secrets)
	}

	invalidCases := []struct {
		name string
		mod  func(*AppManifest)
	}{
		{"bad id uppercase", func(x *AppManifest) { x.ID = "BadID" }},
		{"bad id single char", func(x *AppManifest) { x.ID = "a" }},
		{"bad id traversal", func(x *AppManifest) { x.ID = "../evil" }},
		{"empty name", func(x *AppManifest) { x.Name = "   " }},
		{"bad category", func(x *AppManifest) { x.Category = "crypto" }},
		{"bad backend mode", func(x *AppManifest) { x.Backend.Mode = "daemon" }},
		{"memory too low", func(x *AppManifest) { x.Backend.MemoryMB = 16 }},
		{"memory too high", func(x *AppManifest) { x.Backend.MemoryMB = 2048 }},
		{"idle negative", func(x *AppManifest) { x.Backend.IdleTimeoutSec = -1 }},
		{"schedules without backend", func(x *AppManifest) { x.Backend.Mode = BackendNone }},
		{"bad cron", func(x *AppManifest) { x.Backend.Schedules[0].Cron = "99 * * * *" }},
		{"duplicate schedule id", func(x *AppManifest) {
			x.Backend.Schedules = append(x.Backend.Schedules, AppScheduleSpec{ID: "daily-digest", Cron: "* * * * *", Handler: "x"})
		}},
		{"folders mode without paths", func(x *AppManifest) {
			x.Capabilities.FS = AppFsCapabilities{Mode: FsModeFolders}
		}},
		{"invalid fs access", func(x *AppManifest) {
			x.Capabilities.FS = AppFsCapabilities{Mode: FsModeFolders, Paths: []AppFsPathRule{{Path: "/tmp", Access: "admin"}}}
		}},
		{"invalid domain with scheme", func(x *AppManifest) {
			x.Capabilities.Network.Domains = []string{"https://example.com"}
		}},
		{"invalid secret name", func(x *AppManifest) {
			x.Capabilities.Secrets = []string{"123BAD"}
		}},
		{"icon traversal", func(x *AppManifest) { x.Icon = "../secret.svg" }},
		{"icon non-svg", func(x *AppManifest) { x.Icon = "icon.png" }},
		{"frontend traversal", func(x *AppManifest) { x.Frontend.Entry = "../../App.tsx" }},
		{"backend traversal", func(x *AppManifest) { x.Backend.Entry = "../server.js" }},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			copyM := m
			copyM.Backend.Schedules = append([]AppScheduleSpec(nil), m.Backend.Schedules...)
			tc.mod(&copyM)
			if err := ValidateManifest(&copyM); err == nil {
				t.Fatalf("expected validation error for case %q, got nil", tc.name)
			}
		})
	}
}

func TestCapabilitiesRequireApproval(t *testing.T) {
	t.Parallel()

	// Pure sandbox + local storage never requires approval.
	safe := AppCapabilities{Storage: true, FS: AppFsCapabilities{Mode: FsModeSandbox}}
	if CapabilitiesRequireApproval(safe, AppCapabilities{}) {
		t.Fatalf("sandbox+storage should not require approval")
	}

	// AI / Notifications / Shell require approval until granted.
	if !CapabilitiesRequireApproval(AppCapabilities{AI: true}, AppCapabilities{}) {
		t.Fatalf("AI should require approval")
	}
	if CapabilitiesRequireApproval(AppCapabilities{AI: true}, AppCapabilities{AI: true}) {
		t.Fatalf("granted AI should not require approval")
	}
	if !CapabilitiesRequireApproval(AppCapabilities{Notifications: true}, AppCapabilities{}) {
		t.Fatalf("Notifications should require approval")
	}
	if !CapabilitiesRequireApproval(AppCapabilities{Shell: true}, AppCapabilities{}) {
		t.Fatalf("Shell should require approval")
	}

	// Network domain diff & wildcard/AllowAllHttps coverage.
	reqNet := AppCapabilities{Network: AppNetworkCapabilities{Domains: []string{"api.github.com"}}}
	if !CapabilitiesRequireApproval(reqNet, AppCapabilities{}) {
		t.Fatalf("ungranted domain should require approval")
	}
	if CapabilitiesRequireApproval(reqNet, AppCapabilities{Network: AppNetworkCapabilities{Domains: []string{"*.github.com"}}}) {
		t.Fatalf("wildcard domain grant should cover subdomain")
	}
	if CapabilitiesRequireApproval(reqNet, AppCapabilities{Network: AppNetworkCapabilities{AllowAllHttps: true}}) {
		t.Fatalf("AllowAllHttps should cover explicit domains")
	}
	if !CapabilitiesRequireApproval(
		AppCapabilities{Network: AppNetworkCapabilities{LocalNetwork: true}},
		AppCapabilities{Network: AppNetworkCapabilities{AllowAllHttps: true}},
	) {
		t.Fatalf("LocalNetwork must require explicit approval even when AllowAllHttps is granted")
	}

	// FS mode escalation & folder access upgrade.
	foldersRead := AppCapabilities{FS: AppFsCapabilities{Mode: FsModeFolders, Paths: []AppFsPathRule{{Path: "/work", Access: "read"}}}}
	foldersRW := AppCapabilities{FS: AppFsCapabilities{Mode: FsModeFolders, Paths: []AppFsPathRule{{Path: "/work", Access: "read-write"}}}}
	fullPC := AppCapabilities{FS: AppFsCapabilities{Mode: FsModeFullPC}}

	if !CapabilitiesRequireApproval(foldersRead, AppCapabilities{}) {
		t.Fatalf("folders mode should require approval")
	}
	if CapabilitiesRequireApproval(foldersRead, foldersRead) {
		t.Fatalf("identical folders grant should not require approval")
	}
	if !CapabilitiesRequireApproval(foldersRW, foldersRead) {
		t.Fatalf("upgrading read -> read-write must require approval")
	}
	if CapabilitiesRequireApproval(foldersRead, foldersRW) {
		t.Fatalf("read-write grant should cover read request")
	}
	if CapabilitiesRequireApproval(foldersRW, fullPC) {
		t.Fatalf("full-pc grant should cover folders request")
	}
	if !CapabilitiesRequireApproval(fullPC, foldersRW) {
		t.Fatalf("full-pc request must not be covered by folders grant")
	}

	// Secrets diff.
	if !CapabilitiesRequireApproval(AppCapabilities{Secrets: []string{"A", "B"}}, AppCapabilities{Secrets: []string{"A"}}) {
		t.Fatalf("adding new secret must require approval")
	}
	if CapabilitiesRequireApproval(AppCapabilities{Secrets: []string{"A"}}, AppCapabilities{Secrets: []string{"A", "B"}}) {
		t.Fatalf("superset of granted secrets should not require approval")
	}
}

func TestValidateAndSanitizeIconSVG(t *testing.T) {
	t.Parallel()

	appleIcon := `<?xml version="1.0" encoding="UTF-8"?>
<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128">
  <defs>
    <linearGradient id="bg" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%" stop-color="#3B82F6"/>
      <stop offset="100%" stop-color="#1D4ED8"/>
    </linearGradient>
    <radialGradient id="shine" cx="30%" cy="25%" r="65%">
      <stop offset="0%" stop-color="#FFFFFF" stop-opacity="0.35"/>
      <stop offset="100%" stop-color="#FFFFFF" stop-opacity="0"/>
    </radialGradient>
    <filter id="shadow" x="-10%" y="-10%" width="120%" height="120%">
      <feDropShadow dx="0" dy="4" stdDeviation="4" flood-color="#0F172A" flood-opacity="0.28"/>
    </filter>
    <clipPath id="squircle">
      <rect x="8" y="8" width="112" height="112" rx="28" ry="28"/>
    </clipPath>
  </defs>
  <!-- clean vector layers -->
  <g clip-path="url(#squircle)">
    <rect x="8" y="8" width="112" height="112" rx="28" fill="url(#bg)"/>
    <rect x="8" y="8" width="112" height="112" fill="url(#shine)"/>
    <g filter="url(#shadow)">
      <path d="M38 66 L56 84 L92 44" fill="none" stroke="#FFFFFF" stroke-width="11" stroke-linecap="round" stroke-linejoin="round"/>
    </g>
    <circle cx="96" cy="94" r="6" fill="#93C5FD"/>
  </g>
</svg>`

	sanitized, err := ValidateAndSanitizeIconSVG(appleIcon)
	if err != nil {
		t.Fatalf("expected Apple-grade vector SVG to pass, got error: %v", err)
	}
	if !strings.HasPrefix(sanitized, "<svg ") || !strings.Contains(sanitized, `viewBox="0 0 128 128"`) {
		t.Fatalf("unexpected sanitized SVG: %s", sanitized)
	}
	if strings.Contains(sanitized, "<!--") {
		t.Fatalf("expected comments to be stripped from sanitized SVG")
	}

	rejected := []struct {
		name string
		svg  string
	}{
		{
			"emoji rocket",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><rect id="🚀" x="0" y="0" width="128" height="128"/></svg>`,
		},
		{
			"emoji xml entity",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><g id="&#x1F680;"><rect x="0" y="0" width="128" height="128"/></g></svg>`,
		},
		{
			"regional indicator flag",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><g data-flag="🇺🇸"><rect x="0" y="0" width="128" height="128"/></g></svg>`,
		},
		{
			"dingbat checkmark",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><g data-x="✅"><rect x="0" y="0" width="128" height="128"/></g></svg>`,
		},
		{
			"variation selector",
			"<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 128 128\"><g data-x=\"\uFE0F\"><rect x=\"0\" y=\"0\" width=\"128\" height=\"128\"/></g></svg>",
		},
		{
			"script tag",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><script>alert(1)</script><rect x="0" y="0" width="128" height="128"/></svg>`,
		},
		{
			"foreignObject",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><foreignObject width="128" height="128"></foreignObject></svg>`,
		},
		{
			"iframe",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><iframe src="https://evil.test"></iframe></svg>`,
		},
		{
			"style tag",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><style>.a{fill:red}</style><rect x="0" y="0" width="128" height="128"/></svg>`,
		},
		{
			"anchor tag",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><a href="#x"><rect x="0" y="0" width="128" height="128"/></a></svg>`,
		},
		{
			"onload attribute",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128" onload="alert(1)"><rect x="0" y="0" width="128" height="128"/></svg>`,
		},
		{
			"onclick attribute",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><rect onclick="x()" x="0" y="0" width="128" height="128"/></svg>`,
		},
		{
			"javascript uri",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><linearGradient href="javascript:alert(1)"/></svg>`,
		},
		{
			"data uri",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><rect fill="url(data:image/svg+xml;base64,AA==)" x="0" y="0" width="128" height="128"/></svg>`,
		},
		{
			"external https href",
			`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" viewBox="0 0 128 128"><linearGradient xlink:href="https://evil.example/g.svg#a"/></svg>`,
		},
		{
			"external url() fill",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><rect fill="url(https://evil.example/g#a)" x="0" y="0" width="128" height="128"/></svg>`,
		},
		{
			"wrong viewBox",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64"><rect x="0" y="0" width="64" height="64"/></svg>`,
		},
		{
			"missing viewBox",
			`<svg xmlns="http://www.w3.org/2000/svg"><rect x="0" y="0" width="128" height="128"/></svg>`,
		},
		{
			"oversized svg",
			`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 128 128"><path d="M0 0` + strings.Repeat(" L1 1", 5000) + `"/></svg>`,
		},
	}

	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateAndSanitizeIconSVG(tc.svg); err == nil {
				t.Fatalf("expected SVG case %q to be rejected, but it passed", tc.name)
			}
		})
	}
}
