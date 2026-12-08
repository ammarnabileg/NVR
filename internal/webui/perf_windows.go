//go:build windows

package webui

import (
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/ammarnabileg/nvr/internal/media"
)

// Performance monitor: measured values only. GPU utilisation is not exposed
// by any API this app uses, so it is reported as unavailable rather than
// invented; hardware decoding per stream comes from libmpv itself.

var (
	modKernel32        = syscall.NewLazyDLL("kernel32.dll")
	procGetProcTimes   = modKernel32.NewProc("GetProcessTimes")
	procGetCurProc     = modKernel32.NewProc("GetCurrentProcess")
	procGlobalMemEx    = modKernel32.NewProc("GlobalMemoryStatusEx")
	procGetSystemTimes = modKernel32.NewProc("GetSystemTimes")
	modPsapi           = syscall.NewLazyDLL("psapi.dll")
	procGetProcMem     = modPsapi.NewProc("GetProcessMemoryInfo")
)

type cpuSampler struct {
	mu                          sync.Mutex
	lastAt                      time.Time
	lastProc                    uint64
	lastIdle, lastKern, lastUsr uint64
	proc, system                float64
}

var cpuS cpuSampler

func ft(lo, hi uint32) uint64 { return uint64(hi)<<32 | uint64(lo) }

type filetime struct{ Lo, Hi uint32 }

// sample returns process and whole-system CPU % since the previous call.
func (c *cpuSampler) sample() (proc, system float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	h, _, _ := procGetCurProc.Call()
	var cr, ex, k, u filetime
	procGetProcTimes.Call(h, uintptr(unsafe.Pointer(&cr)), uintptr(unsafe.Pointer(&ex)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
	pt := ft(k.Lo, k.Hi) + ft(u.Lo, u.Hi)
	var si, sk, su filetime
	procGetSystemTimes.Call(uintptr(unsafe.Pointer(&si)), uintptr(unsafe.Pointer(&sk)), uintptr(unsafe.Pointer(&su)))
	idle, kern, usr := ft(si.Lo, si.Hi), ft(sk.Lo, sk.Hi), ft(su.Lo, su.Hi)
	now := time.Now()
	if !c.lastAt.IsZero() {
		wall := float64(now.Sub(c.lastAt).Nanoseconds() / 100) // 100ns units
		if wall > 0 {
			c.proc = float64(pt-c.lastProc) / (wall * float64(runtime.NumCPU())) * 100
		}
		tot := float64((kern - c.lastKern) + (usr - c.lastUsr)) // kernel time includes idle
		if tot > 0 {
			c.system = (1 - float64(idle-c.lastIdle)/tot) * 100
		}
	}
	c.lastAt, c.lastProc, c.lastIdle, c.lastKern, c.lastUsr = now, pt, idle, kern, usr
	return c.proc, c.system
}

type memStatusEx struct {
	Length, MemoryLoad                                 uint32
	TotalPhys, AvailPhys, TotalPageFile, AvailPageFile uint64
	TotalVirtual, AvailVirtual, AvailExtendedVirtual   uint64
}

type procMemCounters struct {
	CB                                                 uint32
	PageFaultCount                                     uint32
	PeakWorkingSetSize, WorkingSetSize                 uintptr
	QuotaPeakPagedPoolUsage, QuotaPagedPoolUsage       uintptr
	QuotaPeakNonPagedPoolUsage, QuotaNonPagedPoolUsage uintptr
	PagefileUsage, PeakPagefileUsage                   uintptr
}

func (a *App) perf() map[string]any {
	proc, sys := cpuS.sample()
	var ms memStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	procGlobalMemEx.Call(uintptr(unsafe.Pointer(&ms)))
	var pm procMemCounters
	pm.CB = uint32(unsafe.Sizeof(pm))
	h, _, _ := procGetCurProc.Call()
	procGetProcMem.Call(h, uintptr(unsafe.Pointer(&pm)), uintptr(pm.CB))

	type stream struct {
		Key, Label, Codec, Hwdec, Quality string
		W, H                              int
		FPS, Kbps, Buffer                 float64
		DecDrops, VODrops, Stalls         int
	}
	var streams []stream
	hw, kbps := 0, 0.0
	for k, p := range a.video.players() {
		st := p.Stats()
		if st.Codec == "" && !st.PositionOK {
			continue
		}
		q := "sub"
		if strings.HasPrefix(k, "pb:") {
			q = "playback"
		} else if st.Width >= 1600 {
			q = "main"
		}
		streams = append(streams, stream{k, a.streamLabel(k), st.Codec, st.Hwdec, q, st.Width, st.Height, st.FPS, st.BitrateKbps, st.CacheSecs, st.DecoderDrops, st.VODrops, st.Stalls})
		if st.Hwdec != "" && st.Hwdec != "no" {
			hw++
		}
		kbps += st.BitrateKbps
	}
	sort.Slice(streams, func(i, j int) bool { return streams[i].Key < streams[j].Key })
	return map[string]any{
		"cpuProcess": proc, "cpuSystem": sys, "cpus": runtime.NumCPU(),
		"memLoad": ms.MemoryLoad, "memTotalMB": ms.TotalPhys >> 20, "memAvailMB": ms.AvailPhys >> 20,
		"procMemMB": uint64(pm.WorkingSetSize) >> 20,
		"streams":   streams, "hwStreams": hw, "inKbps": kbps, "hwdecPolicy": media.EffectiveHWDec(),
		"gpu": nil, // not measured (no portable API); never invented
	}
}

// streamLabel names a video key for display.
func (a *App) streamLabel(key string) string {
	var i int
	if n, _ := sscan(key, "live:%d", &i); n == 1 {
		a.live.mu.Lock()
		defer a.live.mu.Unlock()
		if t := a.live.tiles[i]; t != nil {
			return t.Label
		}
	}
	if n, _ := sscan(key, "pb:%d", &i); n == 1 {
		a.mu.Lock()
		defer a.mu.Unlock()
		if i < len(a.pbCams) {
			return a.pbCams[i].Label()
		}
	}
	return key
}

func sscan(s, f string, a ...any) (int, error) { return fmt.Sscanf(s, f, a...) }
