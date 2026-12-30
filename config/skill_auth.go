package config

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"strconv"
	"strings"
)

// SkillAuth is the structured auth block a skill declares for its CLI/script.
// It is a declaration only: no credential value ever lives here.
// See docs/plan/skill-cli-credential-design.md §6.
type SkillAuth struct {
	// Mode is one of the SkillAuthMode* constants.
	Mode string `json:"mode"`
	// Provider is the credential provider id used in
	// POST /api/credentials/{provider}. Defaults to the skill id.
	Provider string `json:"provider,omitempty"`
	LoginURL string `json:"login_url,omitempty"`
	// Fields lists what the host form collects. Secret fields are the ones
	// written through the write-only endpoint; they never enter a Decision,
	// SSE frame, trace, or prompt.
	Fields []SkillAuthField `json:"fields,omitempty"`
	// Store declares where the credential is written. Only "file" is
	// supported; the path template is expanded per field key.
	Store  *SkillAuthStore `json:"store,omitempty"`
	Probe  *SkillAuthProbe `json:"probe,omitempty"`
	Verify *SkillAuthProbe `json:"verify,omitempty"`
	// RequiresEnv lists environment-variable names the skill's CLI needs set
	// (e.g. GH_TOKEN). Declaration only: at gate time the host checks presence
	// with os.LookupEnv; a missing variable blocks the step with the same
	// auth_required grant (MissingEnv names the gaps) instead of letting the
	// CLI fail mid-run. Names are validated by RequiresEnvNames.
	RequiresEnv []string `json:"requires_env,omitempty"`
	// DeviceCode declares how the host obtains a device-code prompt from the
	// CLI (mode == device_code). The host runs Cmd, parses its stdout for
	// verification_uri / user_code / expires_in and surfaces them in the
	// grant; the CLI owns polling and stores its own token — no token ever
	// reaches the host.
	DeviceCode *SkillDeviceCode `json:"device_code,omitempty"`
}

// SkillDeviceCode is the device-code prompt producer declaration (RFC 8628).
type SkillDeviceCode struct {
	// Cmd prints the verification URI + user code on stdout.
	Cmd string `json:"cmd"`
	// TimeoutSecs bounds Cmd; 0 uses the package default (15s).
	TimeoutSecs int `json:"timeout_secs,omitempty"`
}

// Supported SkillAuth.Mode values.
const (
	SkillAuthModeCredentialPaste  = "credential_paste"
	SkillAuthModeDeviceCode       = "device_code"
	SkillAuthModeTerminalTakeover = "terminal_takeover"
)

// SkillAuthField is one input the grant card collects.
type SkillAuthField struct {
	Key    string `json:"key"`
	Label  string `json:"label,omitempty"`
	Secret bool   `json:"secret,omitempty"`
}

// SkillAuthStore declares the on-disk destination of a credential.
type SkillAuthStore struct {
	// Type is "file". Other stores (keyring, CLI-owned) are not host-written.
	Type string `json:"type"`
	// Path is a "~/"-rooted template with exactly one "{key}" placeholder,
	// e.g. "~/.config/ima/{key}".
	Path string `json:"path"`
	// Mode is the octal file mode, default "0600". Group/other bits are refused.
	Mode string `json:"mode,omitempty"`
}

// SkillAuthProbe is a non-secret verification command.
type SkillAuthProbe struct {
	Cmd        string `json:"cmd"`
	ExpectExit int    `json:"expect_exit,omitempty"`
}

// CredentialProvider is the resolved, validated write target for one provider.
type CredentialProvider struct {
	Provider string
	// Dir is the "~/"-rooted directory template's directory part.
	Dir string
	// Files maps a field key to its file name inside Dir.
	Files map[string]string
	// Mode is the file mode to create credential files with.
	Mode fs.FileMode
}

var (
	credentialProviderIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	credentialFieldKeyRe   = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
)

var skillAuthEnvNameRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// RequiresEnvNames normalizes and validates the declared environment-variable
// names: trimmed, empty entries dropped, de-duplicated (order preserved), each
// matching [A-Za-z_][A-Za-z0-9_]*.
func (a *SkillAuth) RequiresEnvNames() ([]string, error) {
	if a == nil || len(a.RequiresEnv) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(a.RequiresEnv))
	out := make([]string, 0, len(a.RequiresEnv))
	for _, raw := range a.RequiresEnv {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !skillAuthEnvNameRe.MatchString(name) {
			return nil, fmt.Errorf("auth.requires_env declares invalid environment variable name %q", raw)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

// ProviderID returns the id this skill's credentials are filed under.
func (a *SkillAuth) ProviderID(skillID string) string {
	if a == nil {
		return ""
	}
	if p := strings.TrimSpace(a.Provider); p != "" {
		return p
	}
	return strings.TrimSpace(skillID)
}

// CredentialProvider resolves the write target for provider, or an error
// explaining why the declaration cannot be used. Caller may hold Mu; this
// method takes the read lock itself.
func (r *Registry) CredentialProvider(provider string) (*CredentialProvider, error) {
	if r == nil {
		return nil, errors.New("registry not available")
	}
	if !credentialProviderIDRe.MatchString(provider) {
		return nil, fmt.Errorf("unknown credential provider %q", provider)
	}
	r.Mu.RLock()
	defer r.Mu.RUnlock()
	for id, s := range r.Skills {
		if s == nil || s.Auth == nil {
			continue
		}
		if s.Auth.ProviderID(id) != provider {
			continue
		}
		return s.Auth.credentialProvider(provider)
	}
	return nil, fmt.Errorf("unknown credential provider %q", provider)
}

// credentialProvider validates the declared store and flattens it into a
// single-directory write target. Every field must share the template's
// directory; a template that varies the directory per key is refused.
func (a *SkillAuth) credentialProvider(provider string) (*CredentialProvider, error) {
	if a.Mode != SkillAuthModeCredentialPaste {
		return nil, fmt.Errorf("provider %q uses auth mode %q; only %s is host-writable",
			provider, a.Mode, SkillAuthModeCredentialPaste)
	}
	if a.Store == nil {
		return nil, fmt.Errorf("provider %q declares no store", provider)
	}
	if a.Store.Type != "file" {
		return nil, fmt.Errorf("provider %q store type %q is not host-writable; only \"file\" is supported",
			provider, a.Store.Type)
	}
	if len(a.Fields) == 0 {
		return nil, fmt.Errorf("provider %q declares no fields", provider)
	}

	mode, err := parseCredentialMode(a.Store.Mode)
	if err != nil {
		return nil, fmt.Errorf("provider %q: %w", provider, err)
	}

	tmpl := strings.TrimSpace(a.Store.Path)
	if !strings.HasPrefix(tmpl, "~/") {
		return nil, fmt.Errorf("provider %q store path must be \"~/\"-rooted", provider)
	}
	if strings.Count(tmpl, "{key}") != 1 {
		return nil, fmt.Errorf("provider %q store path must contain exactly one {key}", provider)
	}
	if strings.Contains(strings.ReplaceAll(tmpl, "{key}", ""), "{") {
		return nil, fmt.Errorf("provider %q store path contains an unsupported placeholder", provider)
	}
	if !strings.HasSuffix(tmpl, "/{key}") {
		return nil, fmt.Errorf("provider %q store path must end with /{key}", provider)
	}
	dirTmpl := strings.TrimSuffix(tmpl, "/{key}")
	for _, seg := range strings.Split(strings.TrimPrefix(dirTmpl, "~/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return nil, fmt.Errorf("provider %q store path has an empty or unsafe segment", provider)
		}
	}

	files := make(map[string]string, len(a.Fields))
	seen := make(map[string]bool, len(a.Fields))
	for _, f := range a.Fields {
		key := strings.TrimSpace(f.Key)
		if !credentialFieldKeyRe.MatchString(key) {
			return nil, fmt.Errorf("provider %q declares an invalid field key %q", provider, f.Key)
		}
		if seen[key] {
			return nil, fmt.Errorf("provider %q declares duplicate field %q", provider, key)
		}
		seen[key] = true
		name := path.Clean(strings.ReplaceAll(tmpl, "{key}", key))
		files[key] = path.Base(name)
	}

	return &CredentialProvider{
		Provider: provider,
		Dir:      dirTmpl,
		Files:    files,
		Mode:     mode,
	}, nil
}

// parseCredentialMode parses the declared octal mode. Empty means 0600.
// Group/other permissions are refused: a credential file must not be
// readable by anyone but the operator.
func parseCredentialMode(raw string) (fs.FileMode, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0o600, nil
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(raw, "0o"), 8, 32)
	if err != nil {
		return 0, fmt.Errorf("store mode %q is not octal", raw)
	}
	if n&0o077 != 0 {
		return 0, fmt.Errorf("store mode %q grants group/other permissions", raw)
	}
	return fs.FileMode(n), nil
}
