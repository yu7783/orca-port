package backend

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	iphlpapi = syscall.NewLazyDLL("iphlpapi.dll")

	procCreateJobObject         = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject = kernel32.NewProc("SetInformationJobObject")
	procTerminateJobObject      = kernel32.NewProc("TerminateJobObject")
	procInitAttrList            = kernel32.NewProc("InitializeProcThreadAttributeList")
	procUpdateAttr              = kernel32.NewProc("UpdateProcThreadAttribute")
	procDeleteAttrList          = kernel32.NewProc("DeleteProcThreadAttributeList")
	procCreateProcess           = kernel32.NewProc("CreateProcessW")
	procGetExtendedTCPTable     = iphlpapi.NewProc("GetExtendedTcpTable")
)

const (
	jobExtendedLimitInformation = 9
	jobKillOnClose              = 0x2000
	attrHandleList              = 0x00020002
	attrJobList                 = 0x0002000D
	extendedStartupInfo         = 0x00080000
	createNoWindow              = 0x08000000
)

type jobLimits struct {
	PerProcessUserTime, PerJobUserTime int64
	LimitFlags                         uint32
	MinWorkingSet, MaxWorkingSet       uintptr
	ActiveProcessLimit                 uint32
	Affinity                           uintptr
	PriorityClass, SchedulingClass     uint32
	IO                                 [6]uint64
	ProcessMemory, JobMemory           uintptr
	PeakProcessMemory, PeakJobMemory   uintptr
}

type startupInfoEx struct {
	syscall.StartupInfo
	attrs *byte
}

type winProc struct {
	job, process syscall.Handle
	pid          int
}

func newJob() (syscall.Handle, error) {
	h, _, err := procCreateJobObject.Call(0, 0)
	if h == 0 {
		return 0, err
	}
	info := jobLimits{LimitFlags: jobKillOnClose}
	r, _, err := procSetInformationJobObject.Call(h, jobExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info))
	if r == 0 {
		syscall.CloseHandle(syscall.Handle(h))
		return 0, err
	}
	return syscall.Handle(h), nil
}

// startProcess は out を標準出力と標準エラーにして起動する。
//
// 起動してから Job に入れると、その間に本体が落ちた子が残る。そのため exec を使わず、
// PROC_THREAD_ATTRIBUTE_JOB_LIST で作成と同時に Job へ入れる。
func startProcess(path string, args, env []string, out *os.File) (process, error) {
	job, err := newJob()
	if err != nil {
		return nil, fmt.Errorf("Job Object を作れません: %w", err)
	}
	p, err := createInJob(job, path, args, env, out)
	if err != nil {
		syscall.CloseHandle(job)
		return nil, err
	}
	return p, nil
}

func createInJob(job syscall.Handle, path string, args, env []string, out *os.File) (*winProc, error) {
	nul, err := os.Open(os.DevNull)
	if err != nil {
		return nil, err
	}
	defer nul.Close()

	// 継承可能なハンドルが他の起動に紛れないようにする。
	syscall.ForkLock.Lock()
	defer syscall.ForkLock.Unlock()

	self, _ := syscall.GetCurrentProcess()
	var inherit [2]syscall.Handle
	for i, f := range []*os.File{nul, out} {
		if err := syscall.DuplicateHandle(self, syscall.Handle(f.Fd()), self, &inherit[i], 0, true,
			syscall.DUPLICATE_SAME_ACCESS); err != nil {
			return nil, err
		}
		defer syscall.CloseHandle(inherit[i])
	}

	var size uintptr
	procInitAttrList.Call(0, 2, 0, uintptr(unsafe.Pointer(&size)))
	if size == 0 {
		return nil, errors.New("起動の属性を用意できません")
	}
	attrs := make([]byte, size)
	if r, _, err := procInitAttrList.Call(uintptr(unsafe.Pointer(&attrs[0])), 2, 0, uintptr(unsafe.Pointer(&size))); r == 0 {
		return nil, err
	}
	defer procDeleteAttrList.Call(uintptr(unsafe.Pointer(&attrs[0])))

	jobs := [1]syscall.Handle{job}
	var pin runtime.Pinner
	pin.Pin(&jobs)
	pin.Pin(&inherit)
	defer pin.Unpin()
	update := func(key uintptr, p unsafe.Pointer, n uintptr) error {
		r, _, err := procUpdateAttr.Call(uintptr(unsafe.Pointer(&attrs[0])), 0, key, uintptr(p), n, 0, 0)
		if r == 0 {
			return err
		}
		return nil
	}
	if err := update(attrJobList, unsafe.Pointer(&jobs), unsafe.Sizeof(jobs)); err != nil {
		return nil, err
	}
	if err := update(attrHandleList, unsafe.Pointer(&inherit), unsafe.Sizeof(inherit)); err != nil {
		return nil, err
	}

	cmdline := syscall.EscapeArg(path)
	for _, a := range args {
		cmdline += " " + syscall.EscapeArg(a)
	}
	appW, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	cmdW, err := syscall.UTF16FromString(cmdline)
	if err != nil {
		return nil, err
	}
	env = slices.Clone(env)
	slices.Sort(env)
	var block []uint16
	for _, e := range env {
		block = append(block, utf16.Encode([]rune(e))...)
		block = append(block, 0)
	}
	block = append(block, 0)

	si := startupInfoEx{attrs: &attrs[0]}
	si.Cb = uint32(unsafe.Sizeof(si))
	si.Flags = syscall.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = inherit[0], inherit[1], inherit[1]
	var pi syscall.ProcessInformation
	r, _, err := procCreateProcess.Call(
		uintptr(unsafe.Pointer(appW)), uintptr(unsafe.Pointer(&cmdW[0])), 0, 0, 1,
		extendedStartupInfo|createNoWindow|syscall.CREATE_UNICODE_ENVIRONMENT,
		uintptr(unsafe.Pointer(&block[0])), 0,
		uintptr(unsafe.Pointer(&si)), uintptr(unsafe.Pointer(&pi)))
	if r == 0 {
		return nil, err
	}
	syscall.CloseHandle(pi.Thread)
	return &winProc{job: job, process: pi.Process, pid: int(pi.ProcessId)}, nil
}

func (p *winProc) Pid() int { return p.pid }

// Kill は Wait が返るまでの間だけ呼べる(呼び出し側が保証する)。
func (p *winProc) Kill() { procTerminateJobObject.Call(uintptr(p.job), 1) }

func (p *winProc) Wait() string {
	if _, err := syscall.WaitForSingleObject(p.process, syscall.INFINITE); err != nil {
		return err.Error()
	}
	var code uint32
	if err := syscall.GetExitCodeProcess(p.process, &code); err != nil {
		return err.Error()
	}
	return fmt.Sprintf("終了コード %d (0x%X)", int32(code), code)
}

func (p *winProc) Release() {
	syscall.CloseHandle(p.process)
	syscall.CloseHandle(p.job)
}

// portOwners は 127.0.0.1 宛ての接続を受けうる待受プロセスを返す。ok=false は調べられない。
func portOwners(port int) (pids []int, ok bool) {
	const afInet, listenerTable = 2, 3
	size := uint32(16 << 10)
	for range 4 {
		buf := make([]byte, size)
		r, _, _ := procGetExtendedTCPTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)),
			0, afInet, listenerTable, 0)
		if syscall.Errno(r) == syscall.ERROR_INSUFFICIENT_BUFFER {
			continue
		}
		if r != 0 {
			return nil, false
		}
		le := binary.LittleEndian
		for i := range int(le.Uint32(buf)) {
			row := buf[4+i*24:]
			addr, local := le.Uint32(row[4:]), int(binary.BigEndian.Uint16(row[8:]))
			if local == port && (addr == 0 || addr == 0x0100007F) {
				pids = append(pids, int(le.Uint32(row[20:])))
			}
		}
		return pids, true
	}
	return nil, false
}
