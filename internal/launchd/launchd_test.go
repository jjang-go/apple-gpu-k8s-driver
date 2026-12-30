package launchd

import (
	"context"
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type fakeCall struct {
	name string
	args []string
}

type fakeRunner struct {
	calls []fakeCall
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) (string, error) {
	f.calls = append(f.calls, fakeCall{name: name, args: args})
	return "ok", nil
}

func TestEnsureTokenFileAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", "admin.token")
	tok1, created1, err := EnsureTokenFile(path)
	if err != nil || !created1 || len(tok1) != 64 {
		t.Fatalf("토큰 생성 오류: created=%v len=%d err=%v", created1, len(tok1), err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat 실패: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("토큰 파일 권한이 0600이 아닙니다: %o", fi.Mode().Perm())
	}

	tok2, created2, err := EnsureTokenFile(path)
	if err != nil || created2 || tok2 != tok1 {
		t.Fatalf("기존 토큰 재사용 실패: created=%v same=%v err=%v", created2, tok2 == tok1, err)
	}
}

func TestRenderPlistExcludesSecretAndIsValidXML(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "admin.token")
	tok, _, err := EnsureTokenFile(tokenPath)
	if err != nil {
		t.Fatalf("EnsureTokenFile 실패: %v", err)
	}

	cfg := Config{
		BinaryPath:           "/usr/local/bin/apple-gpu-hostd",
		ListenAddr:           "127.0.0.1:9443",
		RPCBindHost:          "127.0.0.1",
		AdvertiseHost:        "host.orb.internal",
		RPCServerBin:         "/usr/local/bin/rpc-server",
		MetalServiceUpstream: "http://127.0.0.1:11434",
		TokenFile:            tokenPath,
		PlistPath:            filepath.Join(dir, Label+".plist"),
		LogPath:              filepath.Join(dir, "hostd.log"),
	}

	data, err := RenderPlist(cfg)
	if err != nil {
		t.Fatalf("RenderPlist 실패: %v", err)
	}
	if err := xml.Unmarshal(data, new(any)); err != nil {
		t.Fatalf("생성된 plist XML 파싱 실패: %v\n%s", err, string(data))
	}
	text := string(data)
	if strings.Contains(text, tok) {
		t.Fatal("plist XML에 비밀 토큰 값이 노출되었습니다")
	}
	if !strings.Contains(text, "--admin-token-file") || !strings.Contains(text, tokenPath) {
		t.Fatalf("--admin-token-file 참조가 없습니다:\n%s", text)
	}
}

func TestInstallDryRunStatusUninstall(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{
		BinaryPath:           "/usr/local/bin/apple-gpu-hostd",
		ListenAddr:           "127.0.0.1:9443",
		RPCBindHost:          "127.0.0.1",
		AdvertiseHost:        "host.orb.internal",
		RPCServerBin:         "rpc-server",
		MetalServiceUpstream: "http://127.0.0.1:11434",
		TokenFile:            filepath.Join(dir, "admin.token"),
		PlistPath:            filepath.Join(dir, Label+".plist"),
		LogPath:              filepath.Join(dir, "hostd.log"),
		DryRun:               true,
	}

	runner := &fakeRunner{}
	out, err := Install(context.Background(), cfg, runner)
	if err != nil {
		t.Fatalf("dry-run Install 실패: %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("dry-run에서 launchctl이 호출되었습니다: %+v", runner.calls)
	}
	if _, err := os.Stat(cfg.PlistPath); !os.IsNotExist(err) {
		t.Fatal("dry-run에서 plist 파일이 생성되었습니다")
	}
	if !strings.Contains(out, "host.orb.internal:9443") || !strings.Contains(out, "oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver") {
		t.Fatalf("안내 문구 누락:\n%s", out)
	}

	cfg.DryRun = false
	if _, err := Install(context.Background(), cfg, runner); err != nil {
		t.Fatalf("Install 실패: %v", err)
	}
	if len(runner.calls) != 2 || runner.calls[1].args[0] != "bootstrap" {
		t.Fatalf("launchctl 호출 시퀀스 불일치: %+v", runner.calls)
	}

	if _, err := Status(context.Background(), runner); err != nil {
		t.Fatalf("Status 실패: %v", err)
	}
	if _, err := Uninstall(context.Background(), cfg, runner); err != nil {
		t.Fatalf("Uninstall 실패: %v", err)
	}
	if _, err := os.Stat(cfg.PlistPath); !os.IsNotExist(err) {
		t.Fatal("Uninstall 후 plist 파일이 남아 있습니다")
	}
}

func TestDefaultConfigResolvesSiblingRPCServer(t *testing.T) {
	dir := t.TempDir()
	hostdBin := filepath.Join(dir, "apple-gpu-hostd")

	// 형제 rpc-server가 없으면 기본값 "rpc-server" 유지
	cfgWithout, err := DefaultConfig(hostdBin)
	if err != nil {
		t.Fatalf("DefaultConfig(형제 없음) 실패: %v", err)
	}
	if cfgWithout.RPCServerBin != "rpc-server" {
		t.Fatalf("기본 RPCServerBin 불일치: got=%q want=%q", cfgWithout.RPCServerBin, "rpc-server")
	}

	// 형제 rpc-server가 있으면 절대 경로로 자동 선택
	sibling := filepath.Join(dir, "rpc-server")
	if err := os.WriteFile(sibling, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("rpc-server 더미 생성 실패: %v", err)
	}
	cfgWith, err := DefaultConfig(hostdBin)
	if err != nil {
		t.Fatalf("DefaultConfig(형제 있음) 실패: %v", err)
	}
	if cfgWith.RPCServerBin != sibling {
		t.Fatalf("형제 RPCServerBin 선택 실패: got=%q want=%q", cfgWith.RPCServerBin, sibling)
	}
}
