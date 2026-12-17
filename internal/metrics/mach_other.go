//go:build !darwin || !cgo

package metrics

import "errors"

// Elsewhere (tests on Linux, a build without cgo) the Mach statistics
// aren't there: CPU and memory are left out and the rest still works.
var errNoMach = errors.New("Mach host statistics need darwin and cgo")

const clockTicks = 100

type vmPages struct {
	free, speculative, wired, compressed, internal, purgeable uint64
	pageSize                                                  uint64
}

func cpuTicks() (user, system, idle, nice uint32, err error) { return 0, 0, 0, 0, errNoMach }
func vmStats() (vmPages, error)                              { return vmPages{}, errNoMach }
func taskMemory() (footprint, resident uint64, err error)    { return 0, 0, errNoMach }
