package setup

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// DoctorOptions는 apple-gpu-hostd doctor 진단 옵션이다.
type DoctorOptions struct {
	ListenAddr           string
	MetalServiceUpstream string
	RPCServerBin         string
	TokenFile            string
	Kubeconfig           string
	Context              string
}

// CheckResult는 단일 진단 항목의 결과다.
type CheckResult struct {
	Name   string
	Status string // "OK", "WARN", "FAIL"
	Detail string
}

// RunDoctor는 호스트 데몬, 토큰, 백엔드, Kubernetes DRA 상태를 점검한다.
// FAIL 항목이 하나라도 있으면 두 번째 반환값은 false다.
func RunDoctor(ctx context.Context, opts DoctorOptions, runner Runner, client *http.Client) ([]CheckResult, bool) {
	if runner == nil {
		runner = execRunner{}
	}
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}

	results := []CheckResult{
		checkHostd(ctx, client, opts.ListenAddr),
		checkAdminToken(opts.TokenFile),
		checkRPCServer(runner, opts.RPCServerBin),
		checkMetalService(ctx, client, opts.MetalServiceUpstream),
	}
	results = append(results, checkKubernetes(ctx, runner, opts)...)

	allOK := true
	for _, r := range results {
		if r.Status == "FAIL" {
			allOK = false
			break
		}
	}
	return results, allOK
}

// FormatDoctorReport는 진단 결과를 사람이 읽기 쉬운 텍스트로 정렬해 반환한다.
func FormatDoctorReport(results []CheckResult) string {
	var sb strings.Builder
	for _, r := range results {
		fmt.Fprintf(&sb, "[%-4s] %-18s %s\n", r.Status, r.Name, r.Detail)
	}
	return sb.String()
}

func checkHostd(ctx context.Context, client *http.Client, listenAddr string) CheckResult {
	addr := strings.TrimSpace(listenAddr)
	if addr == "" {
		addr = "127.0.0.1:9443"
	}
	url := fmt.Sprintf("http://%s/v1/healthz", addr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return CheckResult{Name: "hostd", Status: "FAIL", Detail: fmt.Sprintf("잘못된 주소(%s): %v", url, err)}
	}
	resp, err := client.Do(req)
	if err != nil {
		return CheckResult{Name: "hostd", Status: "FAIL", Detail: fmt.Sprintf("응답 없음(%s): 실행 중인지 확인하세요", url)}
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return CheckResult{Name: "hostd", Status: "FAIL", Detail: fmt.Sprintf("비정상 상태 코드 %d (%s)", resp.StatusCode, url)}
	}
	return CheckResult{Name: "hostd", Status: "OK", Detail: fmt.Sprintf("정상 응답 (%s)", url)}
}

func checkAdminToken(tokenFile string) CheckResult {
	path := strings.TrimSpace(tokenFile)
	if path == "" {
		return CheckResult{Name: "admin-token", Status: "WARN", Detail: "토큰 파일 경로가 비어 있습니다"}
	}
	fi, err := os.Stat(path)
	if err != nil {
		return CheckResult{Name: "admin-token", Status: "WARN", Detail: fmt.Sprintf("파일 없음(%s): apple-gpu-hostd setup으로 생성 가능", path)}
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(data)) == "" {
		return CheckResult{Name: "admin-token", Status: "WARN", Detail: fmt.Sprintf("토큰 파일이 비어 있거나 읽을 수 없습니다(%s)", path)}
	}
	perm := fi.Mode().Perm()
	if perm != 0o600 {
		return CheckResult{Name: "admin-token", Status: "WARN", Detail: fmt.Sprintf("권한 %04o (%s): chmod 600 권장", perm, path)}
	}
	return CheckResult{Name: "admin-token", Status: "OK", Detail: fmt.Sprintf("존재 및 권한 0600 (%s)", path)}
}

func checkRPCServer(runner Runner, rpcBin string) CheckResult {
	bin := strings.TrimSpace(rpcBin)
	if bin == "" {
		bin = "rpc-server"
	}
	if fi, err := os.Stat(bin); err == nil && !fi.IsDir() {
		return CheckResult{Name: "rpc-server", Status: "OK", Detail: bin}
	}
	if resolved, err := runner.LookPath(bin); err == nil {
		return CheckResult{Name: "rpc-server", Status: "OK", Detail: resolved}
	}
	return CheckResult{Name: "rpc-server", Status: "WARN", Detail: fmt.Sprintf("찾을 수 없음(%s): ggml-rpc 모드 사용 시 필요", bin)}
}

func checkMetalService(ctx context.Context, client *http.Client, upstream string) CheckResult {
	url := strings.TrimSpace(upstream)
	if url == "" {
		return CheckResult{Name: "metal-service", Status: "WARN", Detail: "업스트림 URL이 비어 있습니다"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return CheckResult{Name: "metal-service", Status: "WARN", Detail: fmt.Sprintf("잘못된 URL(%s): %v", url, err)}
	}
	resp, err := client.Do(req)
	if err != nil {
		return CheckResult{Name: "metal-service", Status: "WARN", Detail: fmt.Sprintf("연결 불가(%s): Ollama/MLX 실행 여부 확인", url)}
	}
	_ = resp.Body.Close()
	if resp.StatusCode >= 500 {
		return CheckResult{Name: "metal-service", Status: "WARN", Detail: fmt.Sprintf("서버 오류 HTTP %d (%s)", resp.StatusCode, url)}
	}
	return CheckResult{Name: "metal-service", Status: "OK", Detail: fmt.Sprintf("연결 가능 HTTP %d (%s)", resp.StatusCode, url)}
}

func checkKubernetes(ctx context.Context, runner Runner, opts DoctorOptions) []CheckResult {
	if _, err := runner.LookPath("kubectl"); err != nil {
		return []CheckResult{
			{Name: "k8s-resourceslice", Status: "WARN", Detail: "kubectl을 찾을 수 없어 건너뜀"},
			{Name: "k8s-deviceclass", Status: "WARN", Detail: "kubectl을 찾을 수 없어 건너뜀"},
		}
	}

	base := kubectlBaseArgs(Options{Kubeconfig: opts.Kubeconfig, Context: opts.Context})

	rsArgs := append(append([]string{}, base...), "get", "resourceslices", "-o", "jsonpath={.items[*].spec.driver}")
	rsOut, rsErr := runner.Run(ctx, nil, "kubectl", rsArgs...)
	var rsRes CheckResult
	switch {
	case rsErr != nil:
		rsRes = CheckResult{Name: "k8s-resourceslice", Status: "FAIL", Detail: fmt.Sprintf("조회 실패: %v", rsErr)}
	case containsWord(rsOut, "gpu.apple.com"):
		rsRes = CheckResult{Name: "k8s-resourceslice", Status: "OK", Detail: "gpu.apple.com ResourceSlice 게시됨"}
	default:
		rsRes = CheckResult{Name: "k8s-resourceslice", Status: "FAIL", Detail: "gpu.apple.com ResourceSlice 없음"}
	}

	dcArgs := append(append([]string{}, base...), "get", "deviceclasses", "-o", "jsonpath={.items[*].metadata.name}")
	dcOut, dcErr := runner.Run(ctx, nil, "kubectl", dcArgs...)
	var dcRes CheckResult
	switch {
	case dcErr != nil:
		dcRes = CheckResult{Name: "k8s-deviceclass", Status: "FAIL", Detail: fmt.Sprintf("조회 실패: %v", dcErr)}
	case containsWord(dcOut, "gpu.apple.com"):
		var found []string
		for _, name := range []string{"gpu.apple.com", "apple-gpu-service", "apple-gpu-rpc"} {
			if containsWord(dcOut, name) {
				found = append(found, name)
			}
		}
		dcRes = CheckResult{Name: "k8s-deviceclass", Status: "OK", Detail: "발견됨: " + strings.Join(found, ", ")}
	default:
		dcRes = CheckResult{Name: "k8s-deviceclass", Status: "FAIL", Detail: "gpu.apple.com DeviceClass 없음"}
	}

	return []CheckResult{rsRes, dcRes}
}

func containsWord(s, target string) bool {
	for _, tok := range strings.Fields(s) {
		if tok == target {
			return true
		}
	}
	return false
}
