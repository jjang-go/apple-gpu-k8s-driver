package launchd

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Label은 macOS LaunchAgent 서비스 식별자다.
const Label = "com.apple-gpu-k8s-driver.hostd"

// Config는 LaunchAgent 설치·제거·상태 조회 설정이다.
type Config struct {
	BinaryPath           string
	ListenAddr           string
	RPCBindHost          string
	AdvertiseHost        string
	RPCServerBin         string
	MetalServiceUpstream string
	TokenFile            string
	PlistPath            string
	LogPath              string
	DryRun               bool
}

// Runner는 launchctl 외부 명령 실행을 추상화한다.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// DefaultConfig는 현재 사용자 홈 디렉터리 기준 기본 LaunchAgent 설정을 반환한다.
// 실행 파일과 같은 디렉터리에 rpc-server가 있으면 해당 절대 경로를 기본값으로 사용한다.
func DefaultConfig(binaryPath string) (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, fmt.Errorf("홈 디렉터리 확인 실패: %w", err)
	}
	rpcServerBin := "rpc-server"
	if binaryPath != "" {
		candidate := filepath.Join(filepath.Dir(binaryPath), "rpc-server")
		if info, statErr := os.Stat(candidate); statErr == nil && !info.IsDir() {
			rpcServerBin = candidate
		}
	}
	return Config{
		BinaryPath:           binaryPath,
		ListenAddr:           "127.0.0.1:9443",
		RPCBindHost:          "127.0.0.1",
		AdvertiseHost:        "host.orb.internal",
		RPCServerBin:         rpcServerBin,
		MetalServiceUpstream: "http://127.0.0.1:11434",
		TokenFile:            filepath.Join(home, ".config", "apple-gpu-hostd", "admin.token"),
		PlistPath:            filepath.Join(home, "Library", "LaunchAgents", Label+".plist"),
		LogPath:              filepath.Join(home, "Library", "Logs", "apple-gpu-hostd.log"),
	}, nil
}

// EnsureTokenFile은 토큰 파일이 없으면 0700 디렉터리와 0600 랜덤 32바이트 hex 토큰 파일을 생성한다.
func EnsureTokenFile(path string) (token string, created bool, err error) {
	if raw, readErr := os.ReadFile(path); readErr == nil {
		trimmed := strings.TrimSpace(string(raw))
		if trimmed != "" {
			return trimmed, false, nil
		}
	} else if !os.IsNotExist(readErr) {
		return "", false, fmt.Errorf("토큰 파일 읽기 실패(%s): %w", path, readErr)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, fmt.Errorf("토큰 디렉터리 생성 실패: %w", err)
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", false, fmt.Errorf("랜덤 토큰 생성 실패: %w", err)
	}
	tok := hex.EncodeToString(buf)
	if err := os.WriteFile(path, []byte(tok+"\n"), 0o600); err != nil {
		return "", false, fmt.Errorf("토큰 파일 쓰기 실패(%s): %w", path, err)
	}
	return tok, true, nil
}

// RenderPlist는 토큰 값을 본문에 넣지 않고 --admin-token-file만 참조하는 LaunchAgent plist XML을 생성한다.
func RenderPlist(cfg Config) ([]byte, error) {
	if cfg.BinaryPath == "" || cfg.TokenFile == "" || cfg.PlistPath == "" || cfg.LogPath == "" {
		return nil, fmt.Errorf("LaunchAgent 필수 경로(BinaryPath/TokenFile/PlistPath/LogPath)가 비어 있습니다")
	}

	args := []string{
		cfg.BinaryPath,
		"--listen", cfg.ListenAddr,
		"--rpc-bind-host", cfg.RPCBindHost,
		"--advertise-host", cfg.AdvertiseHost,
		"--rpc-server-bin", cfg.RPCServerBin,
		"--metal-service-upstream", cfg.MetalServiceUpstream,
		"--admin-token-file", cfg.TokenFile,
	}

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	buf.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	buf.WriteString(`<plist version="1.0">` + "\n")
	buf.WriteString("<dict>\n")
	writeKVString(&buf, "Label", Label)
	buf.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	for _, a := range args {
		buf.WriteString("    <string>")
		_ = xml.EscapeText(&buf, []byte(a))
		buf.WriteString("</string>\n")
	}
	buf.WriteString("  </array>\n")
	buf.WriteString("  <key>RunAtLoad</key>\n  <true/>\n")
	buf.WriteString("  <key>KeepAlive</key>\n  <true/>\n")
	writeKVString(&buf, "StandardOutPath", cfg.LogPath)
	writeKVString(&buf, "StandardErrorPath", cfg.LogPath)
	buf.WriteString("</dict>\n</plist>\n")
	return buf.Bytes(), nil
}

func writeKVString(buf *bytes.Buffer, key, val string) {
	buf.WriteString("  <key>")
	_ = xml.EscapeText(buf, []byte(key))
	buf.WriteString("</key>\n  <string>")
	_ = xml.EscapeText(buf, []byte(val))
	buf.WriteString("</string>\n")
}

// Install은 토큰 파일·plist를 준비하고 launchctl로 서비스를 등록·기동한다.
func Install(ctx context.Context, cfg Config, runner Runner) (string, error) {
	if runner == nil {
		runner = execRunner{}
	}
	plistBytes, err := RenderPlist(cfg)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	if cfg.DryRun {
		fmt.Fprintf(&sb, "# [dry-run] Token file: %s (mode 0600)\n", cfg.TokenFile)
		fmt.Fprintf(&sb, "# [dry-run] Plist path: %s\n", cfg.PlistPath)
		sb.Write(plistBytes)
		sb.WriteString("\n# K8s setup:\n")
		sb.WriteString(k8sInstallHint(cfg.TokenFile, cfg.AdvertiseHost, cfg.ListenAddr))
		return sb.String(), nil
	}

	_, created, err := EnsureTokenFile(cfg.TokenFile)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(cfg.PlistPath), 0o755); err != nil {
		return "", fmt.Errorf("LaunchAgents 디렉터리 생성 실패: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.LogPath), 0o755); err != nil {
		return "", fmt.Errorf("로그 디렉터리 생성 실패: %w", err)
	}
	if err := os.WriteFile(cfg.PlistPath, plistBytes, 0o644); err != nil {
		return "", fmt.Errorf("plist 작성 실패(%s): %w", cfg.PlistPath, err)
	}

	target := fmt.Sprintf("gui/%d", os.Getuid())
	// 기존 서비스가 있으면 무시하고 재등록한다.
	_, _ = runner.Run(ctx, "launchctl", "bootout", target+"/"+Label)
	if out, err := runner.Run(ctx, "launchctl", "bootstrap", target, cfg.PlistPath); err != nil {
		return "", fmt.Errorf("launchctl bootstrap 실패: %w (%s)", err, out)
	}

	tokenStatus := "기존 토큰 재사용"
	if created {
		tokenStatus = "새 토큰 생성 완료(0600)"
	}
	fmt.Fprintf(&sb, "LaunchAgent 설치 완료: %s\n토큰 파일: %s (%s)\nplist: %s\n로그: %s\n\n", Label, cfg.TokenFile, tokenStatus, cfg.PlistPath, cfg.LogPath)
	sb.WriteString(k8sInstallHint(cfg.TokenFile, cfg.AdvertiseHost, cfg.ListenAddr))
	return sb.String(), nil
}

// Uninstall은 LaunchAgent 등록을 해제하고 plist 파일을 삭제한다(토큰 파일은 보존).
func Uninstall(ctx context.Context, cfg Config, runner Runner) (string, error) {
	if runner == nil {
		runner = execRunner{}
	}
	target := fmt.Sprintf("gui/%d/%s", os.Getuid(), Label)
	_, _ = runner.Run(ctx, "launchctl", "bootout", target)
	if err := os.Remove(cfg.PlistPath); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("plist 삭제 실패(%s): %w", cfg.PlistPath, err)
	}
	return fmt.Sprintf("LaunchAgent 제거 완료: %s (토큰 파일 보존: %s)\n", Label, cfg.TokenFile), nil
}

// Status는 launchctl print로 서비스 등록 상태를 조회한다.
func Status(ctx context.Context, runner Runner) (string, error) {
	if runner == nil {
		runner = execRunner{}
	}
	target := fmt.Sprintf("gui/%d/%s", os.Getuid(), Label)
	out, err := runner.Run(ctx, "launchctl", "print", target)
	if err != nil {
		return "", fmt.Errorf("서비스 미실행 또는 미등록(%s): %w", target, err)
	}
	return out, nil
}

func k8sInstallHint(tokenFile, advertiseHost, listenAddr string) string {
	port := "9443"
	if idx := strings.LastIndex(listenAddr, ":"); idx >= 0 && idx+1 < len(listenAddr) {
		port = listenAddr[idx+1:]
	}
	host := advertiseHost
	if host == "" {
		host = "host.orb.internal"
	}
	return fmt.Sprintf(`kubectl create namespace apple-gpu-system
kubectl create secret generic apple-gpu-hostd-token \
  --namespace apple-gpu-system \
  --from-file=token=%s
helm upgrade --install apple-gpu oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver \
  --namespace apple-gpu-system \
  --set hostd.endpoint=http://%s:%s \
  --set hostd.existingSecretName=apple-gpu-hostd-token
`, tokenFile, host, port)
}
