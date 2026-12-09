package gdrive

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func withMockOPRunner(t *testing.T, fn opRunner) {
	t.Helper()
	prev := runOPCommand
	runOPCommand = fn
	t.Cleanup(func() { runOPCommand = prev })
}

func TestSearch1PasswordGoogleItemsRanksBestMatchFirst(t *testing.T) {
	sample := `[
		{
			"id": "item-github",
			"title": "github.com",
			"category": "LOGIN",
			"vault": {"id": "v1", "name": "Personal"},
			"additional_information": "alice@gmail.com",
			"urls": [{"href": "https://github.com"}]
		},
		{
			"id": "item-cloud",
			"title": "Google Cloud OAuth",
			"category": "LOGIN",
			"vault": {"id": "v1", "name": "Personal"},
			"additional_information": "other-client",
			"urls": [{"href": "https://console.cloud.google.com"}]
		},
		{
			"id": "item-exact",
			"title": "Google Drive OAuth",
			"category": "API_CREDENTIAL",
			"vault": {"id": "v1", "name": "Personal"},
			"additional_information": "123.apps.googleusercontent.com",
			"urls": [{"href": "https://console.cloud.google.com/apis"}]
		}
	]`

	withMockOPRunner(t, func(_ context.Context, args ...string) (string, string, error) {
		if len(args) >= 3 && args[0] == "item" && args[1] == "list" {
			return sample, "", nil
		}
		return "", "", errors.New("unexpected args")
	})

	items, err := Search1PasswordGoogleItems(context.Background(), "123.apps.googleusercontent.com")
	if err != nil {
		t.Fatalf("Search1PasswordGoogleItems failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 Google OAuth items, got %d: %+v", len(items), items)
	}
	if items[0].ID != "item-exact" {
		t.Fatalf("expected exact client_id API_CREDENTIAL match first, got %+v", items[0])
	}
	if items[1].ID != "item-cloud" {
		t.Fatalf("expected second Google Cloud item, got %+v", items[1])
	}
}

func TestResolve1PasswordSecretRefPrefersClientSecretAndUsesItemID(t *testing.T) {
	itemJSON := `{
		"fields": [
			{"id": "username", "label": "client_id", "type": "STRING"},
			{"id": "credential", "label": "credential", "type": "CONCEALED"},
			{"id": "client_secret", "label": "client_secret", "type": "CONCEALED"}
		]
	}`
	withMockOPRunner(t, func(_ context.Context, args ...string) (string, string, error) {
		if len(args) >= 3 && args[0] == "item" && args[1] == "get" && args[2] == "item-abc123example" {
			return itemJSON, "", nil
		}
		return "", "", errors.New("unexpected args")
	})

	ref, err := Resolve1PasswordSecretRef(context.Background(), OnePasswordItem{
		ID:        "item-abc123example",
		Title:     "Google Drive",
		VaultID:   "vault-xyz789example",
		VaultName: "Personal",
	})
	if err != nil {
		t.Fatalf("Resolve1PasswordSecretRef failed: %v", err)
	}
	if ref != "op://Personal/item-abc123example/client_secret" {
		t.Fatalf("unexpected secret ref: %q", ref)
	}
}

func TestBuild1PasswordSecretRefFallsBackToVaultIDOnSlash(t *testing.T) {
	ref := Build1PasswordSecretRef("Work/Shared", "vault123", "item456", "client_secret")
	if ref != "op://vault123/item456/client_secret" {
		t.Fatalf("unexpected ref: %q", ref)
	}
}

func TestDiagnose1PasswordError(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"[ERROR] no account found for filter", "Integrate with 1Password CLI"},
		{"more than one item matches Google Drive", "unique ID"},
		{"\"Google Drive\" isn't an item in the \"Personal\" vault", "couldn't find"},
		{"timed out waiting for 1Password CLI authorization", "canceled or timed out"},
	}
	for _, tc := range cases {
		got := Diagnose1PasswordError(errors.New(tc.in))
		if !strings.Contains(got, tc.want) {
			t.Errorf("Diagnose1PasswordError(%q) = %q, want substring %q", tc.in, got, tc.want)
		}
	}
}
