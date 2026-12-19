package schemas

type MCPControlAction struct {
	ID       string         `json:"id"`
	Tool     string         `json:"tool"`
	ArgsFrom string         `json:"args_from,omitempty"`
	Args     map[string]any `json:"args,omitempty"`
	Schema   map[string]any `json:"schema,omitempty"`
}

type MCPControlDescriptor struct {
	V                int                `json:"v"`
	Group            string             `json:"group"`
	Template         string             `json:"template"`
	Actions          []MCPControlAction `json:"actions"`
	StateSummaryFrom string             `json:"state_summary_from,omitempty"`
	StateFields      []string           `json:"state_fields,omitempty"`
}

func ParseMCPControlDescriptor(meta map[string]any) (*MCPControlDescriptor, bool) {
	if len(meta) == 0 {
		return nil, false
	}
	raw, ok := meta["io.orchestrator/control"].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil, false
	}
	d := &MCPControlDescriptor{}
	if v, ok := raw["v"].(float64); ok {
		d.V = int(v)
	}
	d.Group, _ = raw["group"].(string)
	d.Template, _ = raw["template"].(string)
	d.StateSummaryFrom, _ = raw["state_summary_from"].(string)
	if d.Group == "" || d.Template == "" {
		return nil, false
	}
	if arr, ok := raw["actions"].([]any); ok {
		for _, item := range arr {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			a := MCPControlAction{}
			a.ID, _ = m["id"].(string)
			a.Tool, _ = m["tool"].(string)
			a.ArgsFrom, _ = m["args_from"].(string)
			if args, ok := m["args"].(map[string]any); ok {
				a.Args = args
			}
			if sch, ok := m["schema"].(map[string]any); ok {
				a.Schema = sch
			}
			if a.ID != "" && a.Tool != "" {
				d.Actions = append(d.Actions, a)
			}
		}
	}
	if len(d.Actions) == 0 {
		return nil, false
	}
	if fields, ok := raw["state_fields"].([]any); ok {
		for _, f := range fields {
			if s, ok := f.(string); ok {
				d.StateFields = append(d.StateFields, s)
			}
		}
	}
	return d, true
}

func (d *MCPControlDescriptor) Action(id string) *MCPControlAction {
	if d == nil {
		return nil
	}
	for i := range d.Actions {
		if d.Actions[i].ID == id {
			return &d.Actions[i]
		}
	}
	return nil
}

func ControlDescriptorsForTools(defs []ToolDefinition) []MCPControlDescriptor {
	var out []MCPControlDescriptor
	seen := map[string]bool{}
	for _, def := range defs {
		d, ok := ParseMCPControlDescriptor(def.Meta)
		if !ok || seen[d.Group] {
			continue
		}
		seen[d.Group] = true
		out = append(out, *d)
	}
	return out
}
