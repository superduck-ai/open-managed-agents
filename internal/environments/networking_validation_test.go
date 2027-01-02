package environments

import (
	"encoding/json"
	"testing"
)

func TestNormalizeNetworkingRejectsPortAndIPv6AllowedHosts(t *testing.T) {
	for _, raw := range []string{
		`{"type":"limited","allowed_hosts":["example.com:443"]}`,
		`{"type":"limited","allowed_hosts":["8.8.8.8:443"]}`,
		`{"type":"limited","allowed_hosts":["2606:4700:4700::1111"]}`,
		`{"type":"limited","allowed_hosts":["[2606:4700:4700::1111]:443"]}`,
	} {
		if _, err := normalizeNetworking(json.RawMessage(raw)); err == nil {
			t.Fatalf("invalid networking input was accepted: %s", raw)
		}
	}
}

func TestNormalizeNetworkingAcceptsBareHostAndIPv4(t *testing.T) {
	for _, raw := range []string{
		`{"type":"limited","allowed_hosts":["example.com","*.example.com","8.8.8.8"]}`,
	} {
		if _, err := normalizeNetworking(json.RawMessage(raw)); err != nil {
			t.Fatalf("valid networking input was rejected: %s: %v", raw, err)
		}
	}
}

func TestNormalizeNetworkingRejectsInvalidTypeAndUnrestrictedHosts(t *testing.T) {
	for _, raw := range []string{
		`{"type":7}`,
		`{"type":7,"allowed_hosts":["example.com"]}`,
		`{"type":true}`,
		`{"type":[]}`,
		`{"type":{}}`,
		`{"type":""}`,
		`{"type":"   "}`,
		`{"type":"custom"}`,
		`{"type":"unrestricted","allowed_hosts":["example.com"]}`,
		`{"allowed_hosts":["example.com"]}`,
		`{"type":null,"allowed_hosts":["example.com"]}`,
		`{"type":"unrestricted","allowed_hosts":"example.com"}`,
		`[]`,
		`"unrestricted"`,
	} {
		if _, err := normalizeNetworking(json.RawMessage(raw)); err == nil {
			t.Fatalf("invalid networking input was accepted: %s", raw)
		}
	}

	currentLimited := json.RawMessage(`{"type":"cloud","networking":{"type":"limited","allowed_hosts":["example.com"]}}`)
	for _, cfg := range []string{
		`{"type":"cloud","networking":{"type":7,"allowed_hosts":["example.com"]}}`,
		`{"type":"cloud","networking":{"type":"unrestricted","allowed_hosts":["example.com"]}}`,
	} {
		if _, err := normalizeConfigForCreate(json.RawMessage(cfg)); err == nil {
			t.Fatalf("normalizeConfigForCreate accepted invalid config: %s", cfg)
		}
		if _, err := normalizeConfigForUpdate(currentLimited, json.RawMessage(cfg)); err == nil {
			t.Fatalf("normalizeConfigForUpdate accepted invalid config: %s", cfg)
		}
	}
}

func TestNormalizeNetworkingAllowsUnrestrictedDefaultsAndEmptyHosts(t *testing.T) {
	for _, raw := range []string{
		``,
		`null`,
		`{}`,
		`{"type":null}`,
		`{"type":"unrestricted"}`,
		`{"type":"unrestricted","allowed_hosts":null}`,
		`{"type":"unrestricted","allowed_hosts":[]}`,
		`{"allowed_hosts":[]}`,
	} {
		got, err := normalizeNetworking(json.RawMessage(raw))
		if err != nil {
			t.Fatalf("valid unrestricted input rejected: %s: %v", raw, err)
		}
		if got["type"] != "unrestricted" {
			t.Fatalf("input %s type = %v, want unrestricted", raw, got["type"])
		}
	}
}
