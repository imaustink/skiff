//go:build darwin

package metrics

import (
	"encoding/binary"
	"errors"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

func memTotal() (uint64, error) { return unix.SysctlUint64("hw.memsize") }

func numCPU() (int, error) {
	n, err := unix.SysctlUint32("hw.ncpu")
	return int(n), err
}

func bootTime() (time.Time, error) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return time.Time{}, err
	}
	return time.Unix(tv.Unix()), nil
}

// loadAvg reads vm.loadavg: struct loadavg { fixpt_t ldavg[3]; long fscale; }.
func loadAvg() ([3]float64, error) {
	b, err := unix.SysctlRaw("vm.loadavg")
	if err != nil {
		return [3]float64{}, err
	}
	if len(b) < 24 {
		return [3]float64{}, errors.New("vm.loadavg: short")
	}
	scale := float64(binary.LittleEndian.Uint64(b[16:24]))
	if scale == 0 {
		return [3]float64{}, errors.New("vm.loadavg: no scale")
	}
	var l [3]float64
	for i := range l {
		l[i] = float64(binary.LittleEndian.Uint32(b[i*4:])) / scale
	}
	return l, nil
}

// dataVolume is where users' files live on APFS; "/" is the sealed system
// volume, whose numbers say little.
func dataVolume() string {
	if _, err := os.Stat("/System/Volumes/Data"); err == nil {
		return "/System/Volumes/Data"
	}
	return "/"
}

func fsStats(path string) (FS, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return FS{}, err
	}
	bs := uint64(st.Bsize)
	return FS{
		Mountpoint: path, Device: unix.ByteSliceToString(st.Mntfromname[:]),
		Type:     unix.ByteSliceToString(st.Fstypename[:]),
		Capacity: st.Blocks * bs, Available: st.Bavail * bs, Free: st.Bfree * bs,
		Inodes: st.Files, InodesFree: st.Ffree,
	}, nil
}
