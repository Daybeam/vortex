package config

import (
	"strings"
	"testing"
)

func validLayout() *Layout {
	return &Layout{Pages: []LayoutPage{
		{ID: "chat", Component: LayoutComponentChat, Enabled: true, Order: 0},
		{ID: "obs", Component: LayoutComponentObservability, Label: "Telemetry", Enabled: true, Order: 1},
		{ID: "admin", Component: LayoutComponentAdmin, Enabled: false, Order: 2},
	}}
}

func TestLayout_DefaultValidates(t *testing.T) {
	l := DefaultLayout()
	if err := l.Validate(); err != nil {
		t.Fatalf("default layout must validate: %v", err)
	}
	if len(l.Pages) != len(LayoutComponents) {
		t.Fatalf("default has %d pages, want %d", len(l.Pages), len(LayoutComponents))
	}
	for i, p := range l.Pages {
		if !p.Enabled || p.Component != LayoutComponents[i] || p.ID != p.Component {
			t.Errorf("page %d = %+v", i, p)
		}
	}
}

func TestLayout_Valid(t *testing.T) {
	if err := validLayout().Validate(); err != nil {
		t.Fatalf("valid layout rejected: %v", err)
	}
}

func TestLayout_Rejections(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*Layout)
		want string
	}{
		{"nil", nil, "required"},
		{"no pages", func(l *Layout) { l.Pages = nil }, "at least one"},
		{"too many", func(l *Layout) {
			l.Pages = nil
			for i := 0; i < 33; i++ {
				l.Pages = append(l.Pages, LayoutPage{ID: "p", Component: LayoutComponentChat, Enabled: true})
			}
		}, "limit is 32"},
		{"empty id", func(l *Layout) { l.Pages[0].ID = "  " }, "id is required"},
		{"long id", func(l *Layout) { l.Pages[0].ID = strings.Repeat("a", 65) }, "exceeds 64"},
		{"duplicate id", func(l *Layout) { l.Pages[1].ID = l.Pages[0].ID }, "duplicate page id"},
		{"unknown component", func(l *Layout) { l.Pages[0].Component = "custom_dashboard" }, "unknown component"},
		{"duplicate component", func(l *Layout) { l.Pages[1].Component = l.Pages[0].Component }, "more than once"},
		{"long label", func(l *Layout) { l.Pages[0].Label = strings.Repeat("x", 65) }, "label exceeds 64"},
		{"none enabled", func(l *Layout) {
			for i := range l.Pages {
				l.Pages[i].Enabled = false
			}
		}, "no enabled pages"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.mut == nil {
				var l *Layout
				if err := l.Validate(); err == nil {
					t.Fatal("nil layout must be rejected")
				}
				return
			}
			l := validLayout()
			tc.mut(l)
			err := l.Validate()
			if err == nil {
				t.Fatal("expected rejection")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestLayoutOrDefault(t *testing.T) {
	var nilReg *Registry
	if l := nilReg.LayoutOrDefault(); l == nil || len(l.Pages) != len(LayoutComponents) {
		t.Fatalf("nil registry must fall back to the default layout")
	}

	reg := &Registry{}
	if l := reg.LayoutOrDefault(); l == nil || len(l.Pages) != len(LayoutComponents) {
		t.Fatalf("registry without a layout must fall back to the default")
	}

	reg.Layout = validLayout()
	if l := reg.LayoutOrDefault(); len(l.Pages) != 3 {
		t.Fatalf("declared layout must win, got %d pages", len(l.Pages))
	}

	reg.Layout = &Layout{}
	if l := reg.LayoutOrDefault(); len(l.Pages) != len(LayoutComponents) {
		t.Fatalf("empty declared layout must fall back to the default")
	}
}
