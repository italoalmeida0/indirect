package apps

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	MaxIconSVGBytes = 20 * 1024
	MinMemoryMB     = 32
	MaxMemoryMB     = 1024
	DefaultMemoryMB = 128
	DefaultIdleSec  = 300
	MaxIdleSec      = 86400
)

var (
	reAppID        = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,47}$`)
	reScheduleID   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	reSecretName   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,63}$`)
	reDomainPat    = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)
	reEventHandler = regexp.MustCompile(`(?i)^on[a-z]+$`)
	reInternalID   = regexp.MustCompile(`^#[A-Za-z_][A-Za-z0-9_.:-]*$`)
	reURLFunc      = regexp.MustCompile(`(?i)url\s*\(([^)]*)\)`)
	reAttrName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.:-]*$`)
)

// ValidateAppID validates a Personal App ID slug (`^[a-z0-9][a-z0-9-]{1,47}$`).
func ValidateAppID(id string) error {
	if !reAppID.MatchString(id) {
		return fmt.Errorf("invalid app id %q: must match ^[a-z0-9][a-z0-9-]{1,47}$", id)
	}
	return nil
}

// ValidateManifest validates and normalizes an AppManifest in place.
func ValidateManifest(m *AppManifest) error {
	if m == nil {
		return errors.New("manifest is required")
	}
	if m.SchemaVersion == 0 {
		m.SchemaVersion = CurrentManifestSchemaVersion
	}
	if m.SchemaVersion != CurrentManifestSchemaVersion {
		return fmt.Errorf("unsupported manifest schemaVersion %d (expected %d)", m.SchemaVersion, CurrentManifestSchemaVersion)
	}

	m.ID = strings.TrimSpace(m.ID)
	if err := ValidateAppID(m.ID); err != nil {
		return err
	}

	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		return errors.New("manifest.name is required")
	}
	if utf8.RuneCountInString(m.Name) > 80 {
		return errors.New("manifest.name exceeds 80 characters")
	}

	m.Description = strings.TrimSpace(m.Description)
	if utf8.RuneCountInString(m.Description) > 500 {
		return errors.New("manifest.description exceeds 500 characters")
	}

	switch m.Category {
	case CategoryGames, CategoryDashboards, CategoryProductivity, CategoryAITools, CategoryUtilities, CategoryMedia:
	default:
		return fmt.Errorf("invalid manifest.category %q", m.Category)
	}

	m.Accent = strings.TrimSpace(m.Accent)
	if len(m.Accent) > 64 {
		return errors.New("manifest.accent exceeds 64 characters")
	}

	m.Icon = strings.TrimSpace(m.Icon)
	if m.Icon == "" {
		m.Icon = "icon.svg"
	}
	if err := validateRelativeAssetPath(m.Icon, "manifest.icon"); err != nil {
		return err
	}
	if !strings.HasSuffix(strings.ToLower(m.Icon), ".svg") {
		return fmt.Errorf("manifest.icon %q must be an .svg file", m.Icon)
	}

	m.Version = strings.TrimSpace(m.Version)
	if m.Version == "" {
		m.Version = "1.0.0"
	}
	if len(m.Version) > 32 {
		return errors.New("manifest.version exceeds 32 characters")
	}

	m.Frontend.Entry = strings.TrimSpace(m.Frontend.Entry)
	m.Frontend.Entry = strings.TrimPrefix(m.Frontend.Entry, "./")
	m.Frontend.Entry = strings.TrimPrefix(m.Frontend.Entry, "frontend/")
	m.Frontend.Entry = strings.TrimPrefix(m.Frontend.Entry, "./")
	if m.Frontend.Entry == "" {
		m.Frontend.Entry = "App.tsx"
	}
	if err := validateRelativeAssetPath(m.Frontend.Entry, "manifest.frontend.entry"); err != nil {
		return err
	}
	m.Frontend.Layout = strings.TrimSpace(m.Frontend.Layout)

	if m.Backend.Mode == "" {
		m.Backend.Mode = BackendNone
	}
	switch m.Backend.Mode {
	case BackendNone, BackendOnDemand, BackendAlwaysOn:
	default:
		return fmt.Errorf("invalid manifest.backend.mode %q", m.Backend.Mode)
	}

	m.Backend.Entry = strings.TrimSpace(m.Backend.Entry)
	m.Backend.Entry = strings.TrimPrefix(m.Backend.Entry, "./")
	m.Backend.Entry = strings.TrimPrefix(m.Backend.Entry, "backend/")
	m.Backend.Entry = strings.TrimPrefix(m.Backend.Entry, "./")
	if m.Backend.Mode != BackendNone {
		if m.Backend.Entry == "" {
			m.Backend.Entry = "server.js"
		}
		if err := validateRelativeAssetPath(m.Backend.Entry, "manifest.backend.entry"); err != nil {
			return err
		}
		if m.Backend.MemoryMB == 0 {
			m.Backend.MemoryMB = DefaultMemoryMB
		}
		if m.Backend.MemoryMB < MinMemoryMB || m.Backend.MemoryMB > MaxMemoryMB {
			return fmt.Errorf("manifest.backend.memoryMB must be between %d and %d, got %d", MinMemoryMB, MaxMemoryMB, m.Backend.MemoryMB)
		}
		if m.Backend.Mode == BackendOnDemand && m.Backend.IdleTimeoutSec == 0 {
			m.Backend.IdleTimeoutSec = DefaultIdleSec
		}
		if m.Backend.IdleTimeoutSec < 0 || m.Backend.IdleTimeoutSec > MaxIdleSec {
			return fmt.Errorf("manifest.backend.idleTimeoutSec must be between 0 and %d, got %d", MaxIdleSec, m.Backend.IdleTimeoutSec)
		}
	} else {
		if m.Backend.MemoryMB != 0 && (m.Backend.MemoryMB < MinMemoryMB || m.Backend.MemoryMB > MaxMemoryMB) {
			return fmt.Errorf("manifest.backend.memoryMB must be between %d and %d, got %d", MinMemoryMB, MaxMemoryMB, m.Backend.MemoryMB)
		}
		if m.Backend.IdleTimeoutSec < 0 || m.Backend.IdleTimeoutSec > MaxIdleSec {
			return fmt.Errorf("manifest.backend.idleTimeoutSec must be between 0 and %d, got %d", MaxIdleSec, m.Backend.IdleTimeoutSec)
		}
		if len(m.Backend.Schedules) > 0 {
			return errors.New("manifest.backend.schedules requires backend.mode != \"none\"")
		}
	}

	seenSched := make(map[string]struct{}, len(m.Backend.Schedules))
	for i := range m.Backend.Schedules {
		s := &m.Backend.Schedules[i]
		s.ID = strings.TrimSpace(s.ID)
		if !reScheduleID.MatchString(s.ID) {
			return fmt.Errorf("invalid schedule id %q", s.ID)
		}
		if _, dup := seenSched[s.ID]; dup {
			return fmt.Errorf("duplicate schedule id %q", s.ID)
		}
		seenSched[s.ID] = struct{}{}

		parsed, err := ParseCron(s.Cron)
		if err != nil {
			return fmt.Errorf("schedule %q: %w", s.ID, err)
		}
		s.Cron = parsed.Expr

		s.Handler = strings.TrimSpace(s.Handler)
		if s.Handler == "" {
			s.Handler = s.ID
		}
		s.Label = strings.TrimSpace(s.Label)
	}

	if err := NormalizeCapabilities(&m.Capabilities); err != nil {
		return err
	}
	return nil
}

func validateRelativeAssetPath(p, field string) error {
	if p == "" {
		return fmt.Errorf("%s is required", field)
	}
	if strings.ContainsRune(p, '\x00') || strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%s %q contains invalid characters", field, p)
	}
	if strings.HasPrefix(p, "/") || filepath.IsAbs(p) {
		return fmt.Errorf("%s %q must be a relative path", field, p)
	}
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return fmt.Errorf("%s %q escapes app directory", field, p)
	}
	return nil
}

// NormalizeCapabilities validates and canonicalizes an AppCapabilities struct in place.
func NormalizeCapabilities(c *AppCapabilities) error {
	if c == nil {
		return nil
	}

	// Filesystem mode & rules.
	if c.FS.Mode == "" {
		c.FS.Mode = FsModeSandbox
	}
	switch c.FS.Mode {
	case FsModeSandbox, FsModeFolders, FsModeFullPC:
	default:
		return fmt.Errorf("invalid capabilities.fs.mode %q", c.FS.Mode)
	}

	if len(c.FS.Paths) > 0 {
		merged := make(map[string]string, len(c.FS.Paths))
		order := make([]string, 0, len(c.FS.Paths))
		for _, rule := range c.FS.Paths {
			p := strings.TrimSpace(rule.Path)
			if p == "" || strings.ContainsRune(p, '\x00') {
				return fmt.Errorf("invalid capabilities.fs.paths entry %q", rule.Path)
			}
			access := strings.TrimSpace(rule.Access)
			if access == "" {
				access = "read"
			}
			if access != "read" && access != "read-write" {
				return fmt.Errorf("invalid capabilities.fs.paths access %q for %q (must be \"read\" or \"read-write\")", rule.Access, p)
			}
			prev, exists := merged[p]
			if !exists {
				order = append(order, p)
				merged[p] = access
			} else if prev != "read-write" && access == "read-write" {
				merged[p] = "read-write"
			}
		}
		sort.Strings(order)
		out := make([]AppFsPathRule, 0, len(order))
		for _, p := range order {
			out = append(out, AppFsPathRule{Path: p, Access: merged[p]})
		}
		c.FS.Paths = out
	}
	if c.FS.Mode == FsModeFolders && len(c.FS.Paths) == 0 {
		return errors.New("capabilities.fs.mode \"folders\" requires at least one entry in capabilities.fs.paths")
	}

	// Network domains.
	if len(c.Network.Domains) > 0 {
		seen := make(map[string]struct{}, len(c.Network.Domains))
		out := make([]string, 0, len(c.Network.Domains))
		for _, d := range c.Network.Domains {
			norm := strings.ToLower(strings.TrimSpace(d))
			norm = strings.TrimSuffix(norm, ".")
			if norm == "" || !reDomainPat.MatchString(norm) {
				return fmt.Errorf("invalid capabilities.network.domains entry %q", d)
			}
			if _, ok := seen[norm]; !ok {
				seen[norm] = struct{}{}
				out = append(out, norm)
			}
		}
		sort.Strings(out)
		c.Network.Domains = out
	}

	// Secrets.
	if len(c.Secrets) > 0 {
		seen := make(map[string]struct{}, len(c.Secrets))
		out := make([]string, 0, len(c.Secrets))
		for _, s := range c.Secrets {
			name := strings.TrimSpace(s)
			if !reSecretName.MatchString(name) {
				return fmt.Errorf("invalid capabilities.secrets entry %q", s)
			}
			if _, ok := seen[name]; !ok {
				seen[name] = struct{}{}
				out = append(out, name)
			}
		}
		sort.Strings(out)
		c.Secrets = out
	}

	return nil
}

// CapabilitiesRequireApproval reports whether declared requests any privileged
// capability beyond what has already been approved in granted.
// Pure sandboxed storage (`Storage: true`, `FS.Mode: "sandbox"`) never requires approval.
func CapabilitiesRequireApproval(declared, granted AppCapabilities) bool {
	if declared.AI && !granted.AI {
		return true
	}
	if declared.Notifications && !granted.Notifications {
		return true
	}
	if declared.Shell && !granted.Shell {
		return true
	}

	// Network diff.
	if declared.Network.AllowAllHttps && !granted.Network.AllowAllHttps {
		return true
	}
	if declared.Network.LocalNetwork && !granted.Network.LocalNetwork {
		return true
	}
	if len(declared.Network.Domains) > 0 && !granted.Network.AllowAllHttps {
		for _, d := range declared.Network.Domains {
			if !domainCoveredBy(strings.ToLower(strings.TrimSpace(d)), granted.Network.Domains) {
				return true
			}
		}
	}

	// Filesystem diff.
	declMode := declared.FS.Mode
	if declMode == "" {
		declMode = FsModeSandbox
	}
	grantMode := granted.FS.Mode
	if grantMode == "" {
		grantMode = FsModeSandbox
	}
	switch declMode {
	case FsModeSandbox:
		// Always allowed.
	case FsModeFullPC:
		if grantMode != FsModeFullPC {
			return true
		}
	case FsModeFolders:
		if grantMode != FsModeFullPC {
			if grantMode != FsModeFolders {
				return true
			}
			for _, req := range declared.FS.Paths {
				if !fsPathRuleCoveredBy(req, granted.FS.Paths) {
					return true
				}
			}
		}
	}

	// Secrets diff.
	if len(declared.Secrets) > 0 {
		grantSecrets := make(map[string]struct{}, len(granted.Secrets))
		for _, s := range granted.Secrets {
			grantSecrets[strings.TrimSpace(s)] = struct{}{}
		}
		for _, s := range declared.Secrets {
			if _, ok := grantSecrets[strings.TrimSpace(s)]; !ok {
				return true
			}
		}
	}

	return false
}

func domainCoveredBy(req string, granted []string) bool {
	req = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(req), "."))
	for _, g := range granted {
		gp := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(g), "."))
		if gp == "" {
			continue
		}
		if gp == req {
			return true
		}
		if strings.HasPrefix(gp, "*.") {
			suffix := gp[1:] // ".example.com"
			if strings.HasSuffix(req, suffix) && len(req) > len(suffix) {
				return true
			}
		}
	}
	return false
}

func normalizeFsRulePath(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = expandTildePath(stripWindowsExtendedPrefix(s))
	if abs, err := filepath.Abs(s); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(s)
}

func fsPathRuleCoveredBy(req AppFsPathRule, granted []AppFsPathRule) bool {
	reqPath := normalizeFsRulePath(req.Path)
	if reqPath == "" {
		return false
	}
	reqAccess := strings.TrimSpace(req.Access)
	if reqAccess == "" {
		reqAccess = "read"
	}
	for _, g := range granted {
		gPath := normalizeFsRulePath(g.Path)
		if gPath == "" {
			continue
		}
		gAccess := strings.TrimSpace(g.Access)
		if gAccess == "" {
			gAccess = "read"
		}
		// Match exact path or any subpath under a granted parent (case-insensitive on Windows).
		if !isUnderPath(gPath, reqPath) {
			continue
		}
		if gAccess == "read-write" || reqAccess == "read" {
			return true
		}
	}
	return false
}

// allowedSVGElements is the strict allowlist of Apple-grade vector icon elements.
var allowedSVGElements = map[string]bool{
	"svg":            true,
	"defs":           true,
	"linearGradient": true,
	"radialGradient": true,
	"stop":           true,
	"filter":         true,
	"feDropShadow":   true,
	"feGaussianBlur": true,
	"feOffset":       true,
	"feMerge":        true,
	"feMergeNode":    true,
	"feComposite":    true,
	"feColorMatrix":  true,
	"clipPath":       true,
	"mask":           true,
	"g":              true,
	"rect":           true,
	"circle":         true,
	"ellipse":        true,
	"path":           true,
	"polygon":        true,
	"polyline":       true,
	"line":           true,
}

// ValidateAndSanitizeIconSVG enforces bespoke vector SVG icon rules:
//   - Valid XML rooted at `<svg ... viewBox="0 0 128 128" ...>`, max 20 KB.
//   - Strictly rejects emojis, pictographs, regional indicators, dingbats, and
//     variation selectors anywhere in raw or decoded SVG text.
//   - Strictly rejects script/foreignObject/iframe/object/embed/style/a, inline
//     `on*=` handlers, `javascript:`/`data:` URIs, and external `http(s)://`
//     references (allowing internal `#id` gradient/clip/filter references).
//   - Allows only the clean Apple-grade vector SVG element subset.
func ValidateAndSanitizeIconSVG(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("icon SVG is empty")
	}
	if len(trimmed) > MaxIconSVGBytes {
		return "", fmt.Errorf("icon SVG exceeds %d byte limit (%d bytes)", MaxIconSVGBytes, len(trimmed))
	}
	if !utf8.ValidString(trimmed) {
		return "", errors.New("icon SVG is not valid UTF-8")
	}
	if err := rejectForbiddenUnicode(trimmed); err != nil {
		return "", err
	}

	lowerRaw := strings.ToLower(trimmed)
	for _, banned := range []string{"<!doctype", "<!entity", "<?xml-stylesheet", "<![cdata["} {
		if strings.Contains(lowerRaw, banned) {
			return "", fmt.Errorf("icon SVG contains disallowed construct %s", banned)
		}
	}

	dec := xml.NewDecoder(strings.NewReader(trimmed))
	dec.Strict = true
	dec.Entity = map[string]string{}

	var out bytes.Buffer
	depth := 0
	sawRoot := false
	hasXlink := false
	var stack []string

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("invalid icon SVG XML: %w", err)
		}

		switch t := tok.(type) {
		case xml.ProcInst:
			if !strings.EqualFold(t.Target, "xml") {
				return "", fmt.Errorf("disallowed XML processing instruction %q", t.Target)
			}
			// Strip XML declaration from normalized inline SVG output.
		case xml.Directive:
			return "", errors.New("disallowed XML directive in icon SVG")
		case xml.Comment:
			// Strip comments cleanly after checking for disallowed unicode.
			if err := rejectForbiddenUnicode(string(t)); err != nil {
				return "", err
			}
		case xml.CharData:
			text := string(t)
			if err := rejectForbiddenUnicode(text); err != nil {
				return "", err
			}
			if strings.TrimSpace(text) != "" {
				return "", errors.New("icon SVG must contain vector geometry only (unexpected text content)")
			}
		case xml.StartElement:
			tag := t.Name.Local
			if t.Name.Space != "" && t.Name.Space != "http://www.w3.org/2000/svg" {
				return "", fmt.Errorf("disallowed XML namespace %q on <%s>", t.Name.Space, tag)
			}
			if !allowedSVGElements[tag] {
				return "", fmt.Errorf("disallowed SVG element <%s>", tag)
			}
			if depth == 0 {
				if sawRoot {
					return "", errors.New("icon SVG must have a single root <svg> element")
				}
				if tag != "svg" {
					return "", fmt.Errorf("icon SVG root element must be <svg>, got <%s>", tag)
				}
				sawRoot = true
			} else if tag == "svg" {
				return "", errors.New("nested <svg> elements are not allowed in icon SVG")
			}

			var cleanAttrs []xml.Attr
			hasViewBox := false
			hasXmlns := false

			for _, attr := range t.Attr {
				if err := rejectForbiddenUnicode(attr.Name.Local); err != nil {
					return "", err
				}
				if err := rejectForbiddenUnicode(attr.Value); err != nil {
					return "", err
				}

				attrName := attr.Name.Local
				attrSpace := attr.Name.Space

				// Normalize namespace declarations.
				if attrSpace == "" && attrName == "xmlns" {
					if strings.TrimSpace(attr.Value) != "http://www.w3.org/2000/svg" {
						return "", fmt.Errorf("disallowed xmlns %q", attr.Value)
					}
					hasXmlns = true
					cleanAttrs = append(cleanAttrs, xml.Attr{Name: xml.Name{Local: "xmlns"}, Value: "http://www.w3.org/2000/svg"})
					continue
				}
				if attrSpace == "xmlns" && attrName == "xlink" {
					if strings.TrimSpace(attr.Value) != "http://www.w3.org/1999/xlink" {
						return "", fmt.Errorf("disallowed xmlns:xlink %q", attr.Value)
					}
					hasXlink = true
					cleanAttrs = append(cleanAttrs, xml.Attr{Name: xml.Name{Local: "xmlns:xlink"}, Value: "http://www.w3.org/1999/xlink"})
					continue
				}
				if attrSpace == "xmlns" {
					return "", fmt.Errorf("disallowed XML namespace prefix xmlns:%s", attrName)
				}

				qualifiedName := attrName
				if attrSpace != "" {
					if attrSpace == "http://www.w3.org/1999/xlink" && attrName == "href" {
						qualifiedName = "xlink:href"
						hasXlink = true
					} else {
						return "", fmt.Errorf("disallowed attribute namespace %q for %q", attrSpace, attrName)
					}
				}

				if !reAttrName.MatchString(qualifiedName) {
					return "", fmt.Errorf("invalid SVG attribute name %q", qualifiedName)
				}
				if reEventHandler.MatchString(attrName) {
					return "", fmt.Errorf("disallowed event handler attribute %q", qualifiedName)
				}
				if strings.EqualFold(attrName, "style") {
					if err := validateSafeSVGStyle(attr.Value); err != nil {
						return "", err
					}
				}
				if err := validateSafeSVGAttrValue(qualifiedName, attr.Value); err != nil {
					return "", err
				}

				val := attr.Value
				if depth == 0 && attrName == "viewBox" {
					if !isValid128ViewBox(val) {
						return "", fmt.Errorf("icon SVG root must specify viewBox=\"0 0 128 128\", got %q", val)
					}
					val = "0 0 128 128"
					hasViewBox = true
				}
				cleanAttrs = append(cleanAttrs, xml.Attr{Name: xml.Name{Local: qualifiedName}, Value: val})
			}

			if depth == 0 {
				if !hasViewBox {
					return "", errors.New("icon SVG root must specify viewBox=\"0 0 128 128\"")
				}
				if !hasXmlns {
					cleanAttrs = append([]xml.Attr{{Name: xml.Name{Local: "xmlns"}, Value: "http://www.w3.org/2000/svg"}}, cleanAttrs...)
				}
			}

			out.WriteByte('<')
			out.WriteString(tag)
			for _, a := range cleanAttrs {
				out.WriteByte(' ')
				out.WriteString(a.Name.Local)
				out.WriteString(`="`)
				_ = xml.EscapeText(&out, []byte(a.Value))
				out.WriteByte('"')
			}
			out.WriteByte('>')
			stack = append(stack, tag)
			depth++

		case xml.EndElement:
			if depth == 0 || len(stack) == 0 {
				return "", errors.New("unexpected closing tag in icon SVG")
			}
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			depth--
			out.WriteString("</")
			out.WriteString(top)
			out.WriteByte('>')
		}
	}

	if !sawRoot || depth != 0 {
		return "", errors.New("incomplete icon SVG document")
	}

	res := out.String()
	// If xlink:href was used without xmlns:xlink on root, ensure valid XML by injecting xmlns:xlink.
	if hasXlink && !strings.Contains(res, `xmlns:xlink="http://www.w3.org/1999/xlink"`) {
		res = strings.Replace(res, "<svg ", `<svg xmlns:xlink="http://www.w3.org/1999/xlink" `, 1)
	}
	if len(res) > MaxIconSVGBytes {
		return "", fmt.Errorf("sanitized icon SVG exceeds %d byte limit", MaxIconSVGBytes)
	}
	return res, nil
}

func isValid128ViewBox(v string) bool {
	cleaned := strings.ReplaceAll(strings.TrimSpace(v), ",", " ")
	fields := strings.Fields(cleaned)
	if len(fields) != 4 {
		return false
	}
	want := [4]float64{0, 0, 128, 128}
	for i, f := range fields {
		n, err := strconv.ParseFloat(f, 64)
		if err != nil || n != want[i] {
			return false
		}
	}
	return true
}

func validateSafeSVGAttrValue(attrName, val string) error {
	compact := stripWhitespaceAndControls(strings.ToLower(val))
	for _, banned := range []string{"javascript:", "vbscript:", "data:", "expression("} {
		if strings.Contains(compact, banned) {
			return fmt.Errorf("disallowed value in attribute %q (%s)", attrName, banned)
		}
	}

	lowerAttr := strings.ToLower(attrName)
	if lowerAttr == "href" || lowerAttr == "xlink:href" {
		v := strings.TrimSpace(val)
		if !reInternalID.MatchString(v) {
			return fmt.Errorf("attribute %q must reference an internal #id, got %q", attrName, val)
		}
		return nil
	}

	// Any url(...) reference (e.g. fill="url(#g)", filter="url(#f)") must target an internal #id only.
	if matches := reURLFunc.FindAllStringSubmatch(val, -1); len(matches) > 0 {
		for _, m := range matches {
			inner := strings.TrimSpace(strings.Trim(m[1], `"'`))
			if !reInternalID.MatchString(inner) {
				return fmt.Errorf("disallowed url() reference %q in attribute %q (only internal #id allowed)", inner, attrName)
			}
		}
	}

	// Reject external http:// or https:// URLs in any non-xmlns attribute.
	if strings.Contains(compact, "http://") || strings.Contains(compact, "https://") {
		return fmt.Errorf("disallowed external URL in attribute %q", attrName)
	}
	return nil
}

func validateSafeSVGStyle(val string) error {
	compact := stripWhitespaceAndControls(strings.ToLower(val))
	for _, banned := range []string{"@import", "behavior:", "-moz-binding", "expression(", "javascript:", "data:", "http://", "https://"} {
		if strings.Contains(compact, banned) {
			return fmt.Errorf("disallowed style rule (%s)", banned)
		}
	}
	return nil
}

func stripWhitespaceAndControls(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r <= 0x20 || r == 0x7F {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func rejectForbiddenUnicode(s string) error {
	for _, r := range s {
		if isForbiddenIconRune(r) {
			return fmt.Errorf("icon SVG contains disallowed emoji/pictographic/symbol character U+%04X", r)
		}
	}
	return nil
}

// isForbiddenIconRune rejects emojis, pictographs, regional indicators,
// dingbats, variation selectors, ZWJ/keycap combiners, and tag characters.
func isForbiddenIconRune(r rune) bool {
	switch {
	case r < 0x20 && r != '\t' && r != '\n' && r != '\r':
		return true
	case r == 0x00A9 || r == 0x00AE:
		return true
	case r == 0x200D || r == 0x203C || r == 0x2049 || r == 0x20E3:
		return true
	case r == 0x2122 || r == 0x2139 || (r >= 0x2194 && r <= 0x2199) || (r >= 0x21A9 && r <= 0x21AA):
		return true
	case (r >= 0x231A && r <= 0x231B) || r == 0x2328 || r == 0x23CF || (r >= 0x23E9 && r <= 0x23FA):
		return true
	case r == 0x24C2:
		return true
	case (r >= 0x25AA && r <= 0x25AB) || r == 0x25B6 || r == 0x25C0 || (r >= 0x25FB && r <= 0x25FE):
		return true
	case r >= 0x2600 && r <= 0x26FF: // Miscellaneous Symbols
		return true
	case r >= 0x2700 && r <= 0x27BF: // Dingbats
		return true
	case (r >= 0x2934 && r <= 0x2935) || (r >= 0x2B05 && r <= 0x2B07) || (r >= 0x2B1B && r <= 0x2B1C) || r == 0x2B50 || r == 0x2B55:
		return true
	case r == 0x3030 || r == 0x303D || r == 0x3297 || r == 0x3299:
		return true
	case r >= 0xFE00 && r <= 0xFE0F: // Variation Selectors
		return true
	case r >= 0x1F000 && r <= 0x1FAFF: // Mahjong, Regional Indicators (1F1E6-1F1FF), Pictographs, Emoticons, Dingbats, Transport, Extended Pictographs
		return true
	case r >= 0xE0000 && r <= 0xE007F: // Tag characters (used in flag emojis)
		return true
	case r >= 0xE0100 && r <= 0xE01EF: // Variation Selectors Supplement
		return true
	}
	return false
}
