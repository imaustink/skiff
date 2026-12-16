//go:build !darwin

package metrics

import (
	"errors"
	"runtime"
	"time"
)

var errNotMac = errors.New("not a Mac")

func memTotal() (uint64, error)       { return 0, errNotMac }
func numCPU() (int, error)            { return runtime.NumCPU(), nil }
func bootTime() (time.Time, error)    { return time.Time{}, errNotMac }
func loadAvg() ([3]float64, error)    { return [3]float64{}, errNotMac }
func dataVolume() string              { return "/" }
func fsStats(path string) (FS, error) { return FS{}, errNotMac }
