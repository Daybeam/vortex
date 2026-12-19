package core

import (
	"github.com/daybeam/vortex/schemas"
)

// parseToolAnnotations extracts the MCP standard "annotations" object from
// a raw tools/list entry. Returns nil when absent — the host treats
// unannotated tools as potentially destructive (fail-closed default).
func parseToolAnnotations(t map[string]any) *schemas.ToolAnnotations {
	raw, ok := t["annotations"]
	if !ok || raw == nil {
		return nil
	}
	a, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	ann := &schemas.ToolAnnotations{}
	if v, ok := a["title"].(string); ok {
		ann.Title = v
	}
	ann.ReadOnlyHint, _ = a["readOnlyHint"].(bool)
	ann.DestructiveHint, _ = a["destructiveHint"].(bool)
	ann.IdempotentHint, _ = a["idempotentHint"].(bool)
	ann.OpenWorldHint, _ = a["openWorldHint"].(bool)
	return ann
}

// parseToolMeta copies the raw tools/list _meta object for host-side
// passthrough (interaction slot / catalog / control). Returns nil when the
// field is absent, not an object, or empty. The copy is shallow: callers must
// treat nested values as read-only shared JSON.
func parseToolMeta(t map[string]any) map[string]any {
	raw, ok := t["_meta"]
	if !ok || raw == nil {
		return nil
	}
	meta, ok := raw.(map[string]any)
	if !ok || len(meta) == 0 {
		return nil
	}
	out := make(map[string]any, len(meta))
	for k, v := range meta {
		out[k] = v
	}
	return out
}

// parseConfirmationDescriptor extracts the Orchestrator confirmation
// descriptor from a raw tools/list entry's _meta.io.orchestrator/confirmation.
// Returns nil when absent.
func parseConfirmationDescriptor(t map[string]any) *schemas.ConfirmationDescriptor {
	rawMeta, ok := t["_meta"]
	if !ok || rawMeta == nil {
		return nil
	}
	meta, ok := rawMeta.(map[string]any)
	if !ok {
		return nil
	}
	rawConf, ok := meta["io.orchestrator/confirmation"]
	if !ok || rawConf == nil {
		return nil
	}
	c, ok := rawConf.(map[string]any)
	if !ok {
		return nil
	}
	desc := &schemas.ConfirmationDescriptor{}
	if v, ok := c["version"].(float64); ok {
		desc.Version = int(v)
	}
	if v, ok := c["template"].(string); ok {
		desc.Template = v
	}
	if v, ok := c["risk"].(string); ok {
		desc.Risk = v
	}
	if v, ok := c["requires_confirmation"].(string); ok {
		desc.RequiresConfirmation = v
	}
	if rawSubj, ok := c["subject"].(map[string]any); ok {
		desc.Subject = &schemas.ConfirmationSubject{}
		if v, ok := rawSubj["label"].(string); ok {
			desc.Subject.Label = v
		}
		if v, ok := rawSubj["from"].(string); ok {
			desc.Subject.From = v
		}
	}
	if rawEffects, ok := c["effects"].([]any); ok {
		for _, re := range rawEffects {
			em, ok := re.(map[string]any)
			if !ok {
				continue
			}
			eff := schemas.ConfirmationEffect{}
			if v, ok := em["kind"].(string); ok {
				eff.Kind = v
			}
			if v, ok := em["target"].(string); ok {
				eff.Target = v
			}
			if v, ok := em["count_from"].(string); ok {
				eff.CountFrom = v
			}
			desc.Effects = append(desc.Effects, eff)
		}
	}
	if v, ok := c["reversible"].(bool); ok {
		desc.Reversible = v
	}
	if rawPrev, ok := c["preview"].(map[string]any); ok {
		desc.Preview = &schemas.ConfirmationPreview{}
		if v, ok := rawPrev["tool"].(string); ok {
			desc.Preview.Tool = v
		}
		if v, ok := rawPrev["args_from"].(string); ok {
			desc.Preview.ArgsFrom = v
		}
	}
	if rawI18n, ok := c["i18n"].(map[string]any); ok {
		desc.I18n = rawI18n
	}
	if rawPol, ok := c["policy"].(map[string]any); ok {
		desc.Policy = &schemas.ConfirmationPolicy{}
		if v, ok := rawPol["allow_remember"].(bool); ok {
			desc.Policy.AllowRemember = v
		}
		if v, ok := rawPol["ttl_seconds"].(float64); ok {
			desc.Policy.TTLSeconds = int(v)
		}
	}
	return desc
}
