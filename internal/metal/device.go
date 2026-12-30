package metal

import "errors"

const bytesPerMiB = 1024 * 1024

var (
	// ErrNoMetalDevice는 사용 가능한 기본 Metal 디바이스를 찾지 못했을 때 반환한다.
	ErrNoMetalDevice = errors.New("사용 가능한 Metal 디바이스가 없습니다")
	// ErrMetalUnsupported는 비-darwin 또는 cgo 비활성 환경에서 반환한다.
	ErrMetalUnsupported = errors.New("현재 빌드 환경에서는 Metal 조회를 지원하지 않습니다")
)

// Info는 macOS Metal 디바이스의 하드웨어 속성 및 메모리 상태다.
type Info struct {
	Name                          string
	RegistryID                    uint64
	HasUnifiedMemory              bool
	RecommendedMaxWorkingSetBytes uint64
	CurrentAllocatedBytes         uint64
}

// RecommendedMaxWorkingSetMiB는 권장 최대 작업 메모리를 MiB 단위로 반환한다.
func (i Info) RecommendedMaxWorkingSetMiB() uint64 {
	return i.RecommendedMaxWorkingSetBytes / bytesPerMiB
}

// CurrentAllocatedMiB는 현재 할당된 Metal 메모리를 MiB 단위로 반환한다.
func (i Info) CurrentAllocatedMiB() uint64 {
	return i.CurrentAllocatedBytes / bytesPerMiB
}

// Provider는 Metal 디바이스 정보를 조회하는 인터페이스다.
type Provider interface {
	DeviceInfo() (Info, error)
}

// FakeProvider는 단위 테스트용 고정 Metal 정보 제공자다.
type FakeProvider struct {
	Info Info
	Err  error
}

// DeviceInfo는 설정된 가짜 정보 또는 오류를 반환한다.
func (f FakeProvider) DeviceInfo() (Info, error) {
	if f.Err != nil {
		return Info{}, f.Err
	}
	return f.Info, nil
}
