package setup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/launchd"
)

type recordedCall struct {
	name  string
	args  []string
	stdin string
}

type fakeRunner struct {
	missing map[string]bool
	calls   []recordedCall
}

func (f *fakeRunner) LookPath(file string) (string, error) {
	if f.missing[file] {
		return "", errors.New("not found")
	}
	return "/usr/local/bin/" + file, nil
}

func (f *fakeRunner) Run(_ context.Context, stdin []byte, name string, args ...string) (string, error) {
	f.calls = append(f.calls, recordedCall{
		name:  name,
		args:  append([]string{}, args...),
		stdin: string(stdin),
	})
	if name == "kubectl" && len(args) > 0 && strings.Contains(strings.Join(args, " "), "create namespace") {
		return "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: apple-gpu-system\n", nil
	}
	if name == "kubectl" && len(args) > 0 && strings.Contains(strings.Join(args, " "), "create secret") {
		return "apiVersion: v1\nkind: Secret\nmetadata:\n  name: apple-gpu-hostd-token\n", nil
	}
	return "ok", nil
}

func testOptions(dir string) Options {
	return Options{
		Launchd: launchd.Config{
			BinaryPath:           "/usr/local/bin/apple-gpu-hostd",
			ListenAddr:           "127.0.0.1:9443",
			RPCBindHost:          "127.0.0.1",
			AdvertiseHost:        "host.orb.internal",
			RPCServerBin:         "rpc-server",
			MetalServiceUpstream: "http://127.0.0.1:11434",
			TokenFile:            filepath.Join(dir, "admin.token"),
			PlistPath:            filepath.Join(dir, launchd.Label+".plist"),
			LogPath:              filepath.Join(dir, "hostd.log"),
		},
		Wait:        true,
		Namespace:   DefaultNamespace,
		ReleaseName: DefaultReleaseName,
		SecretName:  DefaultSecretName,
		Chart:       DefaultChart,
	}
}

func TestRunDryRunDoesNotExecuteOrWriteFiles(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.DryRun = true

	runner := &fakeRunner{}
	out, err := Run(context.Background(), opts, runner)
	if err != nil {
		t.Fatalf("dry-run Run 실패: %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("dry-run에서 외부 명령이 호출되었습니다: %+v", runner.calls)
	}
	if _, err := os.Stat(opts.Launchd.TokenFile); !os.IsNotExist(err) {
		t.Fatal("dry-run에서 토큰 파일이 생성되었습니다")
	}
	if _, err := os.Stat(opts.Launchd.PlistPath); !os.IsNotExist(err) {
		t.Fatal("dry-run에서 plist 파일이 생성되었습니다")
	}
	for _, want := range []string{"kubectl", "helm", DefaultChart, "gpu.apple.com/metal"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry-run 출력에 %q가 없습니다:\n%s", want, out)
		}
	}
}

func TestRunFullSequenceAndNoSecretInArgs(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.Context = "k3d-dev"
	opts.ChartVersion = "0.1.0"

	runner := &fakeRunner{}
	if _, err := Run(context.Background(), opts, runner); err != nil {
		t.Fatalf("Run 실패: %v", err)
	}

	rawToken, err := os.ReadFile(opts.Launchd.TokenFile)
	if err != nil {
		t.Fatalf("토큰 파일 읽기 실패: %v", err)
	}
	token := strings.TrimSpace(string(rawToken))

	// 기대 순서: launchctl bootout, launchctl bootstrap,
	// kubectl create ns, kubectl apply, kubectl create secret, kubectl apply, helm upgrade
	if len(runner.calls) != 7 {
		t.Fatalf("호출 횟수 불일치: got=%d calls=%+v", len(runner.calls), runner.calls)
	}
	for _, c := range runner.calls {
		joined := strings.Join(c.args, " ")
		if token != "" && strings.Contains(joined, token) {
			t.Fatalf("CLI 인자에 토큰 원문이 노출되었습니다: %s %s", c.name, joined)
		}
	}

	if runner.calls[2].name != "kubectl" || !strings.Contains(strings.Join(runner.calls[2].args, " "), "create namespace") {
		t.Fatalf("namespace 생성 단계 불일치: %+v", runner.calls[2])
	}
	if runner.calls[3].name != "kubectl" || !strings.Contains(runner.calls[3].stdin, "kind: Namespace") {
		t.Fatalf("namespace apply stdin 불일치: %+v", runner.calls[3])
	}
	if runner.calls[4].name != "kubectl" || !strings.Contains(strings.Join(runner.calls[4].args, " "), "--from-file=token="+opts.Launchd.TokenFile) {
		t.Fatalf("secret 생성 단계 불일치: %+v", runner.calls[4])
	}
	if runner.calls[5].name != "kubectl" || !strings.Contains(runner.calls[5].stdin, "kind: Secret") {
		t.Fatalf("secret apply stdin 불일치: %+v", runner.calls[5])
	}

	helmJoined := strings.Join(runner.calls[6].args, " ")
	for _, want := range []string{"--kube-context k3d-dev", "upgrade --install", "--version 0.1.0", "--wait", "--timeout 90s"} {
		if !strings.Contains(helmJoined, want) {
			t.Fatalf("helm 인자에 %q가 없습니다: %s", want, helmJoined)
		}
	}
}

func TestRunMissingToolsAndSkipFlags(t *testing.T) {
	dir := t.TempDir()

	// kubectl 누락
	opts := testOptions(dir)
	opts.SkipLaunchd = true
	if _, err := Run(context.Background(), opts, &fakeRunner{missing: map[string]bool{"kubectl": true}}); err == nil || !strings.Contains(err.Error(), "kubectl") {
		t.Fatalf("kubectl 누락 오류 기대, 실제: %v", err)
	}

	// helm 누락
	if _, err := Run(context.Background(), opts, &fakeRunner{missing: map[string]bool{"helm": true}}); err == nil || !strings.Contains(err.Error(), "helm") {
		t.Fatalf("helm 누락 오류 기대, 실제: %v", err)
	}

	// SkipK8s: launchctl 2회만 호출
	opts2 := testOptions(t.TempDir())
	opts2.SkipK8s = true
	r2 := &fakeRunner{}
	if _, err := Run(context.Background(), opts2, r2); err != nil {
		t.Fatalf("SkipK8s 실패: %v", err)
	}
	if len(r2.calls) != 2 || r2.calls[0].name != "launchctl" {
		t.Fatalf("SkipK8s 호출 시퀀스 불일치: %+v", r2.calls)
	}

	// SkipLaunchd + 정상 K8s: kubectl/helm 5회만 호출
	opts3 := testOptions(t.TempDir())
	opts3.SkipLaunchd = true
	r3 := &fakeRunner{}
	if _, err := Run(context.Background(), opts3, r3); err != nil {
		t.Fatalf("SkipLaunchd 실패: %v", err)
	}
	if len(r3.calls) != 5 || r3.calls[0].name != "kubectl" {
		t.Fatalf("SkipLaunchd 호출 시퀀스 불일치: %+v", r3.calls)
	}
}
