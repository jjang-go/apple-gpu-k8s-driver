package setup

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/launchd"
)

// TeardownOptions는 원커맨드 역순 정리(apple-gpu-hostd teardown) 설정이다.
type TeardownOptions struct {
	Launchd         launchd.Config
	SkipK8s         bool
	SkipLaunchd     bool
	DeleteNamespace bool
	PurgeToken      bool
	DryRun          bool
	Kubeconfig      string
	Context         string
	Namespace       string
	ReleaseName     string
	SecretName      string
}

// DefaultTeardownOptions는 기본 teardown 옵션을 반환한다.
func DefaultTeardownOptions(binaryPath string) (TeardownOptions, error) {
	ldCfg, err := launchd.DefaultConfig(binaryPath)
	if err != nil {
		return TeardownOptions{}, err
	}
	return TeardownOptions{
		Launchd:     ldCfg,
		Namespace:   DefaultNamespace,
		ReleaseName: DefaultReleaseName,
		SecretName:  DefaultSecretName,
	}, nil
}

// Teardown은 setup의 역순으로 Kubernetes 리소스, LaunchAgent, 선택적 토큰 파일을 정리한다.
func Teardown(ctx context.Context, opts TeardownOptions, runner Runner) (string, error) {
	if runner == nil {
		runner = execRunner{}
	}

	if !opts.SkipK8s {
		for _, pair := range []struct {
			name string
			val  string
		}{
			{"namespace", opts.Namespace},
			{"release-name", opts.ReleaseName},
			{"secret-name", opts.SecretName},
		} {
			v := strings.TrimSpace(pair.val)
			if v == "" || strings.HasPrefix(v, "-") {
				return "", fmt.Errorf("유효하지 않은 %s 값입니다: %q", pair.name, pair.val)
			}
		}
	}

	var sb strings.Builder

	// 1. Kubernetes 정리 (setup의 역순: Helm 릴리스 → Secret → 선택적 Namespace)
	if !opts.SkipK8s {
		helmArgs, secretArgs, nsArgs := buildTeardownK8sCommands(opts)
		if opts.DryRun {
			sb.WriteString("# [dry-run] Kubernetes teardown commands:\n")
			fmt.Fprintf(&sb, "helm %s\n", strings.Join(helmArgs, " "))
			fmt.Fprintf(&sb, "kubectl %s\n", strings.Join(secretArgs, " "))
			if opts.DeleteNamespace {
				fmt.Fprintf(&sb, "kubectl %s\n", strings.Join(nsArgs, " "))
			}
		} else {
			if _, err := runner.LookPath("helm"); err != nil {
				return "", fmt.Errorf("helm을 찾을 수 없습니다: %w", err)
			}
			if _, err := runner.LookPath("kubectl"); err != nil {
				return "", fmt.Errorf("kubectl을 찾을 수 없습니다: %w", err)
			}

			if out, err := runner.Run(ctx, nil, "helm", helmArgs...); err != nil {
				return "", fmt.Errorf("helm 제거 실패: %w (%s)", err, out)
			}
			if out, err := runner.Run(ctx, nil, "kubectl", secretArgs...); err != nil {
				return "", fmt.Errorf("secret 삭제 실패: %w (%s)", err, out)
			}
			fmt.Fprintf(&sb, "Kubernetes 리소스 정리 완료 (release=%s, secret=%s, namespace=%s)\n",
				opts.ReleaseName, opts.SecretName, opts.Namespace)

			if opts.DeleteNamespace {
				if out, err := runner.Run(ctx, nil, "kubectl", nsArgs...); err != nil {
					return "", fmt.Errorf("namespace 삭제 실패: %w (%s)", err, out)
				}
				fmt.Fprintf(&sb, "Namespace 삭제 완료: %s\n", opts.Namespace)
			} else {
				fmt.Fprintf(&sb, "Namespace 보존됨: %s (삭제하려면 --delete-namespace 사용)\n", opts.Namespace)
			}
		}
	}

	// 2. macOS LaunchAgent 정리
	if !opts.SkipLaunchd {
		if opts.DryRun {
			sb.WriteString("\n# [dry-run] LaunchAgent teardown commands:\n")
			fmt.Fprintf(&sb, "launchctl bootout gui/%d/%s\n", os.Getuid(), launchd.Label)
			fmt.Fprintf(&sb, "rm -f %s\n", opts.Launchd.PlistPath)
		} else {
			out, err := launchd.Uninstall(ctx, opts.Launchd, launchdAdapter{runner: runner})
			if err != nil {
				return "", err
			}
			sb.WriteString(out)
		}
	}

	// 3. 관리 토큰 파일 정리 (기본 보존, --purge-token 명시 시에만 삭제)
	if opts.PurgeToken {
		if strings.TrimSpace(opts.Launchd.TokenFile) == "" {
			return "", fmt.Errorf("토큰 파일 경로가 비어 있습니다")
		}
		if opts.DryRun {
			sb.WriteString("\n# [dry-run] Token purge:\n")
			fmt.Fprintf(&sb, "rm -f %s\n", opts.Launchd.TokenFile)
		} else {
			if err := os.Remove(opts.Launchd.TokenFile); err != nil && !os.IsNotExist(err) {
				return "", fmt.Errorf("토큰 파일 삭제 실패(%s): %w", opts.Launchd.TokenFile, err)
			}
			fmt.Fprintf(&sb, "토큰 파일 삭제 완료: %s\n", opts.Launchd.TokenFile)
		}
	} else if !opts.DryRun && opts.Launchd.TokenFile != "" {
		fmt.Fprintf(&sb, "토큰 파일 보존됨: %s (삭제하려면 --purge-token 사용)\n", opts.Launchd.TokenFile)
	}

	return sb.String(), nil
}

func buildTeardownK8sCommands(opts TeardownOptions) (helmArgs, secretArgs, nsArgs []string) {
	if v := strings.TrimSpace(opts.Kubeconfig); v != "" {
		helmArgs = append(helmArgs, "--kubeconfig", v)
	}
	if v := strings.TrimSpace(opts.Context); v != "" {
		helmArgs = append(helmArgs, "--kube-context", v)
	}
	helmArgs = append(helmArgs, "uninstall", opts.ReleaseName, "--namespace", opts.Namespace, "--ignore-not-found")

	base := kubectlBaseArgs(Options{Kubeconfig: opts.Kubeconfig, Context: opts.Context})
	secretArgs = append(append([]string{}, base...), "delete", "secret", opts.SecretName, "--namespace", opts.Namespace, "--ignore-not-found")
	nsArgs = append(append([]string{}, base...), "delete", "namespace", opts.Namespace, "--ignore-not-found")
	return helmArgs, secretArgs, nsArgs
}
