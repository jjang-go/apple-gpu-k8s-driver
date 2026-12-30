package dra

import (
	"fmt"
	"slices"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/dynamic-resource-allocation/resourceslice"
	"k8s.io/utils/ptr"

	"github.com/apple-gpu-k8s-driver/apple-gpu-k8s-driver/internal/api"
)

const (
	// DefaultDeviceName은 노드별 ResourceSlice에 게시되는 Apple Silicon GPU 이름이다.
	DefaultDeviceName = "apple-gpu-0"
	// MinMemoryMiB는 단일 Claim의 최소 메모리 요청 단위(MiB)다.
	MinMemoryMiB uint64 = 256
	// StepMemoryMiB는 메모리 요청 정렬 단위(MiB)다.
	StepMemoryMiB uint64 = 256
	// DefaultRequestMiB는 요청 메모리가 생략되었을 때 기본 할당 크기(MiB)다.
	DefaultRequestMiB uint64 = 4096
)

// BuildDriverResources는 hostd 디바이스 정보로부터 노드 ResourceSlice 구성을 만든다.
func BuildDriverResources(nodeName string, dev api.DeviceInfo) resourceslice.DriverResources {
	totalMiB := dev.RecommendedMaxWorkingSetMiB
	if budget := dev.AvailableLeaseMiB + dev.AllocatedLeaseMiB; budget > 0 {
		totalMiB = budget
	}
	if totalMiB >= StepMemoryMiB {
		totalMiB = (totalMiB / StepMemoryMiB) * StepMemoryMiB
	}

	defaultReqMiB := DefaultRequestMiB
	if totalMiB < defaultReqMiB {
		defaultReqMiB = totalMiB
	}

	minMiB := MinMemoryMiB
	if totalMiB < minMiB {
		minMiB = totalMiB
	}

	model := dev.Name
	if len(model) > 64 {
		model = model[:64]
	}

	device := resourceapi.Device{
		Name:                     DefaultDeviceName,
		AllowMultipleAllocations: ptr.To(true),
		Attributes: map[resourceapi.QualifiedName]resourceapi.DeviceAttribute{
			"model":         {StringValue: ptr.To(model)},
			"unifiedMemory": {BoolValue: ptr.To(dev.HasUnifiedMemory)},
			"registryID":    {IntValue: ptr.To(int64(dev.RegistryID))},
			"mode":          {StringValue: ptr.To(string(api.ModeGGMLRPC))},
			"metalService":  {BoolValue: ptr.To(slices.Contains(dev.SupportedModes, api.ModeMetalService))},
		},
		Capacity: map[resourceapi.QualifiedName]resourceapi.DeviceCapacity{
			"memory": {
				Value: resource.MustParse(fmt.Sprintf("%dMi", totalMiB)),
				RequestPolicy: &resourceapi.CapacityRequestPolicy{
					Default: ptr.To(resource.MustParse(fmt.Sprintf("%dMi", defaultReqMiB))),
					ValidRange: &resourceapi.CapacityRequestPolicyRange{
						Min:  ptr.To(resource.MustParse(fmt.Sprintf("%dMi", minMiB))),
						Max:  ptr.To(resource.MustParse(fmt.Sprintf("%dMi", totalMiB))),
						Step: ptr.To(resource.MustParse(fmt.Sprintf("%dMi", StepMemoryMiB))),
					},
				},
			},
		},
	}

	return resourceslice.DriverResources{
		Pools: map[string]resourceslice.Pool{
			nodeName: {
				Slices: []resourceslice.Slice{
					{Devices: []resourceapi.Device{device}},
				},
			},
		},
	}
}
