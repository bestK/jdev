//go:build windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	processQueryLimitedInformation = 0x1000
	processSynchronize             = 0x00100000
	processTerminate               = 0x0001
	processSetQuota                = 0x0100

	createNoWindow         = 0x08000000
	createNewProcessGroup  = 0x00000200
	detachedProcess        = 0x00000008
	createBreakawayFromJob = 0x01000000

	jobObjectExtendedLimitInformation = 9
	jobObjectLimitKillOnJobClose      = 0x00002000
	jobObjectLimitBreakawayOk         = 0x00000800
)

var (
	kernel32                     = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = kernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = kernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = kernel32.NewProc("AssignProcessToJobObject")
	procFreeConsole              = kernel32.NewProc("FreeConsole")
	procAttachConsole            = kernel32.NewProc("AttachConsole")
	procSetConsoleCtrlHandler    = kernel32.NewProc("SetConsoleCtrlHandler")
	procGenerateConsoleCtrlEvent = kernel32.NewProc("GenerateConsoleCtrlEvent")
	procLockFileEx               = kernel32.NewProc("LockFileEx")
	procUnlockFileEx             = kernel32.NewProc("UnlockFileEx")
)

const lockfileExclusiveLock = 0x00000002

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInfo struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

type ProcessJob struct {
	handle syscall.Handle
}

func NewKillOnCloseJob() (*ProcessJob, error) {
	r1, _, err := procCreateJobObjectW.Call(0, 0)
	if r1 == 0 {
		return nil, fmt.Errorf("CreateJobObjectW: %w", err)
	}
	h := syscall.Handle(r1)
	var info jobObjectExtendedLimitInfo
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose | jobObjectLimitBreakawayOk
	ok, _, err := procSetInformationJobObject.Call(
		uintptr(h),
		jobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		_ = syscall.CloseHandle(h)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &ProcessJob{handle: h}, nil
}

func (j *ProcessJob) AssignPID(pid int) error {
	if j == nil || j.handle == 0 || pid <= 0 {
		return nil
	}
	ph, err := syscall.OpenProcess(processSetQuota|processTerminate, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(ph)
	ok, _, callErr := procAssignProcessToJobObject.Call(uintptr(j.handle), uintptr(ph))
	if ok == 0 {
		return callErr
	}
	return nil
}

func (j *ProcessJob) Close() {
	if j != nil && j.handle != 0 {
		_ = syscall.CloseHandle(j.handle)
		j.handle = 0
	}
}

func configureChildSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: createNoWindow | createNewProcessGroup,
	}
}

// startDetachedDaemonCommand launches the background supervisor daemon on Windows.
// Note: Win32 forbids combining CREATE_NO_WINDOW with DETACHED_PROCESS, and CREATE_BREAKAWAY_FROM_JOB
// returns ERROR_ACCESS_DENIED if the parent shell's Job Object lacks JOB_OBJECT_LIMIT_BREAKAWAY_OK
// (common in VS Code terminals and agent runners), so we gracefully fall back without breakaway.
func startDetachedDaemonCommand(exe string, args []string, dir string, logFile *os.File) (int, error) {
	flagsToTry := []uint32{
		createNoWindow | createNewProcessGroup | createBreakawayFromJob,
		createNoWindow | createNewProcessGroup,
	}
	var lastErr error
	for _, flags := range flagsToTry {
		cmd := exec.Command(exe, args...)
		cmd.Dir = dir
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		cmd.SysProcAttr = &syscall.SysProcAttr{
			CreationFlags: flags,
		}
		if err := cmd.Start(); err == nil {
			pid := cmd.Process.Pid
			_ = cmd.Process.Release()
			return pid, nil
		} else {
			lastErr = err
		}
	}
	return 0, lastErr
}

type ProcessCPUSampler struct {
	pid        int
	numCPU     int
	hasPrev    bool
	prevTicks  uint64 // 100ns units
	prevSample time.Time
}

type CPUSample struct {
	TotalPercent float64 // 0..100% normalized across all logical cores
	CorePercent  float64 // 0..(100*numCPU)% single-core equivalent
}

func NewProcessCPUSampler(pid int) *ProcessCPUSampler {
	ncpu := runtime.NumCPU()
	if ncpu < 1 {
		ncpu = 1
	}
	return &ProcessCPUSampler{
		pid:    pid,
		numCPU: ncpu,
	}
}

func filetimeToTicks(ft syscall.Filetime) uint64 {
	return (uint64(ft.HighDateTime) << 32) | uint64(ft.LowDateTime)
}

func (s *ProcessCPUSampler) Sample() (CPUSample, bool, error) {
	h, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(s.pid))
	if err != nil {
		return CPUSample{}, false, err
	}
	defer syscall.CloseHandle(h)

	var creation, exit, kernel, user syscall.Filetime
	if err := syscall.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return CPUSample{}, false, err
	}
	now := time.Now()
	totalTicks := filetimeToTicks(kernel) + filetimeToTicks(user) // 1 tick = 100ns

	if !s.hasPrev {
		s.hasPrev = true
		s.prevTicks = totalTicks
		s.prevSample = now
		return CPUSample{}, false, nil
	}

	elapsedNs := now.Sub(s.prevSample).Nanoseconds()
	if elapsedNs <= 0 {
		return CPUSample{}, false, nil
	}
	var deltaTicks uint64
	if totalTicks >= s.prevTicks {
		deltaTicks = totalTicks - s.prevTicks
	}
	s.prevTicks = totalTicks
	s.prevSample = now

	cpuNs := float64(deltaTicks) * 100.0
	corePct := (cpuNs / float64(elapsedNs)) * 100.0
	totalPct := corePct / float64(s.numCPU)
	if totalPct > 100.0 {
		totalPct = 100.0
	}
	return CPUSample{
		TotalPercent: totalPct,
		CorePercent:  corePct,
	}, true, nil
}

func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(processQueryLimitedInformation|processSynchronize, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	event, err := syscall.WaitForSingleObject(h, 0)
	return err == nil && event == uint32(syscall.WAIT_TIMEOUT)
}

// RunCtrlCHelper attaches exclusively to a target PID's console and dispatches CTRL_C_EVENT.
func RunCtrlCHelper(pid int) error {
	_, _, _ = procFreeConsole.Call()
	ok, _, err := procAttachConsole.Call(uintptr(pid))
	if ok == 0 {
		return fmt.Errorf("AttachConsole(%d): %w", pid, err)
	}
	defer procFreeConsole.Call()
	_, _, _ = procSetConsoleCtrlHandler.Call(0, 1)
	ok, _, err = procGenerateConsoleCtrlEvent.Call(0, 0)
	if ok == 0 {
		return fmt.Errorf("GenerateConsoleCtrlEvent: %w", err)
	}
	time.Sleep(120 * time.Millisecond)
	return nil
}

func SendGracefulStopSignal(pid int) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "__ctrlc", fmt.Sprintf("%d", pid))
	configureChildSysProcAttr(cmd)
	return cmd.Run()
}

func findListeningPIDOnPort(port int) int {
	cmd := exec.Command("netstat", "-ano", "-p", "TCP")
	configureChildSysProcAttr(cmd)
	out, err := cmd.Output()
	if err != nil {
		return 0
	}
	suffix := fmt.Sprintf(":%d", port)
	for _, raw := range strings.Split(string(out), "\n") {
		fields := strings.Fields(strings.TrimSpace(raw))
		if len(fields) < 5 || !strings.EqualFold(fields[3], "LISTENING") {
			continue
		}
		if strings.HasSuffix(fields[1], suffix) {
			if pid, err := strconv.Atoi(fields[4]); err == nil && pid > 0 {
				return pid
			}
		}
	}
	return 0
}

func isJavaProcess(pid int) bool {
	cmd := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH")
	configureChildSysProcAttr(cmd)
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(out))
	return strings.Contains(lower, `"java.exe"`)
}

type FileLock struct {
	f *os.File
}

func AcquireFileLock(lockPath string) (*FileLock, error) {
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}
	var ov syscall.Overlapped
	r1, _, callErr := procLockFileEx.Call(
		f.Fd(),
		uintptr(lockfileExclusiveLock),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&ov)),
	)
	if r1 == 0 {
		_ = f.Close()
		return nil, fmt.Errorf("LockFileEx(%s): %w", lockPath, callErr)
	}
	return &FileLock{f: f}, nil
}

func (l *FileLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	var ov syscall.Overlapped
	_, _, _ = procUnlockFileEx.Call(l.f.Fd(), 0, 1, 0, uintptr(unsafe.Pointer(&ov)))
	_ = l.f.Close()
	l.f = nil
}
