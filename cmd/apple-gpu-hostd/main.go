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

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/backend"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/hostd"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/launchd"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/lease"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/metal"
	"github.com/jjang-go/apple-gpu-k8s-driver/internal/setup"
)

var (
	version = "dev"
	commit  = "none"
)

func versionString() string {
	return fmt.Sprintf("apple-gpu-hostd %s (%s)", version, commit)
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "setup":
			runSetup(os.Args[2:])
			return
		case "teardown":
			runTeardown(os.Args[2:])
			return
		case "doctor":
			runDoctor(os.Args[2:])
			return
		case "install":
			runInstall(os.Args[2:])
			return
		case "status":
			runStatus()
			return
		case "uninstall":
			runUninstall(os.Args[2:])
			return
		case "version":
			fmt.Println(versionString())
			return
		}
	}

	var (
		listenAddr                  = flag.String("listen", "127.0.0.1:9443", "HTTP API 바인딩 주소")
		allowNonLoopback            = flag.Bool("allow-non-loopback", false, "비-루프백 바인딩 허용 (관리 토큰 필수)")
		allowInsecureRPCNonLoopback = flag.Bool("allow-insecure-rpc-non-loopback", false, "비-루프백 ggml-rpc 바인딩 허용 (무인증 프로토콜, 위험)")
		allowUnauthenticated        = flag.Bool("allow-unauthenticated", false, "루프백 전용 무인증 모드 허용 (로컬 테스트용)")
		metalServiceAllowAdmin      = flag.Bool("metal-service-allow-admin", false, "metal-service 프록시에서 추론 외 관리 API 허용")
		adminToken                  = flag.String("admin-token", os.Getenv("APPLE_GPU_ADMIN_TOKEN"), "관리 API Bearer 토큰 (환경변수 APPLE_GPU_ADMIN_TOKEN 권장)")
		adminTokenFile       = flag.String("admin-token-file", os.Getenv("APPLE_GPU_ADMIN_TOKEN_FILE"), "관리 API Bearer 토큰 파일 경로")
		rpcServerBin         = flag.String("rpc-server-bin", "rpc-server", "ggml-rpc 서버 바이너리 경로")
		rpcBindHost          = flag.String("rpc-bind-host", "127.0.0.1", "ggml-rpc 서버 바인딩 호스트")
		advertiseHost        = flag.String("advertise-host", "", "클라이언트에 광고할 호스트 주소 (비우면 rpc-bind-host)")
		metalServiceUpstream = flag.String("metal-service-upstream", "http://127.0.0.1:11434", "호스트 네이티브 metal-service 업스트림 URL (Ollama/MLX 등)")
		memLimitMiB          = flag.Uint64("memory-limit-mib", 0, "총 리스 메모리 예산 MiB (0이면 Metal 권장값 사용)")
		leaseTTL             = flag.Duration("lease-ttl", 15*time.Minute, "기본 리스 TTL")
		reapInterval         = flag.Duration("reap-interval", 30*time.Second, "만료 리스 회수 주기")
		printDevice          = flag.Bool("print-device", false, "Metal 디바이스 정보를 JSON으로 출력하고 종료")
		printVersion         = flag.Bool("version", false, "버전 정보를 출력하고 종료")
	)
	flag.Parse()

	if *printVersion {
		fmt.Println(versionString())
		return
	}

	resolvedToken, err := resolveAdminToken(*adminToken, *adminTokenFile)
	if err != nil {
		log.Fatalf("관리 토큰 로드 실패: %v", err)
	}

	if !*printDevice {
		if err := validateBindConfig(*listenAddr, *rpcBindHost, resolvedToken, *allowNonLoopback, *allowInsecureRPCNonLoopback, *allowUnauthenticated); err != nil {
			log.Fatalf("바인딩 설정 거부: %v", err)
		}
		if !isLoopbackHost(*rpcBindHost) {
			log.Printf("경고: ggml-rpc는 무인증 프로토콜입니다. 비-루프백(%s) 바인딩은 신뢰된 네트워크에서만 사용하세요.", *rpcBindHost)
		}
	}

	provider := metal.NewSystemProvider()
	rpcBackend := backend.NewGGMLRPCBackend(backend.GGMLRPCConfig{
		Binary:        *rpcServerBin,
		BindHost:      *rpcBindHost,
		AdvertiseHost: *advertiseHost,
	})

	advBaseURL := buildAdvertiseBaseURL(*listenAddr, *advertiseHost)
	msBackend, err := backend.NewMetalServiceBackend(backend.MetalServiceConfig{
		UpstreamURL:      *metalServiceUpstream,
		AdvertiseBaseURL: advBaseURL,
		AllowNonLoopback: *allowNonLoopback,
	})
	if err != nil {
		log.Fatalf("metal-service 백엔드 초기화 실패: %v", err)
	}

	mgr, err := lease.NewManager(provider, []backend.Backend{rpcBackend, msBackend}, lease.Config{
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
		AdminToken:             resolvedToken,
		AllowedHosts:           []string{*advertiseHost},
		AllowAnyHost:           *allowNonLoopback,
		AllowUnauthenticated:   *allowUnauthenticated,
		MetalServiceUpstream:   msBackend.Upstream(),
		MetalServiceAllowAdmin: *metalServiceAllowAdmin,
		TelemetryProvider:      metal.NewSystemTelemetryProvider(),
	})
	httpServer := &http.Server{
		Addr:              *listenAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      5 * time.Minute,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("apple-gpu-hostd 시작: listen=%s rpcBind=%s metalUpstream=%s", *listenAddr, *rpcBindHost, *metalServiceUpstream)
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

func runSetup(args []string) {
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("실행 파일 경로 확인 실패: %v", err)
	}
	opts, err := setup.DefaultOptions(exe)
	if err != nil {
		log.Fatalf("기본 setup 설정 실패: %v", err)
	}
	opts.Launchd.AdvertiseHost = setup.DetectAdvertiseHost(context.Background(), nil)

	fs := flag.NewFlagSet("setup", flag.ExitOnError)
	fs.StringVar(&opts.Launchd.ListenAddr, "listen", opts.Launchd.ListenAddr, "HTTP API 바인딩 주소")
	fs.StringVar(&opts.Launchd.RPCBindHost, "rpc-bind-host", opts.Launchd.RPCBindHost, "ggml-rpc 바인딩 호스트")
	fs.StringVar(&opts.Launchd.AdvertiseHost, "advertise-host", opts.Launchd.AdvertiseHost, "클라이언트에 광고할 호스트 주소")
	fs.StringVar(&opts.Launchd.RPCServerBin, "rpc-server-bin", opts.Launchd.RPCServerBin, "ggml-rpc 바이너리 경로")
	fs.StringVar(&opts.Launchd.MetalServiceUpstream, "metal-service-upstream", opts.Launchd.MetalServiceUpstream, "metal-service 업스트림 URL")
	fs.StringVar(&opts.Launchd.TokenFile, "admin-token-file", opts.Launchd.TokenFile, "관리 토큰 파일 경로")
	fs.StringVar(&opts.Launchd.PlistPath, "plist-path", opts.Launchd.PlistPath, "LaunchAgent plist 경로")
	fs.StringVar(&opts.Launchd.LogPath, "log-path", opts.Launchd.LogPath, "로그 파일 경로")
	fs.StringVar(&opts.Kubeconfig, "kubeconfig", "", "kubectl/helm kubeconfig 경로")
	fs.StringVar(&opts.Context, "context", "", "kubectl/helm 컨텍스트 이름")
	fs.StringVar(&opts.Namespace, "namespace", opts.Namespace, "DRA 드라이버 설치 네임스페이스")
	fs.StringVar(&opts.ReleaseName, "release-name", opts.ReleaseName, "Helm 릴리스 이름")
	fs.StringVar(&opts.SecretName, "secret-name", opts.SecretName, "hostd 토큰 Secret 이름")
	fs.StringVar(&opts.Chart, "chart", opts.Chart, "Helm 차트 경로 또는 OCI 주소")
	fs.StringVar(&opts.ChartVersion, "chart-version", "", "Helm 차트 버전")
	fs.StringVar(&opts.ImageRepository, "image-repository", "", "DRA 이미지 저장소 오버라이드")
	fs.StringVar(&opts.ImageTag, "image-tag", "", "DRA 이미지 태그 오버라이드")
	fs.BoolVar(&opts.SkipLaunchd, "skip-launchd", false, "LaunchAgent 설치 건너뛰기")
	fs.BoolVar(&opts.SkipK8s, "skip-k8s", false, "Kubernetes/Helm 설치 건너뛰기")
	fs.BoolVar(&opts.Wait, "wait", opts.Wait, "Helm 설치 완료까지 대기")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "실제 파일·클러스터 변경 없이 출력만 수행")
	_ = fs.Parse(args)

	out, err := setup.Run(context.Background(), opts, nil)
	if err != nil {
		log.Fatalf("원커맨드 설치 실패: %v", err)
	}
	fmt.Print(out)
}

func runTeardown(args []string) {
	opts, err := setup.DefaultTeardownOptions("")
	if err != nil {
		log.Fatalf("기본 teardown 설정 실패: %v", err)
	}

	fs := flag.NewFlagSet("teardown", flag.ExitOnError)
	fs.StringVar(&opts.Launchd.PlistPath, "plist-path", opts.Launchd.PlistPath, "LaunchAgent plist 경로")
	fs.StringVar(&opts.Launchd.TokenFile, "admin-token-file", opts.Launchd.TokenFile, "관리 토큰 파일 경로")
	fs.StringVar(&opts.Kubeconfig, "kubeconfig", "", "kubectl/helm kubeconfig 경로")
	fs.StringVar(&opts.Context, "context", "", "kubectl/helm 컨텍스트 이름")
	fs.StringVar(&opts.Namespace, "namespace", opts.Namespace, "DRA 드라이버 네임스페이스")
	fs.StringVar(&opts.ReleaseName, "release-name", opts.ReleaseName, "Helm 릴리스 이름")
	fs.StringVar(&opts.SecretName, "secret-name", opts.SecretName, "hostd 토큰 Secret 이름")
	fs.BoolVar(&opts.SkipK8s, "skip-k8s", false, "Kubernetes/Helm 제거 건너뛰기")
	fs.BoolVar(&opts.SkipLaunchd, "skip-launchd", false, "LaunchAgent 제거 건너뛰기")
	fs.BoolVar(&opts.DeleteNamespace, "delete-namespace", false, "네임스페이스까지 함께 삭제")
	fs.BoolVar(&opts.PurgeToken, "purge-token", false, "로컬 관리 토큰 파일까지 함께 삭제")
	fs.BoolVar(&opts.DryRun, "dry-run", false, "실제 삭제 없이 실행 예정 명령만 출력")
	_ = fs.Parse(args)

	out, err := setup.Teardown(context.Background(), opts, nil)
	if err != nil {
		log.Fatalf("원커맨드 제거 실패: %v", err)
	}
	fmt.Print(out)
}

func runDoctor(args []string) {
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("실행 파일 경로 확인 실패: %v", err)
	}
	def, err := launchd.DefaultConfig(exe)
	if err != nil {
		log.Fatalf("기본 설정 조회 실패: %v", err)
	}

	var opts setup.DoctorOptions
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	fs.StringVar(&opts.ListenAddr, "listen", def.ListenAddr, "hostd HTTP API 주소")
	fs.StringVar(&opts.MetalServiceUpstream, "metal-service-upstream", def.MetalServiceUpstream, "metal-service 업스트림 URL")
	fs.StringVar(&opts.RPCServerBin, "rpc-server-bin", def.RPCServerBin, "ggml-rpc 서버 바이너리 경로")
	fs.StringVar(&opts.TokenFile, "admin-token-file", def.TokenFile, "관리 토큰 파일 경로")
	fs.StringVar(&opts.Kubeconfig, "kubeconfig", "", "kubectl kubeconfig 경로")
	fs.StringVar(&opts.Context, "context", "", "kubectl 컨텍스트 이름")
	_ = fs.Parse(args)

	results, allOK := setup.RunDoctor(context.Background(), opts, nil, nil)
	fmt.Print(setup.FormatDoctorReport(results))
	if !allOK {
		os.Exit(1)
	}
}

func runInstall(args []string) {
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("실행 파일 경로 확인 실패: %v", err)
	}
	cfg, err := launchd.DefaultConfig(exe)
	if err != nil {
		log.Fatalf("기본 LaunchAgent 설정 실패: %v", err)
	}

	fs := flag.NewFlagSet("install", flag.ExitOnError)
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP API 바인딩 주소")
	fs.StringVar(&cfg.RPCBindHost, "rpc-bind-host", cfg.RPCBindHost, "ggml-rpc 바인딩 호스트")
	fs.StringVar(&cfg.AdvertiseHost, "advertise-host", cfg.AdvertiseHost, "클라이언트에 광고할 호스트 주소")
	fs.StringVar(&cfg.RPCServerBin, "rpc-server-bin", cfg.RPCServerBin, "ggml-rpc 바이너리 경로")
	fs.StringVar(&cfg.MetalServiceUpstream, "metal-service-upstream", cfg.MetalServiceUpstream, "metal-service 업스트림 URL")
	fs.StringVar(&cfg.TokenFile, "admin-token-file", cfg.TokenFile, "관리 토큰 파일 경로")
	fs.StringVar(&cfg.PlistPath, "plist-path", cfg.PlistPath, "LaunchAgent plist 경로")
	fs.StringVar(&cfg.LogPath, "log-path", cfg.LogPath, "로그 파일 경로")
	fs.BoolVar(&cfg.DryRun, "dry-run", false, "실제 파일 작성·등록 없이 출력만 수행")
	_ = fs.Parse(args)

	out, err := launchd.Install(context.Background(), cfg, nil)
	if err != nil {
		log.Fatalf("LaunchAgent 설치 실패: %v", err)
	}
	fmt.Print(out)
}

func runStatus() {
	out, err := launchd.Status(context.Background(), nil)
	if err != nil {
		log.Fatalf("%v", err)
	}
	fmt.Println(out)
}

func runUninstall(args []string) {
	cfg, err := launchd.DefaultConfig("")
	if err != nil {
		log.Fatalf("기본 LaunchAgent 설정 실패: %v", err)
	}
	fs := flag.NewFlagSet("uninstall", flag.ExitOnError)
	fs.StringVar(&cfg.PlistPath, "plist-path", cfg.PlistPath, "LaunchAgent plist 경로")
	fs.StringVar(&cfg.TokenFile, "admin-token-file", cfg.TokenFile, "관리 토큰 파일 경로")
	_ = fs.Parse(args)

	out, err := launchd.Uninstall(context.Background(), cfg, nil)
	if err != nil {
		log.Fatalf("LaunchAgent 제거 실패: %v", err)
	}
	fmt.Print(out)
}

func resolveAdminToken(inline, filePath string) (string, error) {
	if trimmed := strings.TrimSpace(inline); trimmed != "" {
		return trimmed, nil
	}
	if strings.TrimSpace(filePath) == "" {
		return "", nil
	}
	raw, err := os.ReadFile(filePath)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("토큰 파일(%s)이 비어 있습니다", filePath)
	}
	return token, nil
}

func buildAdvertiseBaseURL(listenAddr, advertiseHost string) string {
	host, port, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return "http://127.0.0.1:9443"
	}
	if trimmed := strings.TrimSpace(advertiseHost); trimmed != "" {
		host = trimmed
	}
	return "http://" + net.JoinHostPort(host, port)
}

func validateBindConfig(listenAddr, rpcBindHost, adminToken string, allowNonLoopback, allowInsecureRPCNonLoopback, allowUnauthenticated bool) error {
	listenHost, _, err := net.SplitHostPort(listenAddr)
	if err != nil {
		return fmt.Errorf("잘못된 --listen 주소(%q): %w", listenAddr, err)
	}
	if !isLoopbackHost(listenHost) && !allowNonLoopback {
		return fmt.Errorf("비-루프백 바인딩(listen=%s)은 기본 차단됩니다. 필요하면 --allow-non-loopback과 APPLE_GPU_ADMIN_TOKEN을 함께 지정하세요", listenHost)
	}
	if !isLoopbackHost(rpcBindHost) && (!allowNonLoopback || !allowInsecureRPCNonLoopback) {
		return fmt.Errorf("ggml-rpc는 무인증 프로토콜이므로 비-루프백 바인딩(rpcBind=%s)은 기본 차단됩니다. 신뢰된 네트워크에서만 --allow-non-loopback과 --allow-insecure-rpc-non-loopback을 함께 지정하세요", rpcBindHost)
	}
	if allowNonLoopback && adminToken == "" {
		return errors.New("--allow-non-loopback 사용 시 APPLE_GPU_ADMIN_TOKEN(또는 --admin-token)이 필수입니다")
	}
	if adminToken == "" && !allowUnauthenticated {
		return errors.New("관리 토큰이 비어 있습니다. APPLE_GPU_ADMIN_TOKEN 또는 --admin-token-file을 지정하세요(로컬 테스트 전용 무인증은 --allow-unauthenticated)")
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
