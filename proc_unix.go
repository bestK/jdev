//go:build !windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ProcessJob tracks managed child PIDs on Unix (macOS / Linux) and ensures no orphan
// process group survives if the supervisor terminates.
type ProcessJob struct {
	mu   sync.Mutex
	pids map[int]struct{}
}

func NewKillOnCloseJob() (*ProcessJob, error) {
	return &ProcessJob{pids: make(map[int]struct{})}, nil
}

func (j *ProcessJob) AssignPID(pid int) error {
	if j == nil || pid <= 0 {
		return nil
	}
	j.mu.Lock()
	j.pids[pid] = struct{}{}
	j.mu.Unlock()
	return nil
}

func (j *ProcessJob) Close() {
	if j == nil {
		return
	}
	j.mu.Lock()
	pids := make([]int, 0, len(j.pids))
	for pid := range j.pids {
		pids = append(pids, pid)
	}
	j.pids = make(map[int]struct{})
	j.mu.Unlock()

	for _, pid := range pids {
		if IsProcessAlive(pid) {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func configureChildSysProcAttr(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}
}

func startDetachedDaemonCommand(exe string, args []string, dir string, logFile *os.File) (int, error) {
	cmd := exec.Command(exe, args...)
	cmd.Dir = dir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid: true,
	}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

type CPUSample struct {
	TotalPercent float64 // 0..100% normalized across all logical cores
	CorePercent  float64 // 0..(100*numCPU)% single-core equivalent
}

type ProcessCPUSampler struct {
	pid        int
	numCPU     int
	hasPrev    bool
	prevCPUNs  int64
	prevSample time.Time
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

func (s *ProcessCPUSampler) Sample() (CPUSample, bool, error) {
	cpuNs, err := readUnixProcessCPUNanos(s.pid)
	if err != nil {
		return CPUSample{}, false, err
	}
	now := time.Now()
	if !s.hasPrev {
		s.hasPrev = true
		s.prevCPUNs = cpuNs
		s.prevSample = now
		return CPUSample{}, false, nil
	}

	elapsedNs := now.Sub(s.prevSample).Nanoseconds()
	if elapsedNs <= 0 {
		return CPUSample{}, false, nil
	}
	var deltaNs int64
	if cpuNs >= s.prevCPUNs {
		deltaNs = cpuNs - s.prevCPUNs
	}
	s.prevCPUNs = cpuNs
	s.prevSample = now

	corePct := (float64(deltaNs) / float64(elapsedNs)) * 100.0
	totalPct := corePct / float64(s.numCPU)
	if totalPct > 100.0 {
		totalPct = 100.0
	}
	return CPUSample{
		TotalPercent: totalPct,
		CorePercent:  corePct,
	}, true, nil
}

func readUnixProcessCPUNanos(pid int) (int64, error) {
	if runtime.GOOS == "linux" {
		if ns, ok := readLinuxProcStatCPUNanos(pid); ok {
			return ns, nil
		}
	}
	cmd := exec.Command("ps", "-o", "time=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.Output()
	if err != nil {
		return 0, err
	}
	ns, ok := parsePSTimeToNanos(string(out))
	if !ok {
		return 0, fmt.Errorf("unrecognized ps time format: %q", strings.TrimSpace(string(out)))
	}
	return ns, nil
}

func readLinuxProcStatCPUNanos(pid int) (int64, bool) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	raw := string(data)
	rparen := strings.LastIndexByte(raw, ')')
	if rparen < 0 || rparen+2 >= len(raw) {
		return 0, false
	}
	fields := strings.Fields(raw[rparen+2:])
	// After "(comm) ", fields[0] is state (field 3), utime is fields[11] (field 14), stime is fields[12] (field 15)
	if len(fields) < 13 {
		return 0, false
	}
	utime, err1 := strconv.ParseInt(fields[11], 10, 64)
	stime, err2 := strconv.ParseInt(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, false
	}
	// Standard Linux USER_HZ is 100 ticks/sec = 10,000,000 ns/tick
	const nsPerTick = 10_000_000
	return (utime + stime) * nsPerTick, true
}

func IsProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	if runtime.GOOS == "linux" {
		if data, readErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid)); readErr == nil {
			raw := string(data)
			if rparen := strings.LastIndexByte(raw, ')'); rparen >= 0 && rparen+2 < len(raw) {
				fields := strings.Fields(raw[rparen+2:])
				if len(fields) > 0 && fields[0] == "Z" {
					return false
				}
			}
		}
	}
	return true
}

func RunCtrlCHelper(pid int) error {
	return SendGracefulStopSignal(pid)
}

func SendGracefulStopSignal(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("invalid pid %d", pid)
	}
	return syscall.Kill(pid, syscall.SIGTERM)
}

var ssPidRegex = regexp.MustCompile(`pid=(\d+)`)

func findListeningPIDOnPort(port int) int {
	// Primary (macOS & most Linux distributions): lsof
	if lsofPath, err := exec.LookPath("lsof"); err == nil {
		cmd := exec.Command(lsofPath, "-nP", fmt.Sprintf("-iTCP:%d", port), "-sTCP:LISTEN", "-t")
		if out, err := cmd.Output(); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
				if pid, err := strconv.Atoi(strings.TrimSpace(line)); err == nil && pid > 0 {
					return pid
				}
			}
		}
	}
	// Fallback (minimal Linux environments): ss -ltnp
	if ssPath, err := exec.LookPath("ss"); err == nil {
		cmd := exec.Command(ssPath, "-ltnp", fmt.Sprintf("sport = :%d", port))
		if out, err := cmd.Output(); err == nil {
			if m := ssPidRegex.FindStringSubmatch(string(out)); len(m) >= 2 {
				if pid, err := strconv.Atoi(m[1]); err == nil && pid > 0 {
					return pid
				}
			}
		}
	}
	return 0
}

func isJavaProcess(pid int) bool {
	for _, col := range []string{"comm=", "args="} {
		cmd := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", col)
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		text := strings.TrimSpace(string(out))
		if text == "" {
			continue
		}
		first := strings.Fields(text)[0]
		base := strings.ToLower(filepath.Base(first))
		if base == "java" {
			return true
		}
	}
	return false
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
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("flock(%s): %w", lockPath, err)
	}
	return &FileLock{f: f}, nil
}

func (l *FileLock) Release() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}
