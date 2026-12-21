package config

import "testing"

func newAuthRegistry(a *SkillAuth) *Registry {
	return &Registry{Skills: map[string]*Skill{
		"ima-skills": {ID: "ima-skills", Auth: a},
	}}
}

func validPasteAuth() *SkillAuth {
	return &SkillAuth{
		Mode:     SkillAuthModeCredentialPaste,
		Provider: "ima",
		Fields: []SkillAuthField{
			{Key: "client_id"},
			{Key: "api_key", Secret: true},
		},
		Store: &SkillAuthStore{Type: "file", Path: "~/.config/ima/{key}"},
	}
}

func TestCredentialProviderResolvesFileStore(t *testing.T) {
	p, err := newAuthRegistry(validPasteAuth()).CredentialProvider("ima")
	if err != nil {
		t.Fatalf("CredentialProvider: %v", err)
	}
	if p.Provider != "ima" {
		t.Errorf("provider = %q, want ima", p.Provider)
	}
	if p.Dir != "~/.config/ima" {
		t.Errorf("dir = %q, want ~/.config/ima", p.Dir)
	}
	if p.Files["client_id"] != "client_id" || p.Files["api_key"] != "api_key" {
		t.Errorf("files = %v", p.Files)
	}
	if p.Mode != 0o600 {
		t.Errorf("mode = %#o, want 0600", p.Mode)
	}
}

func TestCredentialProviderDefaultsToSkillID(t *testing.T) {
	a := validPasteAuth()
	a.Provider = ""
	p, err := newAuthRegistry(a).CredentialProvider("ima-skills")
	if err != nil {
		t.Fatalf("CredentialProvider: %v", err)
	}
	if p.Provider != "ima-skills" {
		t.Errorf("provider = %q, want ima-skills", p.Provider)
	}
}

func TestCredentialProviderRejects(t *testing.T) {
	cases := []struct {
		name string
		mut  func(*SkillAuth)
	}{
		{"non-paste mode", func(a *SkillAuth) { a.Mode = SkillAuthModeDeviceCode }},
		{"missing store", func(a *SkillAuth) { a.Store = nil }},
		{"keyring store", func(a *SkillAuth) { a.Store.Type = "keyring" }},
		{"no fields", func(a *SkillAuth) { a.Fields = nil }},
		{"relative path", func(a *SkillAuth) { a.Store.Path = ".config/ima/{key}" }},
		{"no placeholder", func(a *SkillAuth) { a.Store.Path = "~/.config/ima/key" }},
		{"double placeholder", func(a *SkillAuth) { a.Store.Path = "~/.config/{key}/{key}" }},
		{"not trailing key", func(a *SkillAuth) { a.Store.Path = "~/.config/{key}/file" }},
		{"traversal segment", func(a *SkillAuth) { a.Store.Path = "~/../etc/{key}" }},
		{"empty segment", func(a *SkillAuth) { a.Store.Path = "~/.config//{key}" }},
		{"bad field key", func(a *SkillAuth) { a.Fields[0].Key = "../evil" }},
		{"duplicate field", func(a *SkillAuth) { a.Fields[1].Key = a.Fields[0].Key }},
		{"group-readable mode", func(a *SkillAuth) { a.Store.Mode = "0644" }},
		{"non-octal mode", func(a *SkillAuth) { a.Store.Mode = "rw-------" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := validPasteAuth()
			tc.mut(a)
			if _, err := newAuthRegistry(a).CredentialProvider("ima"); err == nil {
				t.Fatal("expected an error, got nil")
			}
		})
	}
}

func TestCredentialProviderUnknownID(t *testing.T) {
	if _, err := newAuthRegistry(validPasteAuth()).CredentialProvider("Other_Provider"); err == nil {
		t.Fatal("expected an error for an unknown provider id")
	}
	if _, err := newAuthRegistry(validPasteAuth()).CredentialProvider("nope"); err == nil {
		t.Fatal("expected an error for an unregistered provider")
	}
}

func TestCredentialProviderNilRegistry(t *testing.T) {
	var reg *Registry
	if _, err := reg.CredentialProvider("ima"); err == nil {
		t.Fatal("expected an error for a nil registry")
	}
}

func TestCredentialProviderExplicitMode(t *testing.T) {
	a := validPasteAuth()
	a.Store.Mode = "0400"
	p, err := newAuthRegistry(a).CredentialProvider("ima")
	if err != nil {
		t.Fatalf("CredentialProvider: %v", err)
	}
	if p.Mode != 0o400 {
		t.Errorf("mode = %#o, want 0400", p.Mode)
	}
}
