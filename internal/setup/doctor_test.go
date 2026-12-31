package setup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type doctorFakeRunner struct {
	missing map[string]bool
	outputs map[string]string
	errs    map[string]error
}

func (f *doctorFakeRunner) LookPath(file string) (string, error) {
	if f.missing[file] {
		return "", errors.New("not found")
	}
	return "/usr/local/bin/" + file, nil
}

func (f *doctorFakeRunner) Run(_ context.Context, _ []byte, name string, args ...string) (string, error) {
	key := name + " " + strings.Join(args, " ")
	if err, ok := f.errs[key]; ok {
		return f.outputs[key], err
	}
	if out, ok := f.outputs[key]; ok {
		return out, nil
	}
	return "", nil
}

func TestDetectAdvertiseHost(t *testing.T) {
	cases := []struct {
		name    string
		missing map[string]bool
		osStr   string
		want    string
	}{
		{"orbstack", nil, "OrbStack", "host.orb.internal"},
		{"docker desktop", nil, "Docker Desktop", "host.docker.internal"},
		{"colima", nil, "Colima Linux", "host.lima.internal"},
		{"lima", nil, "Lima VM", "host.lima.internal"},
		{"k3d fallback when docker unknown", nil, "Ubuntu 24.04", "host.k3d.internal"},
		{"k3d when docker missing", map[string]bool{"docker": true}, "", "host.k3d.internal"},
		{"default when both missing", map[string]bool{"docker": true, "k3d": true}, "", "host.orb.internal"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := &doctorFakeRunner{
				missing: tc.missing,
				outputs: map[string]string{"docker info --format {{.OperatingSystem}}": tc.osStr},
			}
			if got := DetectAdvertiseHost(context.Background(), r); got != tc.want {
				t.Fatalf("DetectAdvertiseHost() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunDoctorAllOK(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "admin.token")
	if err := os.WriteFile(tokenFile, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatalf("토큰 파일 작성 실패: %v", err)
	}
	rpcBin := filepath.Join(dir, "rpc-server")
	if err := os.WriteFile(rpcBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("rpc-server 더미 작성 실패: %v", err)
	}

	r := &doctorFakeRunner{
		outputs: map[string]string{
			"kubectl get resourceslices -o jsonpath={.items[*].spec.driver}": "gpu.apple.com",
			"kubectl get deviceclasses -o jsonpath={.items[*].metadata.name}": "gpu.apple.com apple-gpu-service apple-gpu-rpc",
		},
	}

	results, ok := RunDoctor(context.Background(), DoctorOptions{
		ListenAddr:           addr,
		MetalServiceUpstream: srv.URL,
		RPCServerBin:         rpcBin,
		TokenFile:            tokenFile,
	}, r, srv.Client())
	if !ok {
		t.Fatalf("allOK=true 기대:\n%s", FormatDoctorReport(results))
	}
	for _, res := range results {
		if res.Status != "OK" {
			t.Fatalf("예상치 못한 비-OK 항목: %+v", res)
		}
	}
}

func TestRunDoctorFailuresAndWarnings(t *testing.T) {
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "admin.token")
	if err := os.WriteFile(tokenFile, []byte("secret-token\n"), 0o644); err != nil {
		t.Fatalf("토큰 파일 작성 실패: %v", err)
	}

	r := &doctorFakeRunner{
		missing: map[string]bool{"rpc-server": true},
		outputs: map[string]string{
			"kubectl get resourceslices -o jsonpath={.items[*].spec.driver}": "",
			"kubectl get deviceclasses -o jsonpath={.items[*].metadata.name}": "",
		},
	}

	results, ok := RunDoctor(context.Background(), DoctorOptions{
		ListenAddr:           "127.0.0.1:1",
		MetalServiceUpstream: "http://127.0.0.1:1",
		RPCServerBin:         "rpc-server",
		TokenFile:            tokenFile,
	}, r, &http.Client{Timeout: 500000000})
	if ok {
		t.Fatalf("hostd/k8s 실패 시 allOK=false 기대:\n%s", FormatDoctorReport(results))
	}

	byName := make(map[string]CheckResult, len(results))
	for _, res := range results {
		byName[res.Name] = res
	}
	if byName["hostd"].Status != "FAIL" {
		t.Fatalf("hostd FAIL 기대: %+v", byName["hostd"])
	}
	if byName["admin-token"].Status != "WARN" || !strings.Contains(byName["admin-token"].Detail, "0644") {
		t.Fatalf("admin-token 권한 WARN 기대: %+v", byName["admin-token"])
	}
	if byName["rpc-server"].Status != "WARN" {
		t.Fatalf("rpc-server WARN 기대: %+v", byName["rpc-server"])
	}
	if byName["k8s-resourceslice"].Status != "FAIL" || byName["k8s-deviceclass"].Status != "FAIL" {
		t.Fatalf("k8s FAIL 기대: rs=%+v dc=%+v", byName["k8s-resourceslice"], byName["k8s-deviceclass"])
	}

	// kubectl 누락 시 WARN으로 처리되어 hostd만 통과하면 panic 없이 반환
	rNoKube := &doctorFakeRunner{missing: map[string]bool{"kubectl": true, "rpc-server": true}}
	resNoKube, _ := RunDoctor(context.Background(), DoctorOptions{
		ListenAddr:           "127.0.0.1:1",
		MetalServiceUpstream: "http://127.0.0.1:1",
		TokenFile:            filepath.Join(dir, "missing.token"),
	}, rNoKube, &http.Client{Timeout: 500000000})
	if len(resNoKube) != 6 || resNoKube[4].Status != "WARN" || resNoKube[5].Status != "WARN" {
		t.Fatalf("kubectl 누락 시 WARN 2건 기대: %+v", resNoKube)
	}
}
