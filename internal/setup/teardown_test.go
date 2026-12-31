package setup

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jjang-go/apple-gpu-k8s-driver/internal/launchd"
)

func testTeardownOptions(dir string) TeardownOptions {
	return TeardownOptions{
		Launchd: launchd.Config{
			TokenFile: filepath.Join(dir, "admin.token"),
			PlistPath: filepath.Join(dir, launchd.Label+".plist"),
		},
		Namespace:   DefaultNamespace,
		ReleaseName: DefaultReleaseName,
		SecretName:  DefaultSecretName,
	}
}

func TestTeardownDryRunDoesNotExecuteOrDelete(t *testing.T) {
	dir := t.TempDir()
	opts := testTeardownOptions(dir)
	opts.DryRun = true
	opts.DeleteNamespace = true
	opts.PurgeToken = true

	if err := os.WriteFile(opts.Launchd.PlistPath, []byte("plist"), 0o644); err != nil {
		t.Fatalf("plist 작성 실패: %v", err)
	}
	if err := os.WriteFile(opts.Launchd.TokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatalf("토큰 작성 실패: %v", err)
	}

	runner := &fakeRunner{}
	out, err := Teardown(context.Background(), opts, runner)
	if err != nil {
		t.Fatalf("dry-run Teardown 실패: %v", err)
	}
	if len(runner.calls) != 0 {
		t.Fatalf("dry-run에서 외부 명령이 호출되었습니다: %+v", runner.calls)
	}
	if _, err := os.Stat(opts.Launchd.PlistPath); err != nil {
		t.Fatal("dry-run에서 plist가 삭제되었습니다")
	}
	if _, err := os.Stat(opts.Launchd.TokenFile); err != nil {
		t.Fatal("dry-run에서 토큰 파일이 삭제되었습니다")
	}
	for _, want := range []string{"helm uninstall", "kubectl delete secret", "kubectl delete namespace", "launchctl bootout", "rm -f"} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry-run 출력에 %q가 없습니다:\n%s", want, out)
		}
	}
}

func TestTeardownDefaultPreservesNamespaceAndToken(t *testing.T) {
	dir := t.TempDir()
	opts := testTeardownOptions(dir)
	opts.Context = "k3d-dev"

	if err := os.WriteFile(opts.Launchd.PlistPath, []byte("plist"), 0o644); err != nil {
		t.Fatalf("plist 작성 실패: %v", err)
	}
	if err := os.WriteFile(opts.Launchd.TokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatalf("토큰 작성 실패: %v", err)
	}

	runner := &fakeRunner{}
	if _, err := Teardown(context.Background(), opts, runner); err != nil {
		t.Fatalf("Teardown 실패: %v", err)
	}

	// 기대 순서: helm uninstall, kubectl delete secret, launchctl bootout
	if len(runner.calls) != 3 {
		t.Fatalf("호출 횟수 불일치: got=%d calls=%+v", len(runner.calls), runner.calls)
	}
	if runner.calls[0].name != "helm" || !strings.Contains(strings.Join(runner.calls[0].args, " "), "--kube-context k3d-dev uninstall apple-gpu") {
		t.Fatalf("helm uninstall 호출 불일치: %+v", runner.calls[0])
	}
	if runner.calls[1].name != "kubectl" || !strings.Contains(strings.Join(runner.calls[1].args, " "), "--context k3d-dev delete secret apple-gpu-hostd-token") {
		t.Fatalf("kubectl delete secret 호출 불일치: %+v", runner.calls[1])
	}
	if runner.calls[2].name != "launchctl" || runner.calls[2].args[0] != "bootout" {
		t.Fatalf("launchctl bootout 호출 불일치: %+v", runner.calls[2])
	}
	if _, err := os.Stat(opts.Launchd.PlistPath); !os.IsNotExist(err) {
		t.Fatal("Teardown 후 plist가 남아 있습니다")
	}
	if _, err := os.Stat(opts.Launchd.TokenFile); err != nil {
		t.Fatal("기본 Teardown에서 토큰 파일이 보존되지 않았습니다")
	}
}

func TestTeardownWithDeleteNamespaceAndPurgeToken(t *testing.T) {
	dir := t.TempDir()
	opts := testTeardownOptions(dir)
	opts.DeleteNamespace = true
	opts.PurgeToken = true

	if err := os.WriteFile(opts.Launchd.TokenFile, []byte("tok\n"), 0o600); err != nil {
		t.Fatalf("토큰 작성 실패: %v", err)
	}

	runner := &fakeRunner{}
	if _, err := Teardown(context.Background(), opts, runner); err != nil {
		t.Fatalf("Teardown 실패: %v", err)
	}

	// 기대 순서: helm uninstall, kubectl delete secret, kubectl delete namespace, launchctl bootout
	if len(runner.calls) != 4 {
		t.Fatalf("호출 횟수 불일치: got=%d calls=%+v", len(runner.calls), runner.calls)
	}
	if runner.calls[2].name != "kubectl" || !strings.Contains(strings.Join(runner.calls[2].args, " "), "delete namespace apple-gpu-system --ignore-not-found") {
		t.Fatalf("namespace 삭제 호출 불일치: %+v", runner.calls[2])
	}
	if _, err := os.Stat(opts.Launchd.TokenFile); !os.IsNotExist(err) {
		t.Fatal("--purge-token에도 토큰 파일이 남아 있습니다")
	}
}

func TestTeardownSkipFlagsAndValidation(t *testing.T) {
	dir := t.TempDir()

	// 대시로 시작하는 이름 거부 (인자 주입 방어)
	badOpts := testTeardownOptions(dir)
	badOpts.Namespace = "--all-namespaces"
	if _, err := Teardown(context.Background(), badOpts, &fakeRunner{}); err == nil {
		t.Fatal("대시로 시작하는 namespace가 허용되었습니다")
	}

	// helm 누락
	opts := testTeardownOptions(dir)
	opts.SkipLaunchd = true
	if _, err := Teardown(context.Background(), opts, &fakeRunner{missing: map[string]bool{"helm": true}}); err == nil || !strings.Contains(err.Error(), "helm") {
		t.Fatalf("helm 누락 오류 기대, 실제: %v", err)
	}

	// kubectl 누락
	if _, err := Teardown(context.Background(), opts, &fakeRunner{missing: map[string]bool{"kubectl": true}}); err == nil || !strings.Contains(err.Error(), "kubectl") {
		t.Fatalf("kubectl 누락 오류 기대, 실제: %v", err)
	}

	// SkipK8s: launchctl만 호출
	opts2 := testTeardownOptions(t.TempDir())
	opts2.SkipK8s = true
	r2 := &fakeRunner{}
	if _, err := Teardown(context.Background(), opts2, r2); err != nil {
		t.Fatalf("SkipK8s 실패: %v", err)
	}
	if len(r2.calls) != 1 || r2.calls[0].name != "launchctl" {
		t.Fatalf("SkipK8s 호출 불일치: %+v", r2.calls)
	}
}
