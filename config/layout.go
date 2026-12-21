package config

import (
	"errors"
	"fmt"
	"strings"
)

// AG-4 (docs/plan/AGENT_DRIVEN_UI_MUTATION.md §3 Approach A): the UI layout is
// config, not code. The host renders navigation from this declaration, so an
// agent can add/remove/reorder pages through POST /api/config/update-layout.
//
// The vocabulary is deliberately closed: a page names one of the pre-registered
// components below. An unknown component is rejected at write time rather than
// rendering a blank page at read time. Inventing new component types is AG-6
// (server-driven UI) and stays out of scope.

// LayoutComponent* is the closed set of renderable page components.
const (
	LayoutComponentWorkspace     = "workspace"
	LayoutComponentChat          = "chat"
	LayoutComponentReplay        = "replay"
	LayoutComponentAdmin         = "admin"
	LayoutComponentObservability = "observability"
)

// LayoutComponents is the component vocabulary, in the order used by the
// default layout.
var LayoutComponents = []string{
	LayoutComponentWorkspace,
	LayoutComponentChat,
	LayoutComponentReplay,
	LayoutComponentAdmin,
	LayoutComponentObservability,
}

// LayoutPage is one navigation entry.
type LayoutPage struct {
	// ID is a stable identifier (also the persistence key).
	ID string `json:"id"`
	// Component names one of LayoutComponents.
	Component string `json:"component"`
	// Label overrides the built-in i18n label when non-empty.
	Label string `json:"label,omitempty"`
	// Enabled=false hides the entry without deleting it.
	Enabled bool `json:"enabled"`
	// Order sorts the entries; ties fall back to declaration order.
	Order int `json:"order,omitempty"`
}

// Layout is the whole navigation declaration.
type Layout struct {
	Pages []LayoutPage `json:"pages"`
}

// DefaultLayout is the built-in navigation, used when no layout is declared.
func DefaultLayout() *Layout {
	pages := make([]LayoutPage, 0, len(LayoutComponents))
	for i, c := range LayoutComponents {
		pages = append(pages, LayoutPage{
			ID:        c,
			Component: c,
			Enabled:   true,
			Order:     i,
		})
	}
	return &Layout{Pages: pages}
}

// LayoutOrDefault returns the declared layout, or the default when the registry
// has none. The caller must hold at least the read lock.
func (r *Registry) LayoutOrDefault() *Layout {
	if r != nil && r.Layout != nil && len(r.Layout.Pages) > 0 {
		return r.Layout
	}
	return DefaultLayout()
}

// Validate rejects a layout that cannot be rendered: unknown component, duplicate
// id, empty id, over-long label, or nothing enabled. Labels are free text but
// bounded — a layout is data an agent can write, so it must not become a place
// to smuggle unlimited content into the header.
func (l *Layout) Validate() error {
	if l == nil {
		return errors.New("layout is required")
	}
	if len(l.Pages) == 0 {
		return errors.New("layout.pages must contain at least one page")
	}
	if len(l.Pages) > 32 {
		return fmt.Errorf("layout.pages has %d entries; the limit is 32", len(l.Pages))
	}
	seenID := make(map[string]bool, len(l.Pages))
	seenComponent := make(map[string]bool, len(l.Pages))
	enabled := 0
	for _, p := range l.Pages {
		id := strings.TrimSpace(p.ID)
		if id == "" {
			return errors.New("layout page id is required")
		}
		if len(id) > 64 {
			return fmt.Errorf("layout page id %q exceeds 64 characters", id)
		}
		if seenID[id] {
			return fmt.Errorf("layout declares duplicate page id %q", id)
		}
		seenID[id] = true
		if !validLayoutComponent(p.Component) {
			return fmt.Errorf("layout page %q uses unknown component %q (allowed: %s)",
				id, p.Component, strings.Join(LayoutComponents, ", "))
		}
		if seenComponent[p.Component] {
			return fmt.Errorf("layout declares component %q more than once", p.Component)
		}
		seenComponent[p.Component] = true
		if len(p.Label) > 64 {
			return fmt.Errorf("layout page %q label exceeds 64 characters", id)
		}
		if p.Enabled {
			enabled++
		}
	}
	if enabled == 0 {
		return errors.New("layout has no enabled pages")
	}
	return nil
}

func validLayoutComponent(c string) bool {
	for _, want := range LayoutComponents {
		if c == want {
			return true
		}
	}
	return false
}
