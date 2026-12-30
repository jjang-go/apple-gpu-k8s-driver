package main

import "testing"

func TestValidateBindConfig(t *testing.T) {
	cases := []struct {
		name             string
		listenAddr       string
		rpcBindHost      string
		adminToken       string
		allowNonLoopback bool
		wantErr          bool
	}{
		{"loopback default", "127.0.0.1:9443", "127.0.0.1", "", false, false},
		{"ipv6 loopback", "[::1]:9443", "::1", "", false, false},
		{"localhost name", "localhost:9443", "localhost", "", false, false},
		{"reject 0.0.0.0 listen", "0.0.0.0:9443", "127.0.0.1", "tok", false, true},
		{"reject 0.0.0.0 rpc", "127.0.0.1:9443", "0.0.0.0", "tok", false, true},
		{"reject non-loopback without token", "0.0.0.0:9443", "0.0.0.0", "", true, true},
		{"allow non-loopback with token", "0.0.0.0:9443", "0.0.0.0", "tok", true, false},
		{"reject invalid listen", "not-host-port", "127.0.0.1", "", false, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBindConfig(tc.listenAddr, tc.rpcBindHost, tc.adminToken, tc.allowNonLoopback)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateBindConfig() err=%v wantErr=%v", err, tc.wantErr)
			}
		})
	}
}
