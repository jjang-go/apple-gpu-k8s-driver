package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/backend"
	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/hostd"
	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/lease"
	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/metal"
)

func main() {
	var (
		listenAddr       = flag.String("listen", "127.0.0.1:9443", "HTTP API 바인딩 주소")
		allowNonLoopback = flag.Bool("allow-non-loopback", false, "비-루프백 바인딩 허용 (관리 토큰 필수)")
		adminToken       = flag.String("admin-token", os.Getenv("APPLE_GPU_ADMIN_TOKEN"), "관리 API Bearer 토큰 (환경변수 APPLE_GPU_ADMIN_TOKEN 권장)")
		rpcServerBin     = flag.String("rpc-server-bin", "rpc-server", "ggml-rpc 서버 바이너리 경로")
		rpcBindHost      = flag.String("rpc-bind-host", "127.0.0.1", "ggml-rpc 서버 바인딩 호스트")
		advertiseHost    = flag.String("advertise-host", "", "클라이언트에 광고할 호스트 주소 (비우면 rpc-bind-host)")
		memLimitMiB      = flag.Uint64("memory-limit-mib", 0, "총 리스 메모리 예산 MiB (0이면 Metal 권장값 사용)")
		leaseTTL         = flag.Duration("lease-ttl", 15*time.Minute, "기본 리스 TTL")
		reapInterval     = flag.Duration("reap-interval", 30*time.Second, "만료 리스 회수 주기")
		printDevice      = flag.Bool("print-device", false, "Metal 디바이스 정보를 JSON으로 출력하고 종료")
	)
	flag.Parse()

	if !*printDevice {
		if err := validateBindConfig(*listenAddr, *rpcBindHost, *adminToken, *allowNonLoopback); err != nil {
			log.Fatalf("바인딩 설정 거부: %v", err)
		}
	}

	provider := metal.NewSystemProvider()
	rpcBackend := backend.NewGGMLRPCBackend(backend.GGMLRPCConfig{
		Binary:        *rpcServerBin,
		BindHost:      *rpcBindHost,
		AdvertiseHost: *advertiseHost,
	})

	mgr, err := lease.NewManager(provider, []backend.Backend{rpcBackend}, lease.Config{
		TotalMemoryMiB: *memLimitMiB,
		DefaultTTL:     *leaseTTL,
	})
	if err != nil {
		log.Fatalf("리스 관리자 초기화 실패: %v", err)
	}

	if *printDevice {
		info, err := mgr.DeviceInfo()
		if err != nil {
			log.Fatalf("디바이스 정보 조회 실패: %v", err)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(info); err != nil {
			log.Fatalf("JSON 출력 실패: %v", err)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if *reapInterval > 0 {
		go func() {
			ticker := time.NewTicker(*reapInterval)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					if n := mgr.ReapExpired(ctx); n > 0 {
						log.Printf("만료 리스 %d건 회수", n)
					}
				}
			}
		}()
	}

	apiServer := hostd.NewServer(mgr, hostd.Config{
		AdminToken:   *adminToken,
		AllowAnyHost: *allowNonLoopback,
	})
	httpServer := &http.Server{
		Addr:              *listenAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("apple-gpu-hostd 시작: listen=%s rpcBind=%s", *listenAddr, *rpcBindHost)
		errCh <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("HTTP 서버 오류: %v", err)
		}
	case <-ctx.Done():
		log.Println("종료 시그널 수신: 서버 및 활성 리스 정리 중")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			fmt.Fprintf(os.Stderr, "HTTP 서버 종료 오류: %v\n", err)
		}
		if err := mgr.Shutdown(shutdownCtx); err != nil {
			fmt.Fprintf(os.Stderr, "리스 정리 오류: %v\n", err)
		}
	}
}

func validateBindConfig(listenAddr, rpcBindHost, adminToken string, allowNonLoopback bool) error {
	listenHost, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("잘못된 --listen 주소(%q): %w", listenAddr, err)
	}
	nonLoopback := !isLoopbackHost(listenHost) || !isLoopbackHost(rpcBindHost)
	if nonLoopback && !allowNonLoopback {
		return fmt.Errorf("비-루프백 바인딩(listen=%s, rpcBind=%s)은 기본 차단됩니다. 필요하면 --allow-non-loopback과 APPLE_GPU_ADMIN_TOKEN을 함께 지정하세요", listenHost, rpcBindHost)
	}
	if allowNonLoopback && adminToken == "" {
		return errors.New("--allow-non-loopback 사용 시 APPLE_GPU_ADMIN_TOKEN(또는 --admin-token)이 필수입니다")
	}
	return nil
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
