package setup

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/launchd"
)

const (
	// DefaultNamespace는 DRA 드라이버가 설치되는 기본 네임스페이스다.
	DefaultNamespace = "apple-gpu-system"
	// DefaultReleaseName은 기본 Helm 릴리스 이름이다.
	DefaultReleaseName = "apple-gpu"
	// DefaultSecretName은 hostd 관리 토큰이 저장되는 기본 Secret 이름이다.
	DefaultSecretName = "apple-gpu-hostd-token"
	// DefaultChart는 GHCR Helm OCI 차트 기본 주소다.
	DefaultChart = "oci://ghcr.io/jjang-go/charts/apple-gpu-k8s-driver"
)

// Runner는 외부 CLI(launchctl, kubectl, helm) 탐색 및 실행을 추상화한다.
type Runner interface {
	LookPath(file string) (string, error)
	Run(ctx context.Context, stdin []byte, name string, args ...string) (string, error)
}

type execRunner struct{}

func (execRunner) LookPath(file string) (string, error) {
	return exec.LookPath(file)
}

func (execRunner) Run(ctx context.Context, stdin []byte, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

type launchdAdapter struct {
	runner Runner
}

func (a launchdAdapter) Run(ctx context.Context, name string, args ...string) (string, error) {
	return a.runner.Run(ctx, nil, name, args...)
}

// Options는 원커맨드 설치(apple-gpu-hostd setup) 설정이다.
type Options struct {
	Launchd         launchd.Config
	SkipLaunchd     bool
	SkipK8s         bool
	DryRun          bool
	Wait            bool
	Kubeconfig      string
	Context         string
	Namespace       string
	ReleaseName     string
	SecretName      string
	Chart           string
	ChartVersion    string
	ImageRepository string
	ImageTag        string
}

// DefaultOptions는 기본 LaunchAgent·Kubernetes 설치 옵션을 반환한다.
func DefaultOptions(binaryPath string) (Options, error) {
	ldCfg, err := launchd.DefaultConfig(binaryPath)
	if err != nil {
		return Options{}, err
	}
	return Options{
		Launchd:     ldCfg,
		Wait:        true,
		Namespace:   DefaultNamespace,
		ReleaseName: DefaultReleaseName,
		SecretName:  DefaultSecretName,
		Chart:       DefaultChart,
	}, nil
}

// Run은 LaunchAgent 설치(또는 토큰 파일 보장)와 Kubernetes Namespace/Secret/Helm 설치를 순차 수행한다.
func Run(ctx context.Context, opts Options, runner Runner) (string, error) {
	if runner == nil {
		runner = execRunner{}
	}
	opts.Launchd.DryRun = opts.DryRun

	if !opts.SkipK8s {
		if strings.TrimSpace(opts.Namespace) == "" ||
			strings.TrimSpace(opts.ReleaseName) == "" ||
			strings.TrimSpace(opts.SecretName) == "" ||
			strings.TrimSpace(opts.Chart) == "" {
			return "", fmt.Errorf("필수 Kubernetes 옵션(namespace/release-name/secret-name/chart)이 비어 있습니다")
		}
	}

	var sb strings.Builder

	if !opts.SkipLaunchd {
		out, err := launchd.Install(ctx, opts.Launchd, launchdAdapter{runner: runner})
		if err != nil {
			return "", err
		}
		sb.WriteString(out)
		sb.WriteString("\n")
	} else if !opts.DryRun {
		_, created, err := launchd.EnsureTokenFile(opts.Launchd.TokenFile)
		if err != nil {
			return "", err
		}
		if created {
			fmt.Fprintf(&sb, "새 토큰 파일 생성 완료(0600): %s\n", opts.Launchd.TokenFile)
		} else {
			fmt.Fprintf(&sb, "기존 토큰 파일 재사용: %s\n", opts.Launchd.TokenFile)
		}
	}

	if !opts.SkipK8s {
		nsArgs, secretArgs, helmArgs := buildK8sCommands(opts)
		if opts.DryRun {
			sb.WriteString("# [dry-run] Kubernetes setup commands:\n")
			fmt.Fprintf(&sb, "kubectl %s | kubectl %s\n", strings.Join(nsArgs, " "), strings.Join(kubectlApplyArgs(opts), " "))
			fmt.Fprintf(&sb, "kubectl %s | kubectl %s\n", strings.Join(secretArgs, " "), strings.Join(kubectlApplyArgs(opts), " "))
			fmt.Fprintf(&sb, "helm %s\n", strings.Join(helmArgs, " "))
		} else {
			if _, err := runner.LookPath("kubectl"); err != nil {
				return "", fmt.Errorf("kubectl을 찾을 수 없습니다: %w", err)
			}
			if _, err := runner.LookPath("helm"); err != nil {
				return "", fmt.Errorf("helm을 찾을 수 없습니다: %w", err)
			}

			applyArgs := kubectlApplyArgs(opts)
			nsYAML, err := runner.Run(ctx, nil, "kubectl", nsArgs...)
			if err != nil {
				return "", fmt.Errorf("namespace 매니페스트 생성 실패: %w (%s)", err, nsYAML)
			}
			if out, err := runner.Run(ctx, []byte(nsYAML), "kubectl", applyArgs...); err != nil {
				return "", fmt.Errorf("namespace 적용 실패: %w (%s)", err, out)
			}

			secretYAML, err := runner.Run(ctx, nil, "kubectl", secretArgs...)
			if err != nil {
				return "", fmt.Errorf("secret 매니페스트 생성 실패: %w (%s)", err, secretYAML)
			}
			if out, err := runner.Run(ctx, []byte(secretYAML), "kubectl", applyArgs...); err != nil {
				return "", fmt.Errorf("secret 적용 실패: %w (%s)", err, out)
			}

			out, err := runner.Run(ctx, nil, "helm", helmArgs...)
			if err != nil {
				return "", fmt.Errorf("helm 설치 실패: %w (%s)", err, out)
			}
			fmt.Fprintf(&sb, "Kubernetes DRA 드라이버 설치 완료 (release=%s, namespace=%s)\n", opts.ReleaseName, opts.Namespace)
			if out != "" {
				sb.WriteString(out + "\n")
			}
		}
	}

	sb.WriteString("\n# 확인 및 2줄 빠른 시작:\n")
	sb.WriteString("kubectl get resourceslices\n")
	sb.WriteString("kubectl apply -f - <<'EOF'\n")
	sb.WriteString("apiVersion: v1\nkind: Pod\nmetadata:\n  name: apple-gpu-smoke\nspec:\n  restartPolicy: Never\n  containers:\n    - name: app\n      image: curlimages/curl:8.11.1\n      command: [\"sh\", \"-c\", \"echo OPENAI_BASE_URL=$OPENAI_BASE_URL\"]\n      resources:\n        limits:\n          gpu.apple.com/metal: 1\nEOF\n")
	return sb.String(), nil
}

func kubectlBaseArgs(opts Options) []string {
	var args []string
	if v := strings.TrimSpace(opts.Kubeconfig); v != "" {
		args = append(args, "--kubeconfig", v)
	}
	if v := strings.TrimSpace(opts.Context); v != "" {
		args = append(args, "--context", v)
	}
	return args
}

func kubectlApplyArgs(opts Options) []string {
	args := kubectlBaseArgs(opts)
	return append(args, "apply", "-f", "-")
}

func buildK8sCommands(opts Options) (nsArgs, secretArgs, helmArgs []string) {
	base := kubectlBaseArgs(opts)

	nsArgs = append(append([]string{}, base...), "create", "namespace", opts.Namespace, "--dry-run=client", "-o", "yaml")
	secretArgs = append(append([]string{}, base...),
		"create", "secret", "generic", opts.SecretName,
		"--namespace", opts.Namespace,
		"--from-file=token="+opts.Launchd.TokenFile,
		"--dry-run=client", "-o", "yaml",
	)

	if v := strings.TrimSpace(opts.Kubeconfig); v != "" {
		helmArgs = append(helmArgs, "--kubeconfig", v)
	}
	if v := strings.TrimSpace(opts.Context); v != "" {
		helmArgs = append(helmArgs, "--kube-context", v)
	}
	helmArgs = append(helmArgs,
		"upgrade", "--install", opts.ReleaseName, opts.Chart,
		"--namespace", opts.Namespace,
	)
	if v := strings.TrimSpace(opts.ChartVersion); v != "" {
		helmArgs = append(helmArgs, "--version", v)
	}
	helmArgs = append(helmArgs,
		"--set", "hostd.endpoint="+hostdEndpointURL(opts.Launchd.AdvertiseHost, opts.Launchd.ListenAddr),
		"--set", "hostd.existingSecretName="+opts.SecretName,
	)
	if v := strings.TrimSpace(opts.ImageRepository); v != "" {
		helmArgs = append(helmArgs, "--set", "image.repository="+v)
	}
	if v := strings.TrimSpace(opts.ImageTag); v != "" {
		helmArgs = append(helmArgs, "--set", "image.tag="+v)
	}
	if opts.Wait {
		helmArgs = append(helmArgs, "--wait", "--timeout", "90s")
	}
	return nsArgs, secretArgs, helmArgs
}

// DetectAdvertiseHost는 로컬 컨테이너 런타임(OrbStack, Docker Desktop, Colima/Lima, k3d)을 확인해
// K8s 클러스터에서 macOS 루프백으로 닿는 기본 호스트 DNS 이름을 반환한다.
func DetectAdvertiseHost(ctx context.Context, runner Runner) string {
	if runner == nil {
		runner = execRunner{}
	}
	if _, err := runner.LookPath("docker"); err == nil {
		if out, runErr := runner.Run(ctx, nil, "docker", "info", "--format", "{{.OperatingSystem}}"); runErr == nil {
			lower := strings.ToLower(out)
			switch {
			case strings.Contains(lower, "orbstack"):
				return "host.orb.internal"
			case strings.Contains(lower, "docker desktop"):
				return "host.docker.internal"
			case strings.Contains(lower, "colima"), strings.Contains(lower, "lima"):
				return "host.lima.internal"
			}
		}
	}
	if _, err := runner.LookPath("k3d"); err == nil {
		return "host.k3d.internal"
	}
	return "host.orb.internal"
}

func hostdEndpointURL(advertiseHost, listenAddr string) string {
	port := "9443"
	if idx := strings.LastIndex(listenAddr, ":"); idx >= 0 && idx+1 < len(listenAddr) {
		port = listenAddr[idx+1:]
	}
	host := strings.TrimSpace(advertiseHost)
	if host == "" {
		host = "host.orb.internal"
	}
	return fmt.Sprintf("http://%s:%s", host, port)
}
