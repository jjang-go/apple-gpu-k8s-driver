//go:build !darwin

package metal

import "context"

type stubTelemetryProvider struct{}

// NewSystemTelemetryProvider는 비-darwin 환경에서 비활성 스텁을 반환한다.
func NewSystemTelemetryProvider() TelemetryProvider {
	return stubTelemetryProvider{}
}

func (stubTelemetryProvider) Telemetry(context.Context) Telemetry {
	return Telemetry{Available: false}
}
