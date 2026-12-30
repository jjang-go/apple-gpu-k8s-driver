//go:build darwin && cgo

package metal

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Metal -framework Foundation

#import <Foundation/Foundation.h>
#import <Metal/Metal.h>
#include <stdint.h>
#include <string.h>

typedef struct {
	char name[256];
	uint64_t registry_id;
	int has_unified_memory;
	uint64_t recommended_max_working_set_size;
	uint64_t current_allocated_size;
} apple_metal_device_info;

static int query_default_metal_device(apple_metal_device_info *out) {
	if (out == NULL) {
		return -1;
	}
	memset(out, 0, sizeof(*out));
	@autoreleasepool {
		id<MTLDevice> dev = MTLCreateSystemDefaultDevice();
		if (dev == nil) {
			return -1;
		}
		NSString *name = [dev name];
		if (name != nil) {
			const char *utf8 = [name UTF8String];
			if (utf8 != NULL) {
				strncpy(out->name, utf8, sizeof(out->name) - 1);
				out->name[sizeof(out->name) - 1] = '\0';
			}
		}
		out->registry_id = [dev registryID];
		out->has_unified_memory = [dev hasUnifiedMemory] ? 1 : 0;
		out->recommended_max_working_set_size = [dev recommendedMaxWorkingSetSize];
		out->current_allocated_size = [dev currentAllocatedSize];
	}
	return 0;
}
*/
import "C"

type systemProvider struct{}

// NewSystemProvider는 macOS Metal.framework를 호출하는 기본 Provider를 반환한다.
func NewSystemProvider() Provider {
	return systemProvider{}
}

func (systemProvider) DeviceInfo() (Info, error) {
	var raw C.apple_metal_device_info
	if C.query_default_metal_device(&raw) != 0 {
		return Info{}, ErrNoMetalDevice
	}
	return Info{
		Name:                          C.GoString(&raw.name[0]),
		RegistryID:                    uint64(raw.registry_id),
		HasUnifiedMemory:              raw.has_unified_memory != 0,
		RecommendedMaxWorkingSetBytes: uint64(raw.recommended_max_working_set_size),
		CurrentAllocatedBytes:         uint64(raw.current_allocated_size),
	}, nil
}
