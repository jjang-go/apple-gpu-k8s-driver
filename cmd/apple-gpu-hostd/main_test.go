package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

func TestResolveAdminTokenAndAdvertiseURL(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "admin.token")
	if err := os.WriteFile(tokenFile, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatalf("토큰 파일 작성 실패: %v", err)
	}
	if got, err := resolveAdminToken("inline-secret", tokenFile); err != nil || got != "inline-secret" {
		t.Fatalf("인라인 우선 실패: got=%q err=%v", got, err)
	}
	if got, err := resolveAdminToken("", tokenFile); err != nil || got != "file-secret" {
		t.Fatalf("파일 로드 실패: got=%q err=%v", got, err)
	}
	if got := buildAdvertiseBaseURL("127.0.0.1:19443", "host.orb.internal"); got != "http://host.orb.internal:19443" {
		t.Fatalf("Advertise URL 불일치: got=%q", got)
	}
}

func TestVersionString(t *testing.T) {
	got := versionString()
	if !strings.HasPrefix(got, "apple-gpu-hostd ") || !strings.Contains(got, "(") {
		t.Fatalf("버전 문자열 형식 불일치: %q", got)
	}
}
