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
