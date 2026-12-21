package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/daybeam/vortex/config"
	"github.com/daybeam/vortex/schemas"
	"github.com/daybeam/vortex/tools"
)

// ConfigHandler returns the current full configuration.
func (h *APIHandler) ConfigHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// audit P-MED-6: Marshal under RLock produces a consistent byte snapshot.
	// All post-processing (unmarshal, masking, response encoding) is done
	// outside the lock to minimize hold time. Deep-copying the Registry's 7+
	// maps of pointers for marshal-outside-lock would add O(n) copy cost under
	// the lock with marginal benefit since RLock already allows concurrent readers.
	h.App.Registry.Mu.RLock()
	data, _ := json.Marshal(h.App.Registry)
	layout := h.App.Registry.LayoutOrDefault()
	h.App.Registry.Mu.RUnlock()

	var cfg map[string]any
	json.Unmarshal(data, &cfg)

	// Registry struct has no JSON tags, so json.Marshal produces PascalCase
	// keys (Providers, MCPs, etc.). Frontend expects lowercase/snake_case.
	// Build a response with the correct key names.
	result := map[string]any{
		"default_provider":           cfg["DefaultProvider"],
		"default_embedding_provider": cfg["DefaultEmbeddingProvider"],
		"providers":                  cfg["Providers"],
		"skills":                     cfg["Skills"],
		"mcps":                       cfg["MCPs"],
		"roles":                      cfg["Roles"],
		"sops":                       cfg["SOPs"],
		"role_groups":                cfg["RoleGroups"],
		"system":                     cfg["System"],
		"swarm_mode_enabled":         cfg["SwarmModeEnabled"],
		"require_plan_review":        cfg["RequirePlanReview"],
		"enable_dynamic_role_gen":    cfg["EnableDynamicRoleGen"],
		"enable_ephemeral_role_gen":  cfg["EnableEphemeralRoleGen"],
		"provider_health":            cfg["ProviderHealth"],
		// AG-4: the declared navigation, or the built-in default.
		"layout": layout,
	}

	// audit O24-3: this used to mask providers.*.api_key and nothing else, so
	// MCP env credentials, named API keys and the system tokens were returned
	// verbatim by an endpoint public-tier callers reach.
	config.RedactConfigSecrets(result)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// RolesHandler returns the current roles.
func (h *APIHandler) RolesHandler(w http.ResponseWriter, r *http.Request) {
	h.App.Registry.Mu.RLock()
	defer h.App.Registry.Mu.RUnlock()
	var roles []config.Role
	for _, r := range h.App.Registry.Roles {
		if r != nil {
			roles = append(roles, *r)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(roles)
}

// SkillsHandler returns the current skills.
func (h *APIHandler) SkillsHandler(w http.ResponseWriter, r *http.Request) {
	h.App.Registry.Mu.RLock()
	defer h.App.Registry.Mu.RUnlock()
	var skills []config.Skill
	for _, s := range h.App.Registry.Skills {
		if s != nil {
			skills = append(skills, *s)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(skills)
}

// UpdateRoleHandler handles /api/config/update-role (POST).
func (h *APIHandler) UpdateRoleHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var role config.Role
	if err := json.NewDecoder(r.Body).Decode(&role); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if role.ID == "" {
		http.Error(w, "Role ID is required", http.StatusBadRequest)
		return
	}

	roleJSON, _ := json.Marshal(role)
	ops := []config.PatchOp{
		{Op: config.OpAdd, Path: "/roles/" + role.ID, Value: json.RawMessage(roleJSON)},
	}

	if err := h.App.Registry.CommitOps(ops, "api_user", ""); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// UpdateLayoutHandler handles /api/config/update-layout (POST).
//
// AG-4: the navigation is config. The body is a Layout declaration; it is
// validated against the closed component vocabulary before it is persisted, so
// a bad layout is rejected at write time instead of rendering an empty page.
func (h *APIHandler) UpdateLayoutHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var layout config.Layout
	if err := json.Unmarshal(body, &layout); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := layout.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	layoutJSON, _ := json.Marshal(layout)
	ops := []config.PatchOp{
		{Op: config.OpReplace, Path: "/layout", Value: json.RawMessage(layoutJSON)},
	}
	if err := h.App.Registry.CommitOps(ops, "api_user", ""); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "pages": len(layout.Pages)})
}

// UpdateSkillHandler handles /api/config/update-skill (POST).
func (h *APIHandler) UpdateSkillHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var sk config.Skill
	if err := json.NewDecoder(r.Body).Decode(&sk); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := config.ValidateAssetID(sk.ID); err != nil {
		http.Error(w, "Skill "+err.Error(), http.StatusBadRequest)
		return
	}
	actor := tools.CallerOwnerID(r.Context())
	if actor == "" {
		actor = "api_user"
	}
	if err := h.App.Registry.CommitWorkspaceAsset("skills", sk.ID, sk, "", actor, ""); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// UpdateMCPHandler handles /api/config/update-mcp (POST).
func (h *APIHandler) UpdateMCPHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var mcpDef config.MCPDef
	if err := json.NewDecoder(r.Body).Decode(&mcpDef); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if mcpDef.ID == "" || (mcpDef.URL == "" && mcpDef.Command == "") {
		http.Error(w, "MCP ID and at least one transport (url or command) are required", http.StatusBadRequest)
		return
	}

	mcpJSON, _ := json.Marshal(mcpDef)
	ops := []config.PatchOp{
		{Op: config.OpAdd, Path: "/mcps/" + mcpDef.ID, Value: json.RawMessage(mcpJSON)},
	}

	if err := h.App.Registry.CommitOps(ops, "api_user", ""); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// UpdateProviderHandler handles /api/config/update-provider (POST).
// UpdateProviderHandler handles /api/config/update-provider (POST).
//
// Q-21: this is an upsert. A name that does not exist is created; an existing
// name is overwritten field-by-field by whatever the caller sent, so the UI can
// edit one field without wiping the rest. Two guards keep a GET→POST round-trip
// from destroying a credential: an empty api_key (or the redaction sentinel)
// means "keep the stored value", and the sentinel is refused outright on
// create, where it could only mean the caller never had a key.
func (h *APIHandler) UpdateProviderHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Name string `json:"name"`
		config.ProviderConfig
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || req.ProviderConfig.Provider == "" || req.ProviderConfig.Model == "" {
		http.Error(w, "Provider name, type, and model are required", http.StatusBadRequest)
		return
	}
	// The name becomes a patch path segment; anything that could rewrite the
	// path (slashes, "~") or collide with JSON-pointer escaping is refused.
	if !providerNameRe.MatchString(req.Name) {
		http.Error(w, "Provider name must match [A-Za-z0-9._-]{1,64}", http.StatusBadRequest)
		return
	}

	h.App.Registry.Mu.RLock()
	existing := h.App.Registry.Providers[req.Name]
	h.App.Registry.Mu.RUnlock()

	merged := req.ProviderConfig
	created := existing == nil
	if created {
		if merged.APIKey == config.RedactedSecret {
			http.Error(w, "api_key cannot be the redaction placeholder on a new provider", http.StatusBadRequest)
			return
		}
	} else {
		merged = mergeProviderConfig(*existing, req.ProviderConfig)
	}

	providerJSON, _ := json.Marshal(merged)
	ops := []config.PatchOp{
		{Op: config.OpAdd, Path: "/providers/" + req.Name, Value: json.RawMessage(providerJSON)},
	}

	if err := h.App.Registry.CommitOps(ops, "api_user", ""); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "created": created})
}

var providerNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// mergeProviderConfig overlays the submitted (non-zero) fields onto the stored
// provider. Zero values mean "not submitted" so a partial edit keeps the rest;
// secrets never fall back to the redaction sentinel.
func mergeProviderConfig(cur, in config.ProviderConfig) config.ProviderConfig {
	out := cur
	if in.Provider != "" {
		out.Provider = in.Provider
	}
	if in.Model != "" {
		out.Model = in.Model
	}
	if in.BaseURL != "" {
		out.BaseURL = in.BaseURL
	}
	if in.APIKeyEnv != "" {
		out.APIKeyEnv = in.APIKeyEnv
	}
	if in.APIKey != "" && in.APIKey != config.RedactedSecret {
		out.APIKey = in.APIKey
	}
	if len(in.APIKeys) > 0 && !containsRedacted(in.APIKeys) {
		out.APIKeys = in.APIKeys
	}
	if len(in.Instances) > 0 {
		out.Instances = in.Instances
	}
	return out
}

func containsRedacted(keys []string) bool {
	for _, k := range keys {
		if k == config.RedactedSecret {
			return true
		}
	}
	return false
}

// UpdateGroupHandler handles /api/config/update-group (POST).
func (h *APIHandler) UpdateGroupHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var group config.RoleGroup
	if err := json.NewDecoder(r.Body).Decode(&group); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if group.ID == "" {
		http.Error(w, "Group ID is required", http.StatusBadRequest)
		return
	}

	groupJSON, _ := json.Marshal(group)
	ops := []config.PatchOp{
		{Op: config.OpAdd, Path: "/role_groups/" + group.ID, Value: json.RawMessage(groupJSON)},
	}

	if err := h.App.Registry.CommitOps(ops, "api_user", ""); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// UpdateSOPHandler handles /api/config/update-sop (POST).
func (h *APIHandler) UpdateSOPHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var sop schemas.SOP
	if err := json.NewDecoder(r.Body).Decode(&sop); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := config.ValidateAssetID(sop.ID); err != nil {
		http.Error(w, "SOP "+err.Error(), http.StatusBadRequest)
		return
	}
	actor := tools.CallerOwnerID(r.Context())
	if actor == "" {
		actor = "api_user"
	}
	if err := h.App.Registry.CommitWorkspaceAsset("sops", sop.ID, sop, "", actor, ""); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// UpdateSystemHandler handles /api/config/update-system (POST).
// systemFieldSpec describes a single updatable system config field.
// Adding a new field only requires appending to systemFieldSpecs — no
// changes to UpdateSystemHandler itself.
type systemFieldSpec struct {
	JSONKey   string
	PatchPath string
	Validate  func(json.RawMessage) error // optional; called before generating PatchOp
}

// systemFieldSpecs is the registry of all updatable system config fields.
// Each entry maps a JSON request key to its JSON Patch path, with an
// optional validator for fields that need pre-write checks (e.g. api_keys).
var systemFieldSpecs = []systemFieldSpec{
	{"confidence_threshold", "/system/confidence_threshold", nil},
	{"max_decision_outcomes", "/system/max_decision_outcomes", nil},
	{"max_context_keep", "/system/max_context_keep", nil},
	{"default_jit_ttl", "/system/default_jit_ttl", nil},
	{"swarm_fallback_delay", "/system/swarm_fallback_delay", nil},
	{"bookmarks", "/system/bookmarks", nil},
	{"external_interceptors", "/system/external_interceptors", nil},
	{"swarm_mode_enabled", "/swarm_mode_enabled", nil},
	{"delegation_mode", "/system/delegation_mode", nil},
	{"require_plan_review", "/require_plan_review", nil},
	{"api_keys", "/system/api_keys", validateNamedAPIKeysRaw},
}

func (h *APIHandler) UpdateSystemHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Parse the body as a raw key→JSON map so we can distinguish fields the
	// caller actually sent from zero-valued defaults. This is the same
	// present-detection logic as before, just without the intermediate struct.
	var present map[string]json.RawMessage
	if err := json.Unmarshal(body, &present); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var ops []config.PatchOp
	for _, spec := range systemFieldSpecs {
		raw, ok := present[spec.JSONKey]
		if !ok {
			continue
		}
		if spec.Validate != nil {
			if err := spec.Validate(raw); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		ops = append(ops, config.PatchOp{Op: config.OpReplace, Path: spec.PatchPath, Value: raw})
	}

	_, writesKeys := present["api_keys"]

	if len(ops) > 0 {
		if err := h.App.Registry.CommitOps(ops, "api_user", ""); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}

	resp := map[string]any{"ok": true}
	if writesKeys {
		// Both auth middlewares snapshot the named-key slice when they are
		// built (main_web.go:741/750, auth_desktop.go:118) and keep no lock of
		// their own, so a key written now is durable but refused until restart.
		resp["restart_required"] = true
		resp["note"] = "named API keys are read at startup; restart the engine for the new set to be accepted"
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// validateNamedAPIKeys rejects entries the middleware would silently ignore and
// the redaction sentinel, which is what a GET→POST round-trip sends back.
// Duplicate keys are refused because lookup is first-match.
func validateNamedAPIKeys(keys []config.NamedAPIKey) error {
	seen := make(map[string]bool, len(keys))
	for i, k := range keys {
		if k.Key == "" {
			return fmt.Errorf("api_keys[%d]: key is required", i)
		}
		if k.Key == config.RedactedSecret {
			return fmt.Errorf("api_keys[%d]: key is the placeholder GET /api/config returns; send the real key", i)
		}
		switch k.Tier {
		case "", "admin", "public":
		default:
			return fmt.Errorf("api_keys[%d]: tier must be \"admin\" or \"public\", got %q", i, k.Tier)
		}
		if k.Tier != "admin" && strings.TrimSpace(k.OwnerID) == "" {
			return fmt.Errorf("api_keys[%d]: owner_id is required for a public key", i)
		}
		if seen[k.Key] {
			return fmt.Errorf("api_keys[%d]: duplicate key", i)
		}
		seen[k.Key] = true
	}
	return nil
}

// validateNamedAPIKeysRaw unmarshals raw JSON into []NamedAPIKey and delegates
// to validateNamedAPIKeys. Used as the Validate callback in systemFieldSpecs.
func validateNamedAPIKeysRaw(raw json.RawMessage) error {
	var keys []config.NamedAPIKey
	if err := json.Unmarshal(raw, &keys); err != nil {
		return err
	}
	return validateNamedAPIKeys(keys)
}

// MCPsHandler handles GET /api/mcps — list all MCPs (static + dynamic).
func (h *APIHandler) MCPsHandler(w http.ResponseWriter, r *http.Request) {
	h.App.Registry.Mu.RLock()
	defer h.App.Registry.Mu.RUnlock()

	type mcpInfo struct {
		ID             string   `json:"id"`
		URL            string   `json:"url,omitempty"`
		Command        string   `json:"command,omitempty"`
		AvailableTools []string `json:"available_tools,omitempty"`
		Source         string   `json:"source"`
		Trusted        bool     `json:"trusted"`
		Domain         string   `json:"domain,omitempty"`
	}

	var mcps []mcpInfo
	for id, m := range h.App.Registry.MCPs {
		if m == nil {
			continue
		}
		mcps = append(mcps, mcpInfo{
			ID: id, URL: m.URL, Command: m.Command,
			AvailableTools: m.AvailableTools, Source: "static",
			Trusted: m.Trusted, Domain: m.Domain,
		})
	}
	for id, m := range h.App.Registry.DynamicMCPs {
		if m == nil {
			continue
		}
		mcps = append(mcps, mcpInfo{
			ID: id, URL: m.URL, Command: m.Command,
			AvailableTools: m.AvailableTools, Source: "dynamic",
			Trusted: m.Trusted, Domain: m.Domain,
		})
	}
	if mcps == nil {
		mcps = []mcpInfo{}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(mcps)
}
