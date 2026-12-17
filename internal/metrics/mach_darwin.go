//go:build darwin && cgo

package metrics

/*
#include <mach/mach.h>
#include <mach/mach_host.h>
#include <mach/task_info.h>

// CPU ticks since boot, all CPUs together: user, system, idle, nice.
static int skiff_cpu_ticks(unsigned int out[4]) {
	host_cpu_load_info_data_t info;
	mach_msg_type_number_t count = HOST_CPU_LOAD_INFO_COUNT;
	mach_port_t host = mach_host_self();
	kern_return_t kr = host_statistics(host, HOST_CPU_LOAD_INFO, (host_info_t)&info, &count);
	mach_port_deallocate(mach_task_self(), host);
	if (kr != KERN_SUCCESS) return (int)kr;
	out[0] = info.cpu_ticks[CPU_STATE_USER];
	out[1] = info.cpu_ticks[CPU_STATE_SYSTEM];
	out[2] = info.cpu_ticks[CPU_STATE_IDLE];
	out[3] = info.cpu_ticks[CPU_STATE_NICE];
	return 0;
}

// Page counts (out[0..5]: free, speculative, wired, compressed, internal,
// purgeable) and the page size.
static int skiff_vm(unsigned long long out[6], unsigned long long *pagesize) {
	vm_statistics64_data_t vm;
	mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
	mach_port_t host = mach_host_self();
	kern_return_t kr = host_statistics64(host, HOST_VM_INFO64, (host_info64_t)&vm, &count);
	mach_port_deallocate(mach_task_self(), host);
	if (kr != KERN_SUCCESS) return (int)kr;
	out[0] = vm.free_count;
	out[1] = vm.speculative_count;
	out[2] = vm.wire_count;
	out[3] = vm.compressor_page_count;
	out[4] = vm.internal_page_count;
	out[5] = vm.purgeable_count;
	*pagesize = vm_kernel_page_size;
	return 0;
}

// This process's memory footprint (what Activity Monitor shows) and
// resident size.
static int skiff_task_mem(unsigned long long *footprint, unsigned long long *resident) {
	task_vm_info_data_t info;
	mach_msg_type_number_t count = TASK_VM_INFO_COUNT;
	kern_return_t kr = task_info(mach_task_self(), TASK_VM_INFO, (task_info_t)&info, &count);
	if (kr != KERN_SUCCESS) return (int)kr;
	*footprint = info.phys_footprint;
	*resident = info.resident_size;
	return 0;
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

// clockTicks is CLK_TCK on macOS: host CPU ticks are hundredths of a second.
const clockTicks = 100

func cpuTicks() (user, system, idle, nice uint32, err error) {
	var out [4]C.uint
	if kr := C.skiff_cpu_ticks((*C.uint)(unsafe.Pointer(&out[0]))); kr != 0 {
		return 0, 0, 0, 0, fmt.Errorf("host_statistics: kern_return %d", int(kr))
	}
	return uint32(out[0]), uint32(out[1]), uint32(out[2]), uint32(out[3]), nil
}

type vmPages struct {
	free, speculative, wired, compressed, internal, purgeable uint64
	pageSize                                                  uint64
}

func vmStats() (vmPages, error) {
	var out [6]C.ulonglong
	var ps C.ulonglong
	if kr := C.skiff_vm((*C.ulonglong)(unsafe.Pointer(&out[0])), &ps); kr != 0 {
		return vmPages{}, fmt.Errorf("host_statistics64: kern_return %d", int(kr))
	}
	return vmPages{
		free: uint64(out[0]), speculative: uint64(out[1]), wired: uint64(out[2]),
		compressed: uint64(out[3]), internal: uint64(out[4]), purgeable: uint64(out[5]),
		pageSize: uint64(ps),
	}, nil
}

func taskMemory() (footprint, resident uint64, err error) {
	var f, r C.ulonglong
	if kr := C.skiff_task_mem(&f, &r); kr != 0 {
		return 0, 0, fmt.Errorf("task_info: kern_return %d", int(kr))
	}
	return uint64(f), uint64(r), nil
}
