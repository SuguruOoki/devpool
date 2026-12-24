//go:build darwin && cgo

// Package sysinfo は macOS の libproc・sysctl・mach API から
// プロセスとメモリの情報を読み取る。読み取り専用で、権限昇格は行わない。
package sysinfo

/*
#include <libproc.h>
#include <sys/proc_info.h>
#include <sys/sysctl.h>
#include <sys/resource.h>
#include <mach/mach.h>
#include <mach/mach_host.h>
#include <mach/mach_time.h>
#include <stdlib.h>
#include <string.h>
#include <errno.h>

static mach_port_t dp_host = MACH_PORT_NULL;

static int dp_list_pids(int *buf, int bufsize) {
	return proc_listallpids(buf, bufsize);
}

typedef struct {
	int ok;
	int ppid;
	int pgid;
	int uid;
	unsigned long long start_sec;
	unsigned long long start_usec;
	char comm[MAXCOMLEN + 1];
	char name[2 * MAXCOMLEN + 1];
} dp_bsdinfo;

static int dp_bsd(int pid, dp_bsdinfo *out) {
	struct proc_bsdinfo info;
	memset(out, 0, sizeof(*out));
	int n = proc_pidinfo(pid, PROC_PIDTBSDINFO, 0, &info, sizeof(info));
	if (n != (int)sizeof(info)) {
		return errno ? errno : ESRCH;
	}
	out->ok = 1;
	out->ppid = (int)info.pbi_ppid;
	out->pgid = (int)info.pbi_pgid;
	out->uid = (int)info.pbi_uid;
	out->start_sec = info.pbi_start_tvsec;
	out->start_usec = info.pbi_start_tvusec;
	strncpy(out->comm, info.pbi_comm, MAXCOMLEN);
	strncpy(out->name, info.pbi_name, 2 * MAXCOMLEN);
	return 0;
}

typedef struct {
	unsigned long long footprint;
	unsigned long long resident;
	unsigned long long user_time;
	unsigned long long system_time;
} dp_rusage;

static int dp_rusage_get(int pid, dp_rusage *out) {
	struct rusage_info_v4 ri;
	memset(out, 0, sizeof(*out));
	if (proc_pid_rusage(pid, RUSAGE_INFO_V4, (rusage_info_t *)&ri) != 0) {
		return errno ? errno : EPERM;
	}
	out->footprint = ri.ri_phys_footprint;
	out->resident = ri.ri_resident_size;
	out->user_time = ri.ri_user_time;
	out->system_time = ri.ri_system_time;
	return 0;
}

static int dp_path(int pid, char *buf, int size) {
	int n = proc_pidpath(pid, buf, (uint32_t)size);
	if (n <= 0) return errno ? errno : ESRCH;
	if (n >= size) return ENAMETOOLONG;
	buf[n] = 0; // This buffer may contain a longer path from a previous PID.
	return 0;
}

static int dp_cwd(int pid, char *buf, int size) {
	struct proc_vnodepathinfo vpi;
	int n = proc_pidinfo(pid, PROC_PIDVNODEPATHINFO, 0, &vpi, sizeof(vpi));
	if (n != (int)sizeof(vpi)) {
		return errno ? errno : EPERM;
	}
	strncpy(buf, vpi.pvi_cdir.vip_path, size - 1);
	buf[size - 1] = 0;
	return 0;
}

static int dp_argmax(void) {
	int mib[2] = {CTL_KERN, KERN_ARGMAX};
	int argmax = 0;
	size_t size = sizeof(argmax);
	if (sysctl(mib, 2, &argmax, &size, NULL, 0) != 0) {
		return 0;
	}
	return argmax;
}

static int dp_procargs(int pid, char *buf, size_t *size) {
	int mib[3] = {CTL_KERN, KERN_PROCARGS2, pid};
	if (sysctl(mib, 3, buf, size, NULL, 0) != 0) {
		return errno ? errno : EPERM;
	}
	return 0;
}

typedef struct {
	unsigned long long page_size;
	unsigned long long free_count;
	unsigned long long active_count;
	unsigned long long inactive_count;
	unsigned long long wire_count;
	unsigned long long speculative_count;
	unsigned long long purgeable_count;
	unsigned long long compressor_page_count;
	unsigned long long external_page_count;
	unsigned long long internal_page_count;
	unsigned long long swapins;
	unsigned long long swapouts;
	unsigned long long pageouts;
} dp_vm;

static int dp_vmstat(dp_vm *out) {
	if (dp_host == MACH_PORT_NULL) {
		dp_host = mach_host_self();
	}
	vm_size_t ps = 0;
	if (host_page_size(dp_host, &ps) != KERN_SUCCESS) {
		return 1;
	}
	vm_statistics64_data_t vs;
	mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
	if (host_statistics64(dp_host, HOST_VM_INFO64, (host_info64_t)&vs, &count) != KERN_SUCCESS) {
		return 2;
	}
	out->page_size = ps;
	out->free_count = vs.free_count;
	out->active_count = vs.active_count;
	out->inactive_count = vs.inactive_count;
	out->wire_count = vs.wire_count;
	out->speculative_count = vs.speculative_count;
	out->purgeable_count = vs.purgeable_count;
	out->compressor_page_count = vs.compressor_page_count;
	out->external_page_count = vs.external_page_count;
	out->internal_page_count = vs.internal_page_count;
	out->swapins = vs.swapins;
	out->swapouts = vs.swapouts;
	out->pageouts = vs.pageouts;
	return 0;
}

static int dp_swap(unsigned long long *total, unsigned long long *used) {
	struct xsw_usage x;
	size_t len = sizeof(x);
	if (sysctlbyname("vm.swapusage", &x, &len, NULL, 0) != 0) {
		return errno;
	}
	*total = x.xsu_total;
	*used = x.xsu_used;
	return 0;
}

static int dp_pressure(int *level) {
	size_t len = sizeof(*level);
	if (sysctlbyname("kern.memorystatus_vm_pressure_level", level, &len, NULL, 0) != 0) {
		return errno;
	}
	return 0;
}

static unsigned long long dp_memsize(void) {
	unsigned long long v = 0;
	size_t len = sizeof(v);
	if (sysctlbyname("hw.memsize", &v, &len, NULL, 0) != 0) {
		return 0;
	}
	return v;
}

static void dp_timebase(unsigned int *numer, unsigned int *denom) {
	mach_timebase_info_data_t tb;
	mach_timebase_info(&tb);
	*numer = tb.numer;
	*denom = tb.denom;
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

const mb = 1024 * 1024

var (
	tbOnce  sync.Once
	tbNumer uint64 = 1
	tbDenom uint64 = 1
)

func machToNanos(v uint64) uint64 {
	tbOnce.Do(func() {
		var n, d C.uint
		C.dp_timebase(&n, &d)
		if n > 0 && d > 0 {
			tbNumer, tbDenom = uint64(n), uint64(d)
		}
	})
	return v * tbNumer / tbDenom
}

// ListPIDs は全プロセスの PID を返す。
func ListPIDs() ([]int, error) {
	n := C.dp_list_pids(nil, 0)
	if n <= 0 {
		return nil, errors.New("proc_listallpids failed")
	}
	capacity := int(n) + 64
	buf := make([]C.int, capacity)
	got := C.dp_list_pids(&buf[0], C.int(capacity*int(unsafe.Sizeof(C.int(0)))))
	if got <= 0 {
		return nil, errors.New("proc_listallpids failed")
	}
	out := make([]int, 0, int(got))
	for i := 0; i < int(got) && i < capacity; i++ {
		if buf[i] > 0 {
			out = append(out, int(buf[i]))
		}
	}
	return out, nil
}

// Basic はプロセスの PPID・PGID・UID・開始時刻・名前。
type Basic struct {
	PID       int
	PPID      int
	PGID      int
	UID       int
	StartTime time.Time
	Name      string
}

// GetBasic は PROC_PIDTBSDINFO を読む。プロセスが存在しない場合は ErrNoProcess。
func GetBasic(pid int) (Basic, error) {
	var info C.dp_bsdinfo
	if rc := C.dp_bsd(C.int(pid), &info); rc != 0 || info.ok == 0 {
		if syscall.Errno(rc) == syscall.ESRCH || rc == 0 {
			return Basic{}, ErrNoProcess
		}
		return Basic{}, fmt.Errorf("proc_pidinfo(%d): %w", pid, syscall.Errno(rc))
	}
	name := C.GoString(&info.name[0])
	if name == "" {
		name = C.GoString(&info.comm[0])
	}
	return Basic{
		PID:       pid,
		PPID:      int(info.ppid),
		PGID:      int(info.pgid),
		UID:       int(info.uid),
		StartTime: time.Unix(int64(info.start_sec), int64(info.start_usec)*1000),
		Name:      name,
	}, nil
}

// ErrNoProcess はプロセスが存在しない。
var ErrNoProcess = errors.New("no such process")

// Usage はメモリと CPU 時間。
type Usage struct {
	FootprintBytes uint64
	ResidentBytes  uint64
	CPUTime        time.Duration
}

// GetUsage は proc_pid_rusage を読む。他ユーザーのプロセスでは EPERM になる。
func GetUsage(pid int) (Usage, error) {
	var ru C.dp_rusage
	if rc := C.dp_rusage_get(C.int(pid), &ru); rc != 0 {
		return Usage{}, fmt.Errorf("proc_pid_rusage(%d): %w", pid, syscall.Errno(rc))
	}
	cpu := machToNanos(uint64(ru.user_time)) + machToNanos(uint64(ru.system_time))
	return Usage{
		FootprintBytes: uint64(ru.footprint),
		ResidentBytes:  uint64(ru.resident),
		CPUTime:        time.Duration(cpu),
	}, nil
}

// 一覧の取得中は 1 枚のバッファを使い回し、結果だけを文字列にコピーする。
type pathBuffer [4096]byte

// GetPath は実行ファイルのパス。
func GetPath(pid int) (string, error) {
	return new(pathBuffer).path(pid)
}

func (buf *pathBuffer) path(pid int) (string, error) {
	if rc := C.dp_path(C.int(pid), (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))); rc != 0 {
		return "", syscall.Errno(rc)
	}
	return buf.value()
}

// GetCwd は作業ディレクトリ（同一ユーザーのプロセスのみ）。
func GetCwd(pid int) (string, error) {
	return new(pathBuffer).cwd(pid)
}

func (buf *pathBuffer) cwd(pid int) (string, error) {
	if rc := C.dp_cwd(C.int(pid), (*C.char)(unsafe.Pointer(&buf[0])), C.int(len(buf))); rc != 0 {
		return "", syscall.Errno(rc)
	}
	return buf.value()
}

func (buf *pathBuffer) value() (string, error) {
	n := bytes.IndexByte(buf[:], 0)
	if n < 0 {
		return "", syscall.ENAMETOOLONG
	}
	return string(buf[:n]), nil
}

var argsPool = sync.Pool{New: func() any { b := make([]byte, 0); return &b }}

// GetArgsEnv は KERN_PROCARGS2 から引数と環境変数を読む（同一ユーザーのみ）。
// 注意: Apple の platform binary や hardened runtime のアプリ（Chrome など）は
// 環境変数が返らない（空になる）。所有権の判定は環境変数だけに頼らないこと。
// 返り値の環境変数には秘密情報が含まれうるため、ログに出してはならない。
func GetArgsEnv(pid int) (args []string, env []string, err error) {
	argmax := int(C.dp_argmax())
	if argmax <= 0 {
		argmax = 1 << 20
	}
	bp := argsPool.Get().(*[]byte)
	defer argsPool.Put(bp)
	if cap(*bp) < argmax {
		*bp = make([]byte, argmax)
	}
	buf := (*bp)[:argmax]
	size := C.size_t(argmax)
	if rc := C.dp_procargs(C.int(pid), (*C.char)(unsafe.Pointer(&buf[0])), &size); rc != 0 {
		return nil, nil, syscall.Errno(rc)
	}
	buf = buf[:int(size)]
	if len(buf) < 4 {
		return nil, nil, errors.New("short procargs")
	}
	argc := int(binary.LittleEndian.Uint32(buf[:4]))
	rest := buf[4:]
	// 実行パス
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return nil, nil, errors.New("malformed procargs")
	}
	rest = rest[i:]
	// パディングの NUL を読み飛ばす
	for len(rest) > 0 && rest[0] == 0 {
		rest = rest[1:]
	}
	for len(args) < argc && len(rest) > 0 {
		j := bytes.IndexByte(rest, 0)
		if j < 0 {
			args = append(args, string(rest))
			rest = nil
			break
		}
		args = append(args, string(rest[:j]))
		rest = rest[j+1:]
	}
	for len(rest) > 0 {
		j := bytes.IndexByte(rest, 0)
		if j <= 0 {
			break
		}
		env = append(env, string(rest[:j]))
		rest = rest[j+1:]
	}
	return args, env, nil
}

// VM は host_statistics64 の値（バイト）。
type VM struct {
	PageSize    uint64
	Free        uint64
	Active      uint64
	Inactive    uint64
	Wired       uint64
	Speculative uint64
	Purgeable   uint64
	Compressor  uint64 // compressor が占有している物理ページ
	External    uint64 // file-backed
	Internal    uint64 // anonymous
	SwapIns     uint64 // 累積回数（ページ）
	SwapOuts    uint64
	PageOuts    uint64
}

// GetVM は仮想メモリ統計を返す。
func GetVM() (VM, error) {
	var v C.dp_vm
	if rc := C.dp_vmstat(&v); rc != 0 {
		return VM{}, fmt.Errorf("host_statistics64 failed: %d", int(rc))
	}
	ps := uint64(v.page_size)
	return VM{
		PageSize:    ps,
		Free:        uint64(v.free_count) * ps,
		Active:      uint64(v.active_count) * ps,
		Inactive:    uint64(v.inactive_count) * ps,
		Wired:       uint64(v.wire_count) * ps,
		Speculative: uint64(v.speculative_count) * ps,
		Purgeable:   uint64(v.purgeable_count) * ps,
		Compressor:  uint64(v.compressor_page_count) * ps,
		External:    uint64(v.external_page_count) * ps,
		Internal:    uint64(v.internal_page_count) * ps,
		SwapIns:     uint64(v.swapins),
		SwapOuts:    uint64(v.swapouts),
		PageOuts:    uint64(v.pageouts),
	}, nil
}

// Swap はスワップの合計と使用量（バイト）。
func Swap() (total, used uint64, err error) {
	var t, u C.ulonglong
	if rc := C.dp_swap(&t, &u); rc != 0 {
		return 0, 0, syscall.Errno(rc)
	}
	return uint64(t), uint64(u), nil
}

// KernelPressureLevel は kern.memorystatus_vm_pressure_level（1=normal, 2=warn, 4=critical）。
func KernelPressureLevel() (int, error) {
	var lv C.int
	if rc := C.dp_pressure(&lv); rc != 0 {
		return 0, syscall.Errno(rc)
	}
	return int(lv), nil
}

// PhysicalMemory は物理メモリ（バイト）。
func nativePhysicalMemory() uint64 { return uint64(C.dp_memsize()) }

// Available は cgo 実装が使えるか。
const Available = true
