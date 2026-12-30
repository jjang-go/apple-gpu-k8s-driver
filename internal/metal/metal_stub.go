//go:build !darwin || !cgo

package metal

type stubProvider struct{}

// NewSystemProvider는 Metal을 사용할 수 없는 환경에서 오류를 반환하는 스텁을 돌려준다.
func NewSystemProvider() Provider {
	return stubProvider{}
}

func (stubProvider) DeviceInfo() (Info, error) {
	return Info{}, ErrMetalUnsupported
}
