package backend

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestHelperProcess는 실제 rpc-server 바이너리 대신 TCP 리스너 또는 조기 종료를 시뮬레이션한다.
func TestHelperProcess(t *testing.T) {
	mode := os.Getenv("APPLE_GPU_TEST_HELPER_MODE")
	if mode == "" {
		return
	}

	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}

	if mode == "crash" {
		fmt.Fprintln(os.Stderr, "simulated backend crash")
		os.Exit(42)
	}

	if mode == "checkenv" {
		if v := os.Getenv("APPLE_GPU_ADMIN_TOKEN"); v != "" {
			fmt.Fprintf(os.Stderr, "leaked secret: %s\n", v)
			os.Exit(99)
		}
		fmt.Fprintln(os.Stderr, "env-clean")
		os.Exit(0)
	}

	var host, port string
	for i := 0; i < len(args)-1; i++ {
		switch args[i] {
		case "-H":
			host = args[i+1]
		case "-p":
			port = args[i+1]
		}
	}

	ln, err := net.Listen("tcp", net.JoinHostPort(host, port))
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(1)
	}
	defer ln.Close()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	<-sigCh
}

func writeHelperScript(t *testing.T, mode string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("테스트 실행 파일 경로 확인 실패: %v", err)
	}
	script := filepath.Join(t.TempDir(), "fake-rpc-server.sh")
	content := fmt.Sprintf("#!/bin/sh\nAPPLE_GPU_TEST_HELPER_MODE=%s exec %q -test.run=^TestHelperProcess$ -- \"$@\"\n", mode, exe)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("헬퍼 스크립트 작성 실패: %v", err)
	}
	return script
}

func TestGGMLRPCBackendStartAndStop(t *testing.T) {
	script := writeHelperScript(t, "listen")
	b := NewGGMLRPCBackend(GGMLRPCConfig{
		Binary:       script,
		BindHost:     "127.0.0.1",
		StartTimeout: 5 * time.Second,
		StopTimeout:  3 * time.Second,
	})

	handle, err := b.Start(context.Background(), StartSpec{
		ClaimUID:  "claim-1",
		LeaseID:   "lease-1",
		MemoryMiB: 1024,
	})
	if err != nil {
		t.Fatalf("Start 실패: %v", err)
	}

	conn, err := net.DialTimeout("tcp", handle.Endpoint, time.Second)
	if err != nil {
		t.Fatalf("엔드포인트(%s) 접속 실패: %v", handle.Endpoint, err)
	}
	_ = conn.Close()

	if err := handle.Stop(context.Background()); err != nil {
		t.Fatalf("Stop 실패: %v", err)
	}
	// 중복 Stop 호출은 안전해야 한다.
	if err := handle.Stop(context.Background()); err != nil {
		t.Fatalf("중복 Stop 실패: %v", err)
	}

	if conn, err := net.DialTimeout("tcp", handle.Endpoint, 200*time.Millisecond); err == nil {
		_ = conn.Close()
		t.Fatalf("Stop 이후에도 엔드포인트(%s)가 열려 있습니다", handle.Endpoint)
	}
}

func TestGGMLRPCBackendEarlyCrash(t *testing.T) {
	script := writeHelperScript(t, "crash")
	b := NewGGMLRPCBackend(GGMLRPCConfig{
		Binary:       script,
		BindHost:     "127.0.0.1",
		StartTimeout: 3 * time.Second,
		StopTimeout:  2 * time.Second,
	})

	_, err := b.Start(context.Background(), StartSpec{
		ClaimUID:  "claim-crash",
		LeaseID:   "lease-crash",
		MemoryMiB: 512,
	})
	if err == nil {
		t.Fatal("조기 종료 시 오류를 기대했으나 성공했습니다")
	}
	if !strings.Contains(err.Error(), "simulated backend crash") {
		t.Fatalf("오류 메시지에 stderr 내용이 없습니다: %v", err)
	}
}

func TestGGMLRPCBackendSanitizesChildEnv(t *testing.T) {
	t.Setenv("APPLE_GPU_ADMIN_TOKEN", "top-secret")
	script := writeHelperScript(t, "checkenv")
	b := NewGGMLRPCBackend(GGMLRPCConfig{
		Binary:       script,
		BindHost:     "127.0.0.1",
		StartTimeout: 3 * time.Second,
		StopTimeout:  2 * time.Second,
	})

	_, err := b.Start(context.Background(), StartSpec{
		ClaimUID:  "claim-env",
		LeaseID:   "lease-env",
		MemoryMiB: 512,
	})
	if err == nil {
		t.Fatal("조기 종료 오류를 기대했습니다")
	}
	if strings.Contains(err.Error(), "leaked secret") || !strings.Contains(err.Error(), "env-clean") {
		t.Fatalf("비밀 환경변수가 자식에 상속되었습니다: %v", err)
	}
}
