package dra

import (
	"errors"
	"fmt"
	"os"

	cdiapi "tags.cncf.io/container-device-interface/pkg/cdi"
	cdiparser "tags.cncf.io/container-device-interface/pkg/parser"
	cdispec "tags.cncf.io/container-device-interface/specs-go"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
)

const (
	// DefaultDriverName은 기본 DRA 드라이버 이름이다.
	DefaultDriverName = "gpu.apple.com"
	// CDIClass는 CDI 스펙 클래스다.
	CDIClass = "gpu"
)

// CDIWriter는 Claim별 임시 CDI 스펙 파일을 생성·삭제한다.
type CDIWriter struct {
	cache      *cdiapi.Cache
	driverName string
}

// NewCDIWriter는 CDI 디렉터리를 보장하고 CDIWriter를 생성한다.
func NewCDIWriter(root, driverName string) (*CDIWriter, error) {
	if driverName == "" {
		driverName = DefaultDriverName
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, fmt.Errorf("CDI 디렉터리 생성 실패(%s): %w", root, err)
	}
	cache, err := cdiapi.NewCache(cdiapi.WithSpecDirs(root))
	if err != nil {
		return nil, fmt.Errorf("CDI 캐시 초기화 실패: %w", err)
	}
	return &CDIWriter{
		cache:      cache,
		driverName: driverName,
	}, nil
}

// WriteClaimSpec은 Claim의 리스 정보를 환경변수로 주입하는 CDI 스펙을 기록하고 정규 장치 ID를 반환한다.
func (w *CDIWriter) WriteClaimSpec(claimUID string, lease api.Lease) (string, error) {
	specName := cdiapi.GenerateTransientSpecName(w.vendor(), CDIClass, claimUID)

	env := []string{
		fmt.Sprintf("APPLE_GPU_LEASE_ID=%s", lease.LeaseID),
		fmt.Sprintf("APPLE_GPU_CLAIM_UID=%s", claimUID),
		fmt.Sprintf("APPLE_GPU_MODE=%s", lease.Mode),
		fmt.Sprintf("APPLE_GPU_ENDPOINT=%s", lease.Endpoint),
		fmt.Sprintf("APPLE_GPU_TOKEN=%s", lease.Token),
		fmt.Sprintf("APPLE_GPU_MEMORY_MIB=%d", lease.MemoryMiB),
	}
	if lease.Mode == api.ModeGGMLRPC {
		env = append(env, fmt.Sprintf("GGML_RPC_SERVERS=%s", lease.Endpoint))
	}
	if lease.Mode == api.ModeMetalService {
		env = append(env,
			fmt.Sprintf("OPENAI_BASE_URL=%s/v1", lease.Endpoint),
			fmt.Sprintf("OPENAI_API_KEY=%s", lease.Token),
			fmt.Sprintf("OLLAMA_HOST=%s", lease.Endpoint),
		)
	}

	spec := &cdispec.Spec{
		Kind: w.kind(),
		Devices: []cdispec.Device{
			{
				Name: claimUID,
				ContainerEdits: cdispec.ContainerEdits{
					Env: env,
				},
			},
		},
	}

	minVersion, err := cdispec.MinimumRequiredVersion(spec)
	if err != nil {
		return "", fmt.Errorf("CDI 최소 버전 계산 실패: %w", err)
	}
	spec.Version = minVersion

	if err := w.cache.WriteSpec(spec, specName); err != nil {
		return "", fmt.Errorf("CDI 스펙 기록 실패(%s): %w", specName, err)
	}
	return cdiparser.QualifiedName(w.vendor(), CDIClass, claimUID), nil
}

// DeleteClaimSpec은 Claim의 임시 CDI 스펙 파일을 삭제한다. 파일이 없어도 오류를 반환하지 않는다.
func (w *CDIWriter) DeleteClaimSpec(claimUID string) error {
	specName := cdiapi.GenerateTransientSpecName(w.vendor(), CDIClass, claimUID)
	if err := w.cache.RemoveSpec(specName); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("CDI 스펙 삭제 실패(%s): %w", specName, err)
	}
	return nil
}

func (w *CDIWriter) vendor() string {
	return "k8s." + w.driverName
}

func (w *CDIWriter) kind() string {
	return w.vendor() + "/" + CDIClass
}
