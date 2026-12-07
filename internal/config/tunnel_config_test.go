package config

import "testing"

func TestParseConfigBytes_ServerTunnel(t *testing.T) {
	omitted, errOmitted := ParseConfigBytes([]byte("config-version: 8\nserver:\n  port: 8317\n"))
	if errOmitted != nil {
		t.Fatalf("ParseConfigBytes(omitted) error = %v", errOmitted)
	}
	if omitted.Tunnel.Enabled {
		t.Fatal("server.tunnel.enabled must default to false")
	}
	raw := []byte("config-version: 8\nserver:\n  tunnel:\n    enabled: true\n")
	if errValidate := ValidateV8Config(raw); errValidate != nil {
		t.Fatalf("ValidateV8Config() error = %v", errValidate)
	}
	enabled, errEnabled := ParseConfigBytes(raw)
	if errEnabled != nil {
		t.Fatalf("ParseConfigBytes(enabled) error = %v", errEnabled)
	}
	if !enabled.Tunnel.Enabled || !enabled.CloneForRuntime().Tunnel.Enabled {
		t.Fatal("server.tunnel.enabled: true did not enable the tunnel")
	}
}
