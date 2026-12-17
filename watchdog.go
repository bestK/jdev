package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

type WatchdogConfig struct {
	PollInterval         time.Duration
	WarmupAfterReady     time.Duration
	CPUThresholdPercent  float64 // Total CPU % across all cores (default 85%)
	CPUSustainedDuration time.Duration
	SelectorSpinChecks   int           // Consecutive samples confirming WindowsSelectorImpl spin (default 3 = ~6s)
	RestartCooldown      time.Duration // Cooldown after a watchdog restart (default 60s)
	BizDrainMaxWait      time.Duration // Optional brief wait for active biz thread before restarting (default 8s)
}

type WatchdogDecision struct {
	ShouldRestart      bool
	TriggerType        string // "JDK_WINDOWS_SELECTOR_SPIN" | "CPU_MAXED_OUT"
	Reason             string
	SpinningThreads    []string
	ActiveBizThreads   int
	DiagnosticDumpPath string
}

type threadPrevCPU struct {
	cpuNanos int64
	atNanos  int64
}

type CPUWatchdog struct {
	cfg     WatchdogConfig
	jdkHome string
	logDir  string

	sampler             *ProcessCPUSampler
	pid                 int
	prevThreadCPU       map[int64]threadPrevCPU
	highCPUStart        time.Time
	selectorSpinStreak  int
	lastWatchdogRestart time.Time
	bizDrainStarted     time.Time
}

func NewCPUWatchdog(cfg WatchdogConfig, jdkHome, logDir string) *CPUWatchdog {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 2 * time.Second
	}
	if cfg.WarmupAfterReady <= 0 {
		cfg.WarmupAfterReady = 15 * time.Second
	}
	if cfg.CPUThresholdPercent <= 0 {
		cfg.CPUThresholdPercent = 85.0
	}
	if cfg.CPUSustainedDuration <= 0 {
		cfg.CPUSustainedDuration = 20 * time.Second
	}
	if cfg.SelectorSpinChecks <= 0 {
		cfg.SelectorSpinChecks = 3
	}
	if cfg.RestartCooldown <= 0 {
		cfg.RestartCooldown = 60 * time.Second
	}
	if cfg.BizDrainMaxWait <= 0 {
		cfg.BizDrainMaxWait = 8 * time.Second
	}
	return &CPUWatchdog{
		cfg:           cfg,
		jdkHome:       jdkHome,
		logDir:        logDir,
		prevThreadCPU: make(map[int64]threadPrevCPU),
	}
}

func (w *CPUWatchdog) BindProcess(pid int) {
	w.pid = pid
	w.sampler = NewProcessCPUSampler(pid)
	w.prevThreadCPU = make(map[int64]threadPrevCPU)
	w.highCPUStart = time.Time{}
	w.selectorSpinStreak = 0
	w.bizDrainStarted = time.Time{}
}

func (w *CPUWatchdog) Evaluate(isReady bool, readyAt time.Time, agent *AgentClient) (CPUSample, WatchdogDecision) {
	if w.pid <= 0 || w.sampler == nil {
		return CPUSample{}, WatchdogDecision{}
	}
	sample, ok, err := w.sampler.Sample()
	if err != nil || !ok {
		return CPUSample{}, WatchdogDecision{}
	}

	now := time.Now()
	// Wait until Spring Boot startup + initial JIT warmup finishes
	if !isReady || (!readyAt.IsZero() && now.Sub(readyAt) < w.cfg.WarmupAfterReady) {
		w.highCPUStart = time.Time{}
		w.selectorSpinStreak = 0
		w.bizDrainStarted = time.Time{}
		return sample, WatchdogDecision{}
	}

	// Enforce cooldown after an automatic restart to prevent restart storms
	if !w.lastWatchdogRestart.IsZero() && now.Sub(w.lastWatchdogRestart) < w.cfg.RestartCooldown {
		return sample, WatchdogDecision{}
	}

	// Track sustained total CPU pegging (>= threshold, e.g. 85%)
	if sample.TotalPercent >= w.cfg.CPUThresholdPercent {
		if w.highCPUStart.IsZero() {
			w.highCPUStart = now
		}
	} else {
		w.highCPUStart = time.Time{}
	}

	// Inspect per-thread stacks/CPU whenever >= ~0.85 of a single core is busy or total CPU >= 25%
	var spinningThreads []string
	activeBiz := 0
	var latestDiag *AgentDiagSnapshot

	if sample.CorePercent >= 80.0 || sample.TotalPercent >= 25.0 {
		if agent != nil {
			if diag, err := agent.Diag(); err == nil {
				latestDiag = diag
				activeBiz = diag.ActiveBizThreads
				spinningThreads = w.findSelectorSpinThreadsFromAgent(diag)
			}
		}
		// Fallback to out-of-process jstack if agent HTTP didn't respond while CPU is elevated
		if latestDiag == nil && sample.TotalPercent >= 50.0 {
			jstackOut := w.captureJStack(w.pid)
			spinningThreads = findSelectorSpinThreadsFromJStack(jstackOut)
		}
	} else {
		w.selectorSpinStreak = 0
	}

	if len(spinningThreads) > 0 {
		w.selectorSpinStreak++
	} else {
		w.selectorSpinStreak = 0
	}

	selectorBugConfirmed := w.selectorSpinStreak >= w.cfg.SelectorSpinChecks
	cpuMaxedConfirmed := !w.highCPUStart.IsZero() && now.Sub(w.highCPUStart) >= w.cfg.CPUSustainedDuration

	if !selectorBugConfirmed && !cpuMaxedConfirmed {
		w.bizDrainStarted = time.Time{}
		return sample, WatchdogDecision{}
	}

	// When NIO selector threads spin while normal business code is mid-request, allow a brief drain window;
	// if overall JVM CPU is already maxed out past CPUSustainedDuration, initiate graceful shutdown immediately.
	if activeBiz > 0 && !cpuMaxedConfirmed {
		if w.bizDrainStarted.IsZero() {
			w.bizDrainStarted = now
			return sample, WatchdogDecision{
				ActiveBizThreads: activeBiz,
				SpinningThreads:  spinningThreads,
			}
		}
		if now.Sub(w.bizDrainStarted) < w.cfg.BizDrainMaxWait {
			return sample, WatchdogDecision{
				ActiveBizThreads: activeBiz,
				SpinningThreads:  spinningThreads,
			}
		}
	}

	triggerType := "CPU_MAXED_OUT"
	reason := fmt.Sprintf("JVM CPU sustained %.1f%% (>= %.0f%% for %s)",
		sample.TotalPercent, w.cfg.CPUThresholdPercent, now.Sub(w.highCPUStart).Round(time.Second))
	if selectorBugConfirmed {
		if runtime.GOOS == "windows" {
			triggerType = "JDK_WINDOWS_SELECTOR_SPIN"
			reason = fmt.Sprintf("Detected JDK 8 WindowsSelectorImpl empty-poll spin on %d thread(s) [%s] (CPU %.1f%% total / %.0f%% core)",
				len(spinningThreads), strings.Join(limitStrings(spinningThreads, 4), ", "), sample.TotalPercent, sample.CorePercent)
		} else {
			triggerType = "JDK_NIO_SELECTOR_SPIN"
			reason = fmt.Sprintf("Detected JDK NIO Selector empty-poll spin on %d thread(s) [%s] (CPU %.1f%% total / %.0f%% core)",
				len(spinningThreads), strings.Join(limitStrings(spinningThreads, 4), ", "), sample.TotalPercent, sample.CorePercent)
		}
	}

	dumpPath := w.writeDiagnosticDump(triggerType, reason, sample, latestDiag)
	w.lastWatchdogRestart = now
	w.highCPUStart = time.Time{}
	w.selectorSpinStreak = 0
	w.bizDrainStarted = time.Time{}

	return sample, WatchdogDecision{
		ShouldRestart:      true,
		TriggerType:        triggerType,
		Reason:             reason,
		SpinningThreads:    spinningThreads,
		ActiveBizThreads:   activeBiz,
		DiagnosticDumpPath: dumpPath,
	}
}

func (w *CPUWatchdog) findSelectorSpinThreadsFromAgent(diag *AgentDiagSnapshot) []string {
	var spinners []string
	nextMap := make(map[int64]threadPrevCPU, len(diag.Threads))

	for _, t := range diag.Threads {
		if t.CPUNanos >= 0 && diag.NowNanos > 0 {
			nextMap[t.ThreadID] = threadPrevCPU{cpuNanos: t.CPUNanos, atNanos: diag.NowNanos}
		}
		if !t.SelectorSpin || t.State != "RUNNABLE" {
			continue
		}
		prev, hasPrev := w.prevThreadCPU[t.ThreadID]
		if hasPrev && t.CPUNanos >= prev.cpuNanos && diag.NowNanos > prev.atNanos {
			wallDelta := diag.NowNanos - prev.atNanos
			cpuDelta := t.CPUNanos - prev.cpuNanos
			coreRatio := float64(cpuDelta) / float64(wallDelta)
			// A genuine broken WindowsSelectorImpl wakeup loop burns ~85-100% of a core continuously
			if coreRatio >= 0.60 {
				spinners = append(spinners, fmt.Sprintf("%s(%.0f%%)", t.Name, coreRatio*100))
			}
		} else if !hasPrev && t.IOReactor {
			// Prime first sample; require subsequent delta confirmation on next tick
			continue
		}
	}
	if len(nextMap) > 0 {
		w.prevThreadCPU = nextMap
	}
	return spinners
}

func findSelectorSpinThreadsFromJStack(jstack string) []string {
	if jstack == "" {
		return nil
	}
	var spinners []string
	blocks := strings.Split(jstack, "\n\"")
	for _, b := range blocks {
		if !strings.Contains(b, "java.lang.Thread.State: RUNNABLE") {
			continue
		}
		hasSelectorFrame := (strings.Contains(b, "WindowsSelectorImpl") &&
			(strings.Contains(b, "poll0") || strings.Contains(b, "resetWakeupSocket") || strings.Contains(b, "doSelect"))) ||
			((strings.Contains(b, "EPollSelectorImpl") || strings.Contains(b, "EPollArrayWrapper") ||
				strings.Contains(b, "KQueueSelectorImpl") || strings.Contains(b, "KQueueArrayWrapper")) &&
				(strings.Contains(b, "epollWait") || strings.Contains(b, "kevent0") || strings.Contains(b, "doSelect")))
		if hasSelectorFrame &&
			(strings.Contains(b, "AbstractIOReactor") || strings.Contains(b, "BaseIOReactor") || strings.Contains(b, "I/O dispatcher")) {
			endQuote := strings.IndexByte(b, '"')
			name := "nio-thread"
			if endQuote > 0 {
				name = b[:endQuote]
			}
			spinners = append(spinners, name)
		}
	}
	return spinners
}

func (w *CPUWatchdog) captureJStack(pid int) string {
	jstackExe := jdkToolPath(w.jdkHome, "jstack")
	if _, err := os.Stat(jstackExe); err != nil {
		return ""
	}
	cmd := exec.Command(jstackExe, "-l", fmt.Sprintf("%d", pid))
	cmd.Env = buildJDKEnv(w.jdkHome)
	configureChildSysProcAttr(cmd)

	done := make(chan []byte, 1)
	go func() {
		out, _ := cmd.CombinedOutput()
		done <- out
	}()

	select {
	case out := <-done:
		return string(out)
	case <-time.After(5 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return ""
	}
}

func (w *CPUWatchdog) writeDiagnosticDump(triggerType, reason string, sample CPUSample, diag *AgentDiagSnapshot) string {
	_ = os.MkdirAll(w.logDir, 0o755)
	ts := time.Now().Format("20060102-150405")
	path := filepath.Join(w.logDir, fmt.Sprintf("watchdog-%s-%s.log", strings.ToLower(triggerType), ts))

	var sb strings.Builder
	fmt.Fprintf(&sb, "Time: %s\nPID: %d\nTrigger: %s\nReason: %s\nProcessCPU: %.1f%% total (%.1f%% core)\n\n",
		time.Now().Format(time.RFC3339), w.pid, triggerType, reason, sample.TotalPercent, sample.CorePercent)

	if diag != nil {
		fmt.Fprintf(&sb, "=== Agent Thread Snapshot (ActiveBizThreads=%d) ===\n", diag.ActiveBizThreads)
		for _, t := range diag.Threads {
			fmt.Fprintf(&sb, "[%d] %s state=%s cpuMs=%.1f selectorSpin=%v stack=%s\n",
				t.ThreadID, t.Name, t.State, float64(t.CPUNanos)/1e6, t.SelectorSpin, t.TopStackTrace)
		}
		sb.WriteByte('\n')
	}

	if jstack := w.captureJStack(w.pid); jstack != "" {
		sb.WriteString("=== Full jstack -l ===\n")
		sb.WriteString(jstack)
	}

	if err := os.WriteFile(path, []byte(sb.String()), 0o644); err != nil {
		return ""
	}
	return path
}

func limitStrings(in []string, max int) []string {
	if len(in) <= max {
		return in
	}
	out := append([]string{}, in[:max]...)
	out = append(out, fmt.Sprintf("+%d more", len(in)-max))
	return out
}
