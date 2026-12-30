package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
)

const (
	defaultRPCBinary       = "rpc-server"
	defaultBindHost        = "127.0.0.1"
	defaultStartTimeout    = 5 * time.Second
	defaultStopTimeout     = 3 * time.Second
	defaultMaxStderrBytes  = 4096
	readinessPollInterval  = 25 * time.Millisecond
	readinessDialTimeout   = 200 * time.Millisecond
)

// GGMLRPCConfig는 ggml-rpc 워커 백엔드 설정이다.
type GGMLRPCConfig struct {
	Binary        string
	BindHost      string
	AdvertiseHost string
	StartTimeout  time.Duration
	StopTimeout   time.Duration
	ExtraArgs     []string
}

// GGMLRPCBackend는 llama.cpp rpc-server 프로세스를 리스별로 기동·종료한다.
type GGMLRPCBackend struct {
	cfg GGMLRPCConfig
}

// NewGGMLRPCBackend는 기본값을 채운 GGMLRPCBackend를 생성한다.
func NewGGMLRPCBackend(cfg GGMLRPCConfig) *GGMLRPCBackend {
	if cfg.Binary == "" {
		cfg.Binary = defaultRPCBinary
	}
	if cfg.BindHost == "" {
		cfg.BindHost = defaultBindHost
	}
	if cfg.AdvertiseHost == "" {
		cfg.AdvertiseHost = cfg.BindHost
	}
	if cfg.StartTimeout <= 0 {
		cfg.StartTimeout = defaultStartTimeout
	}
	if cfg.StopTimeout <= 0 {
		cfg.StopTimeout = defaultStopTimeout
	}
	return &GGMLRPCBackend{cfg: cfg}
}

// Mode는 api.ModeGGMLRPC를 반환한다.
func (b *GGMLRPCBackend) Mode() api.Mode {
	return api.ModeGGMLRPC
}

// Start는 빈 TCP 포트를 할당해 rpc-server를 실행하고 준비 완료 시 Handle을 반환한다.
func (b *GGMLRPCBackend) Start(ctx context.Context, spec StartSpec) (Handle, error) {
	port, err := allocateTCPPort(b.cfg.BindHost)
	if err != nil {
		return Handle{}, fmt.Errorf("TCP 포트 할당 실패: %w", err)
	}

	bindAddr := net.JoinHostPort(b.cfg.BindHost, strconv.Itoa(port))
	advertiseAddr := net.JoinHostPort(b.cfg.AdvertiseHost, strconv.Itoa(port))

	args := make([]string, 0, 4+len(b.cfg.ExtraArgs))
	args = append(args, "-H", b.cfg.BindHost, "-p", strconv.Itoa(port))
	args = append(args, b.cfg.ExtraArgs...)

	stderrBuf := &limitedBuffer{max: defaultMaxStderrBytes}
	cmd := exec.Command(b.cfg.Binary, args...)
	cmd.Env = sanitizedEnv()
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return Handle{}, fmt.Errorf("rpc-server 실행 실패(%s): %w", b.cfg.Binary, err)
	}

	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()

	var stopOnce sync.Once
	var stopErr error
	stopFn := func(stopCtx context.Context) error {
		stopOnce.Do(func() {
			stopErr = stopProcess(stopCtx, cmd.Process, done, b.cfg.StopTimeout)
		})
		return stopErr
	}

	if err := waitForTCP(ctx, bindAddr, done, &waitErr, b.cfg.StartTimeout, stderrBuf); err != nil {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), b.cfg.StopTimeout)
		defer cancel()
		_ = stopFn(cleanupCtx)
		return Handle{}, err
	}

	return Handle{
		Endpoint: advertiseAddr,
		Stop:     stopFn,
	}, nil
}

func allocateTCPPort(host string) (int, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		return 0, err
	}
	return port, nil
}

func waitForTCP(ctx context.Context, addr string, done <-chan struct{}, waitErr *error, timeout time.Duration, stderrBuf *limitedBuffer) error {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(readinessPollInterval)
	defer ticker.Stop()

	for {
		conn, err := net.DialTimeout("tcp", addr, readinessDialTimeout)
		if err == nil {
			_ = conn.Close()
			return nil
		}

		select {
		case <-done:
			msg := strings.TrimSpace(stderrBuf.String())
			if msg != "" {
				return fmt.Errorf("rpc-server가 조기 종료됨(%v): %s", *waitErr, msg)
			}
			return fmt.Errorf("rpc-server가 조기 종료됨: %v", *waitErr)
		case <-ctx.Done():
			return fmt.Errorf("rpc-server 준비 대기 취소됨: %w", ctx.Err())
		case <-deadline.C:
			msg := strings.TrimSpace(stderrBuf.String())
			if msg != "" {
				return fmt.Errorf("rpc-server 준비 시간 초과(%s): %s", addr, msg)
			}
			return fmt.Errorf("rpc-server 준비 시간 초과(%s)", addr)
		case <-ticker.C:
		}
	}
}

func stopProcess(ctx context.Context, proc *os.Process, done <-chan struct{}, timeout time.Duration) error {
	if proc == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	default:
	}

	if err := proc.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		_ = proc.Kill()
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		_ = proc.Kill()
		return waitWithGrace(done, time.Second)
	case <-timer.C:
		_ = proc.Kill()
		return waitWithGrace(done, time.Second)
	}
}

func waitWithGrace(done <-chan struct{}, grace time.Duration) error {
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-done:
		return nil
	case <-timer.C:
		return errors.New("rpc-server 프로세스 종료 대기 시간 초과")
	}
}

// limitedBuffer는 stderr 진단 메시지를 최대 크기까지만 스레드 안전하게 보관한다.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	remain := b.max - b.buf.Len()
	if remain > 0 {
		if len(p) > remain {
			b.buf.Write(p[:remain])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var allowedEnvKeys = []string{"PATH", "HOME", "TMPDIR", "USER", "LANG"}

// sanitizedEnv는 호스트의 비밀 환경변수(APPLE_GPU_ADMIN_TOKEN 등)가 워커로 상속되지 않도록 최소 목록만 전달한다.
func sanitizedEnv() []string {
	env := make([]string, 0, len(allowedEnvKeys))
	for _, k := range allowedEnvKeys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return env
}
