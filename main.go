package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "__ctrlc" {
		pid, err := strconv.Atoi(os.Args[2])
		if err != nil || pid <= 0 {
			os.Exit(2)
		}
		if err := RunCtrlCHelper(pid); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	sub := "run"
	args := os.Args[1:]
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = strings.ToLower(args[0])
		args = args[1:]
	} else if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		printUsage()
		return
	} else if len(args) > 0 && (args[0] == "-v" || args[0] == "--version") {
		printVersion()
		return
	}

	switch sub {
	case "run", "up", "__daemon":
		cmdRun(sub == "__daemon", args)
	case "start":
		cmdStart(args)
	case "ps", "list":
		cmdPS(args)
	case "jdks":
		cmdJDKs(args)
	case "status":
		cmdStatus(args)
	case "wait":
		cmdWait(args)
	case "reload":
		cmdReload(false, args)
	case "restart":
		cmdReload(true, args)
	case "logs":
		cmdLogs(args)
	case "stop", "down":
		cmdStop(args)
	case "warmup":
		cmdWarmup(args)
	case "version":
		printVersion()
	case "help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "Unknown subcommand %q\n\n", sub)
		printUsage()
		os.Exit(2)
	}
}

func printVersion() {
	fmt.Printf("jdev v%s (%s/%s)\n", Version, runtime.GOOS, runtime.GOARCH)
}

func printUsage() {
	fmt.Printf(`jdev v%s - Agent-friendly Java (8/11/17/21/25+) hot-reload & CPU watchdog

Usage:
  jdev [run]      [options] [-- spring-args...]   Run in foreground (watch + HotSwap + watchdog)
  jdev start      [options] [-- spring-args...]   Start background daemon and wait until READY
  jdev ps         [--json]                        List ALL running Java dev instances across all projects & versions
  jdev jdks       [--refresh] [--json]            List ALL discovered JDKs on this machine (8/11/17/21/25+)
  jdev status     [selector] [--json]             Show live status, reload stats, CPU%%, compile errors
  jdev wait       [selector] [--timeout 120s]     Flush pending edits & wait until HotSwap/Restart finishes
  jdev reload     [selector] [--no-wait]          Force incremental compile + HotSwap (or graceful restart)
  jdev restart    [selector] [--no-wait]          Force incremental compile + graceful restart
  jdev logs       [selector] [--since-reload] [--errors] [--follow]
  jdev stop       [selector]                      Gracefully stop targeted instance(s)
  jdev warmup     [--java-version N] [--json]     Auto-discover project layout & pre-warm classpath cache
  jdev version                                    Show jdev version

Parallel Instance & Version Options (run / start):
  --name <id>              Instance name within workspace (defaults to entry module; allows multi-instance in one repo)
  --module <dir>           Runnable Maven module (e.g. run multiple microservices in one monorepo in parallel)
  --java-version <int>     Target Java major version (8, 11, 17, 21, 25...; run multi-JDK versions side-by-side)
  --jdk <path>             Explicit JDK home directory override
  --port <int>             HTTP port override
  --auto-port              Automatically pick a free HTTP port (ideal for parallel worktrees / canary instances)
  --no-nacos               Disable Nacos service registration (--spring.cloud.nacos.discovery.register-enabled=false)
  --replace                Gracefully stop existing unmanaged Java process on target port before starting

Target Selectors (status / wait / reload / restart / logs / stop):
  --name <id>              Target specific instance in current workspace
  --target <query>         Target ANY project/instance globally by project name, instance ID, module, or HTTP port
  --all                    Target all running instances in current workspace (add --global for all projects on machine)
`, Version)
}

type commonServerFlags struct {
	rootDir      string
	instanceName string
	jdkHome      string
	javaVersion  int
	entryModule  string
	mainClass    string
	port         int
	autoPort     bool
	noNacos      bool
	contextPath  string
	ctlPort      int
	replace      bool
	debounce     time.Duration
	cpuThreshold float64
	cpuWindow    time.Duration
	cpuCooldown  time.Duration
	jsonOut      bool
	noWait       bool
	timeout      time.Duration
}

func bindServerFlags(fs *flag.FlagSet) *commonServerFlags {
	f := &commonServerFlags{}
	fs.StringVar(&f.rootDir, "root", "", "Workspace root directory")
	fs.StringVar(&f.instanceName, "name", "", "Instance name within workspace")
	fs.StringVar(&f.jdkHome, "jdk", "", "Explicit JDK home path")
	fs.IntVar(&f.javaVersion, "java-version", 0, "Target Java major version (e.g. 8, 11, 17, 21)")
	fs.StringVar(&f.entryModule, "module", "", "Runnable Maven module directory")
	fs.StringVar(&f.mainClass, "main-class", "", "Application main class")
	fs.IntVar(&f.port, "port", 0, "Application HTTP port override (0 = auto-discover)")
	fs.BoolVar(&f.autoPort, "auto-port", false, "Automatically allocate a free local HTTP port")
	fs.BoolVar(&f.noNacos, "no-nacos", false, "Disable Nacos service registration")
	fs.StringVar(&f.contextPath, "context-path", "", "Application context path override")
	fs.IntVar(&f.ctlPort, "ctl-port", 0, "Supervisor local HTTP control port")
	fs.BoolVar(&f.replace, "replace", false, "Gracefully stop existing Java process listening on target port")
	fs.DurationVar(&f.debounce, "debounce", 750*time.Millisecond, "File change debounce window")
	fs.Float64Var(&f.cpuThreshold, "cpu-threshold", 85.0, "Sustained total CPU% threshold for auto restart")
	fs.DurationVar(&f.cpuWindow, "cpu-window", 20*time.Second, "Sustained high-CPU window before auto restart")
	fs.DurationVar(&f.cpuCooldown, "cpu-cooldown", 60*time.Second, "Cooldown between automatic CPU restarts")
	fs.BoolVar(&f.jsonOut, "json", false, "Output structured JSON")
	fs.BoolVar(&f.noWait, "no-wait", false, "Return immediately after spawning daemon")
	fs.DurationVar(&f.timeout, "timeout", 150*time.Second, "Startup wait timeout")
	return f
}

type selectorFlags struct {
	rootDir string
	ctlPort int
	name    string
	target  string
	all     bool
	global  bool
	jsonOut bool
}

func bindSelectorFlags(fs *flag.FlagSet) *selectorFlags {
	s := &selectorFlags{}
	fs.StringVar(&s.rootDir, "root", "", "Workspace root directory")
	fs.IntVar(&s.ctlPort, "ctl-port", 0, "Supervisor control port override")
	fs.StringVar(&s.name, "name", "", "Target instance name in workspace")
	fs.StringVar(&s.target, "target", "", "Global target query (project, instance, module, or port)")
	fs.BoolVar(&s.all, "all", false, "Target all running instances in workspace (or machine with --global)")
	fs.BoolVar(&s.global, "global", false, "Scope --all across all projects on machine")
	fs.BoolVar(&s.jsonOut, "json", false, "JSON output")
	return s
}

func wasFlagPassed(fs *flag.FlagSet, name string) bool {
	found := false
	fs.Visit(func(fl *flag.Flag) {
		if fl.Name == name {
			found = true
		}
	})
	return found
}

func splitDashDash(args []string) ([]string, []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

func resolveRootDir(explicit string) string {
	if explicit != "" {
		if abs, err := filepath.Abs(explicit); err == nil {
			return abs
		}
		return explicit
	}
	wd, err := os.Getwd()
	if err == nil {
		cur := wd
		var highestPomDir string
		for {
			if _, statErr := os.Stat(filepath.Join(cur, "pom.xml")); statErr == nil {
				highestPomDir = cur
			} else if highestPomDir != "" {
				break
			}
			parent := filepath.Dir(cur)
			if parent == cur {
				break
			}
			cur = parent
		}
		if highestPomDir != "" {
			return highestPomDir
		}
	}
	return wd
}

func resolveExpectedInstanceName(rootDir string, f *commonServerFlags) string {
	if f.instanceName != "" {
		return NormalizeInstanceName(f.instanceName, f.entryModule)
	}
	if f.entryModule != "" {
		return NormalizeInstanceName("", f.entryModule)
	}
	if layout, err := DiscoverProjectLayout(rootDir, "", f.mainClass); err == nil {
		return NormalizeInstanceName("", layout.EntryModule)
	}
	return "default"
}

func resolveReplaceTargetPort(rootDir string, f *commonServerFlags) int {
	if f.port > 0 {
		return f.port
	}
	if layout, err := DiscoverProjectLayout(rootDir, f.entryModule, f.mainClass); err == nil && layout.DefaultPort > 0 {
		return layout.DefaultPort
	}
	return 8080
}

func cmdRun(isDaemon bool, rawArgs []string) {
	flagArgs, springArgs := splitDashDash(rawArgs)
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	f := bindServerFlags(fs)
	_ = fs.Parse(flagArgs)
	springArgs = append(fs.Args(), springArgs...)

	rootDir := resolveRootDir(f.rootDir)
	if f.replace && !f.autoPort {
		targetPort := resolveReplaceTargetPort(rootDir, f)
		if err := stopExistingJavaOnPort(targetPort, 18*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "[jdev] --replace warning: %v\n", err)
		}
	}

	sup, err := NewSupervisor(SupervisorConfig{
		RootDir:         rootDir,
		InstanceName:    f.instanceName,
		JDKHome:         f.jdkHome,
		JavaVersion:     f.javaVersion,
		EntryModule:     f.entryModule,
		MainClass:       f.mainClass,
		AppPort:         f.port,
		ExplicitPort:    wasFlagPassed(fs, "port"),
		AutoPort:        f.autoPort,
		NoNacosRegister: f.noNacos,
		ContextPath:     f.contextPath,
		ExplicitCtxPath: wasFlagPassed(fs, "context-path"),
		ControlPort:     f.ctlPort,
		AppArgs:         springArgs,
		DebounceWindow:  f.debounce,
		ForegroundEcho:  !isDaemon,
		Watchdog: WatchdogConfig{
			CPUThresholdPercent:  f.cpuThreshold,
			CPUSustainedDuration: f.cpuWindow,
			RestartCooldown:      f.cpuCooldown,
		},
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[jdev] initialization error: %v\n", err)
		os.Exit(1)
	}

	if err := sup.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "[jdev] start error: %v\n", err)
		os.Exit(1)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		sup.Shutdown()
	}()

	sup.WaitStopped()
}

func cmdStart(rawArgs []string) {
	flagArgs, springArgs := splitDashDash(rawArgs)
	fs := flag.NewFlagSet("start", flag.ExitOnError)
	f := bindServerFlags(fs)
	_ = fs.Parse(flagArgs)
	springArgs = append(fs.Args(), springArgs...)

	rootDir := resolveRootDir(f.rootDir)
	instName := resolveExpectedInstanceName(rootDir, f)

	// Idempotent check for this specific (workspace, instanceName)
	for _, existing := range ListWorkspaceInstances(rootDir) {
		if strings.EqualFold(existing.InstanceName, instName) {
			if st, err := fetchStatus(existing.ControlPort); err == nil {
				if !f.noWait && st.State != StateReady {
					st, err = callControlPostStatus(existing.ControlPort, fmt.Sprintf("/api/wait?timeout=%s", f.timeout), f.timeout+5*time.Second)
				}
				outputStatus(st, f.jsonOut)
				if err != nil || st.State == StateBuildFailed || st.State == StateCrashed {
					os.Exit(1)
				}
				return
			}
		}
	}

	if f.replace && !f.autoPort {
		targetPort := resolveReplaceTargetPort(rootDir, f)
		if err := stopExistingJavaOnPort(targetPort, 18*time.Second); err != nil && !f.jsonOut {
			fmt.Fprintf(os.Stderr, "[jdev] --replace warning: %v\n", err)
		}
	}

	instLogDir := filepath.Join(InstanceDir(rootDir, instName), "logs")
	_ = os.MkdirAll(instLogDir, 0o755)

	exe, err := os.Executable()
	if err != nil {
		fatalMsg(f.jsonOut, "resolve executable failed: %v", err)
	}
	// Copy to a global or workspace OS/arch-isolated daemon binary so CLI rebuilds never hit file locks
	daemonBin := fmt.Sprintf("jdev-daemon-%s-%s%s", runtime.GOOS, runtime.GOARCH, exeSuffix())
	daemonExe := filepath.Join(GlobalJdevDir(), "bin", daemonBin)
	if err := copyExecutable(exe, daemonExe); err == nil {
		exe = daemonExe
	}

	daemonArgs := []string{
		"__daemon",
		"--root", rootDir,
		"--name", instName,
		"--debounce", f.debounce.String(),
		"--cpu-threshold", fmt.Sprintf("%.1f", f.cpuThreshold),
		"--cpu-window", f.cpuWindow.String(),
		"--cpu-cooldown", f.cpuCooldown.String(),
	}
	if f.jdkHome != "" {
		daemonArgs = append(daemonArgs, "--jdk", f.jdkHome)
	}
	if f.javaVersion > 0 {
		daemonArgs = append(daemonArgs, "--java-version", strconv.Itoa(f.javaVersion))
	}
	if f.entryModule != "" {
		daemonArgs = append(daemonArgs, "--module", f.entryModule)
	}
	if f.mainClass != "" {
		daemonArgs = append(daemonArgs, "--main-class", f.mainClass)
	}
	if f.autoPort {
		daemonArgs = append(daemonArgs, "--auto-port")
	} else if wasFlagPassed(fs, "port") {
		daemonArgs = append(daemonArgs, "--port", strconv.Itoa(f.port))
	}
	if f.noNacos {
		daemonArgs = append(daemonArgs, "--no-nacos")
	}
	if wasFlagPassed(fs, "context-path") {
		daemonArgs = append(daemonArgs, "--context-path", f.contextPath)
	}
	if f.ctlPort > 0 {
		daemonArgs = append(daemonArgs, "--ctl-port", strconv.Itoa(f.ctlPort))
	}
	if len(springArgs) > 0 {
		daemonArgs = append(daemonArgs, "--")
		daemonArgs = append(daemonArgs, springArgs...)
	}

	daemonLogPath := filepath.Join(instLogDir, "daemon.log")
	dlf, err := os.OpenFile(daemonLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		fatalMsg(f.jsonOut, "open daemon log failed: %v", err)
	}

	cmd := exec.Command(exe, daemonArgs...)
	cmd.Dir = rootDir
	cmd.Stdout = dlf
	cmd.Stderr = dlf
	configureDetachedDaemonSysProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		dlf.Close()
		fatalMsg(f.jsonOut, "launch background daemon failed: %v", err)
	}
	daemonPID := cmd.Process.Pid
	_ = cmd.Process.Release()
	_ = dlf.Close()

	ctlDeadline := time.Now().Add(12 * time.Second)
	var st SupervisorStatus
	var activeCtlPort int
	ctlReady := false
	for time.Now().Before(ctlDeadline) {
		for _, item := range ListWorkspaceInstances(rootDir) {
			if strings.EqualFold(item.InstanceName, instName) && item.ControlPort > 0 {
				if s, err := fetchStatus(item.ControlPort); err == nil {
					st = s
					activeCtlPort = item.ControlPort
					ctlReady = true
					break
				}
			}
		}
		if ctlReady {
			break
		}
		if !IsProcessAlive(daemonPID) {
			tail, _ := os.ReadFile(daemonLogPath)
			fatalMsg(f.jsonOut, "daemon exited early (PID=%d): %s", daemonPID, strings.TrimSpace(string(tail)))
		}
		time.Sleep(150 * time.Millisecond)
	}
	if !ctlReady {
		fatalMsg(f.jsonOut, "daemon control API for instance %q did not become ready within 12s", instName)
	}

	if f.noWait {
		outputStatus(st, f.jsonOut)
		return
	}

	if !f.jsonOut {
		fmt.Printf("[jdev:%s] Daemon started (PID=%d, ctl=127.0.0.1:%d), waiting for compilation & readiness...\n",
			instName, daemonPID, activeCtlPort)
	}
	st, waitErr := callControlPostStatus(activeCtlPort, fmt.Sprintf("/api/wait?timeout=%s", f.timeout), f.timeout+5*time.Second)
	outputStatus(st, f.jsonOut)
	if waitErr != nil || st.State != StateReady {
		os.Exit(1)
	}
}

func cmdPS(rawArgs []string) {
	fs := flag.NewFlagSet("ps", flag.ExitOnError)
	jsonOut := fs.Bool("json", false, "JSON output")
	_ = fs.Parse(rawArgs)

	entries := ListGlobalInstances()
	statuses := make([]SupervisorStatus, 0, len(entries))
	for _, e := range entries {
		if st, err := fetchStatus(e.ControlPort); err == nil {
			statuses = append(statuses, st)
		} else {
			statuses = append(statuses, SupervisorStatus{
				InstanceID:      e.InstanceID,
				ProjectName:     e.ProjectName,
				InstanceName:    e.InstanceName,
				RootDir:         e.RootDir,
				State:           AppState(e.State),
				SupervisorPID:   e.SupervisorPID,
				AppPID:          e.AppPID,
				EntryModule:     e.EntryModule,
				MainClass:       e.MainClass,
				Port:            e.AppPort,
				ContextPath:     e.ContextPath,
				ControlPort:     e.ControlPort,
				JDKHome:         e.JDKHome,
				JavaMajor:       e.JavaMajor,
				JavaVersion:     e.JavaVersion,
				EnhancedHotSwap: e.EnhancedHotSwap,
			})
		}
	}

	if *jsonOut {
		b, _ := json.MarshalIndent(statuses, "", "  ")
		fmt.Println(string(b))
		return
	}
	if len(statuses) == 0 {
		fmt.Println("[jdev] No running Java dev instances on this machine.")
		return
	}
	fmt.Printf("%-34s %-14s %-12s %-8s %-30s %-7s %s\n",
		"INSTANCE", "JAVA", "STATE", "APP_PID", "URL", "CPU", "HOTSWAP/RESTART/WATCHDOG")
	for _, st := range statuses {
		jTag := st.JavaVersion
		if st.EnhancedHotSwap {
			jTag += "+enh"
		}
		url := fmt.Sprintf("http://127.0.0.1:%d%s", st.Port, st.ContextPath)
		counts := fmt.Sprintf("%d / %d / %d", st.HotSwapCount, st.GracefulRestartCount, st.WatchdogRestartCount)
		fmt.Printf("%-34s %-14s %-12s %-8d %-30s %5.1f%%  %s\n",
			st.InstanceID, jTag, st.State, st.AppPID, url, st.CPUTotalPercent, counts)
	}
}

func cmdJDKs(rawArgs []string) {
	fs := flag.NewFlagSet("jdks", flag.ExitOnError)
	refresh := fs.Bool("refresh", false, "Force rescan all JDK installations")
	jsonOut := fs.Bool("json", false, "JSON output")
	_ = fs.Parse(rawArgs)

	list := DiscoverAllJDKs(*refresh)
	if *jsonOut {
		b, _ := json.MarshalIndent(list, "", "  ")
		fmt.Println(string(b))
		return
	}
	if len(list) == 0 {
		fmt.Println("[jdev] No JDK installations found.")
		os.Exit(1)
	}
	fmt.Printf("%-7s %-16s %-18s %s\n", "MAJOR", "VERSION", "ENHANCED_HOTSWAP", "JAVA_HOME")
	for _, j := range list {
		enh := "no"
		if j.EnhancedHotSwap {
			enh = "yes (" + j.EnhancedVMOption + ")"
		}
		fmt.Printf("Java %-2d %-16s %-18s %s\n", j.Major, j.VersionRaw, enh, j.Home)
	}
}

func cmdStatus(rawArgs []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	sel := bindSelectorFlags(fs)
	_ = fs.Parse(rawArgs)

	rootDir := resolveRootDir(sel.rootDir)
	targets, err := ResolveTargetInstances(rootDir, sel.ctlPort, sel.name, sel.target, sel.all, sel.global)
	if err != nil || len(targets) == 0 {
		if sel.jsonOut {
			b, _ := json.MarshalIndent(map[string]any{
				"state":   "STOPPED",
				"ready":   false,
				"rootDir": rootDir,
			}, "", "  ")
			fmt.Println(string(b))
		} else if err != nil {
			fmt.Printf("[jdev] %v\n", err)
		} else {
			fmt.Printf("[jdev] STOPPED (workspace: %s)\n", rootDir)
		}
		os.Exit(2)
	}

	var statuses []SupervisorStatus
	hasFailed := false
	for _, t := range targets {
		st, fetchErr := fetchStatus(t.ControlPort)
		if fetchErr != nil {
			continue
		}
		if st.State == StateBuildFailed || st.State == StateCrashed {
			hasFailed = true
		}
		statuses = append(statuses, st)
	}
	if len(statuses) == 0 {
		os.Exit(2)
	}

	if len(statuses) == 1 {
		outputStatus(statuses[0], sel.jsonOut)
	} else if sel.jsonOut {
		b, _ := json.MarshalIndent(statuses, "", "  ")
		fmt.Println(string(b))
	} else {
		for i, st := range statuses {
			if i > 0 {
				fmt.Println()
			}
			outputStatus(st, false)
		}
	}
	if hasFailed {
		os.Exit(1)
	}
}

func requireActionTargets(rootDir string, sel *selectorFlags, action string) []RegistryEntry {
	targets, err := ResolveTargetInstances(rootDir, sel.ctlPort, sel.name, sel.target, sel.all, sel.global)
	if err != nil {
		fatalMsg(sel.jsonOut, "%v", err)
	}
	if len(targets) == 0 {
		fatalMsg(sel.jsonOut, "no running jdev instance found in %s", rootDir)
	}
	if len(targets) > 1 && !sel.all && sel.name == "" && sel.target == "" && sel.ctlPort == 0 {
		var names []string
		for _, t := range targets {
			names = append(names, fmt.Sprintf("%s(Java %d, :%d)", t.InstanceName, t.JavaMajor, t.AppPort))
		}
		fatalMsg(sel.jsonOut, "%d parallel instances are running in this workspace %v; pass --name <instance> or --all to %s",
			len(targets), names, action)
	}
	return targets
}

func cmdWait(rawArgs []string) {
	fs := flag.NewFlagSet("wait", flag.ExitOnError)
	sel := bindSelectorFlags(fs)
	timeout := fs.Duration("timeout", 120*time.Second, "Wait timeout")
	_ = fs.Parse(rawArgs)

	rootDir := resolveRootDir(sel.rootDir)
	targets := requireActionTargets(rootDir, sel, "wait")

	results := make([]SupervisorStatus, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, entry RegistryEntry) {
			defer wg.Done()
			results[idx], errs[idx] = callControlPostStatus(entry.ControlPort, fmt.Sprintf("/api/wait?timeout=%s", *timeout), *timeout+5*time.Second)
		}(i, t)
	}
	wg.Wait()

	failed := false
	for i := range results {
		if errs[i] != nil || results[i].State != StateReady {
			failed = true
		}
	}
	if len(results) == 1 {
		outputStatus(results[0], sel.jsonOut)
	} else if sel.jsonOut {
		b, _ := json.MarshalIndent(results, "", "  ")
		fmt.Println(string(b))
	} else {
		for _, st := range results {
			outputStatus(st, false)
		}
	}
	if failed {
		os.Exit(1)
	}
}

func cmdReload(forceRestart bool, rawArgs []string) {
	name := "reload"
	endpoint := "/api/reload"
	if forceRestart {
		name = "restart"
		endpoint = "/api/restart"
	}
	fs := flag.NewFlagSet(name, flag.ExitOnError)
	sel := bindSelectorFlags(fs)
	timeout := fs.Duration("timeout", 120*time.Second, "Reload timeout")
	noWait := fs.Bool("no-wait", false, "Do not wait for completion")
	_ = fs.Parse(rawArgs)

	rootDir := resolveRootDir(sel.rootDir)
	targets := requireActionTargets(rootDir, sel, name)

	waitFlag := "true"
	if *noWait {
		waitFlag = "false"
	}

	results := make([]SupervisorStatus, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, entry RegistryEntry) {
			defer wg.Done()
			results[idx], errs[idx] = callControlPostStatus(entry.ControlPort, fmt.Sprintf("%s?wait=%s&timeout=%s", endpoint, waitFlag, *timeout), *timeout+5*time.Second)
		}(i, t)
	}
	wg.Wait()

	failed := false
	for i := range results {
		if !*noWait && (errs[i] != nil || results[i].State != StateReady) {
			failed = true
		}
	}
	if len(results) == 1 {
		outputStatus(results[0], sel.jsonOut)
	} else if sel.jsonOut {
		b, _ := json.MarshalIndent(results, "", "  ")
		fmt.Println(string(b))
	} else {
		for _, st := range results {
			outputStatus(st, false)
		}
	}
	if failed {
		os.Exit(1)
	}
}

func cmdLogs(rawArgs []string) {
	fs := flag.NewFlagSet("logs", flag.ExitOnError)
	sel := bindSelectorFlags(fs)
	lines := fs.Int("lines", 120, "Number of lines")
	sinceReload := fs.Bool("since-reload", false, "Only show logs from current reload generation")
	errorsOnly := fs.Bool("errors", false, "Only show WARN/ERROR/Exception/Watchdog lines")
	follow := fs.Bool("follow", false, "Follow live logs")
	_ = fs.Parse(rawArgs)

	rootDir := resolveRootDir(sel.rootDir)
	targets := requireActionTargets(rootDir, sel, "logs")
	ctlPort := targets[0].ControlPort

	var lastSeq int64
	client := &http.Client{Timeout: 5 * time.Second}

	for {
		url := fmt.Sprintf("http://127.0.0.1:%d/api/logs?lines=%d&sinceReload=%v&errorsOnly=%v",
			ctlPort, *lines, *sinceReload, *errorsOnly)
		resp, err := client.Get(url)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[jdev] cannot reach supervisor on 127.0.0.1:%d: %v\n", ctlPort, err)
			os.Exit(1)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		var payload struct {
			Entries []LogEntry `json:"entries"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			fmt.Fprintf(os.Stderr, "[jdev] invalid logs response: %v\n", err)
			os.Exit(1)
		}
		for _, e := range payload.Entries {
			if e.Seq > lastSeq {
				fmt.Printf("%s [G%d] %s\n", e.Time, e.Generation, e.Line)
				lastSeq = e.Seq
			}
		}
		if !*follow {
			return
		}
		time.Sleep(400 * time.Millisecond)
	}
}

func cmdStop(rawArgs []string) {
	fs := flag.NewFlagSet("stop", flag.ExitOnError)
	sel := bindSelectorFlags(fs)
	_ = fs.Parse(rawArgs)

	rootDir := resolveRootDir(sel.rootDir)
	targets, err := ResolveTargetInstances(rootDir, sel.ctlPort, sel.name, sel.target, sel.all, sel.global)
	if err != nil || len(targets) == 0 {
		if sel.jsonOut {
			fmt.Println(`{"stopped": true, "alreadyStopped": true}`)
		} else {
			fmt.Println("[jdev] Already stopped.")
		}
		return
	}
	if len(targets) > 1 && !sel.all && sel.name == "" && sel.target == "" && sel.ctlPort == 0 {
		var names []string
		for _, t := range targets {
			names = append(names, t.InstanceName)
		}
		fatalMsg(sel.jsonOut, "%d parallel instances are running (%v); pass --name <instance> or --all to stop", len(targets), names)
	}

	var wg sync.WaitGroup
	var stoppedIDs []string
	var mu sync.Mutex

	for _, entry := range targets {
		wg.Add(1)
		go func(t RegistryEntry) {
			defer wg.Done()
			client := &http.Client{Timeout: 5 * time.Second}
			resp, postErr := client.Post(fmt.Sprintf("http://127.0.0.1:%d/api/stop", t.ControlPort), "application/json", nil)
			if postErr == nil {
				resp.Body.Close()
			}
			deadline := time.Now().Add(25 * time.Second)
			for time.Now().Before(deadline) {
				if !isTCPPortOpen("127.0.0.1", t.ControlPort, 200*time.Millisecond) &&
					(t.SupervisorPID <= 0 || !IsProcessAlive(t.SupervisorPID)) {
					break
				}
				time.Sleep(250 * time.Millisecond)
			}
			if t.RootDir != "" && t.InstanceName != "" {
				RemoveRegistryEntry(t.RootDir, t.InstanceName, t.SupervisorPID)
			}
			mu.Lock()
			stoppedIDs = append(stoppedIDs, explicitNameOr(t.InstanceID, t.InstanceName))
			mu.Unlock()
		}(entry)
	}
	wg.Wait()

	if sel.jsonOut {
		b, _ := json.MarshalIndent(map[string]any{"stopped": true, "instances": stoppedIDs}, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Printf("[jdev] Gracefully stopped %v.\n", stoppedIDs)
	}
}

func cmdWarmup(rawArgs []string) {
	fs := flag.NewFlagSet("warmup", flag.ExitOnError)
	rootFlag := fs.String("root", "", "Workspace root directory")
	jdkFlag := fs.String("jdk", "", "Explicit JDK home path")
	javaVerFlag := fs.Int("java-version", 0, "Target Java major version override")
	modFlag := fs.String("module", "", "Runnable Maven module override")
	mainFlag := fs.String("main-class", "", "Main class override")
	refresh := fs.Bool("refresh", false, "Force re-resolve Maven dependency classpath")
	jsonOut := fs.Bool("json", false, "JSON output")
	_ = fs.Parse(rawArgs)

	start := time.Now()
	rootDir := resolveRootDir(*rootFlag)
	devDir := filepath.Join(rootDir, ".jdev")

	layout, err := DiscoverProjectLayout(rootDir, *modFlag, *mainFlag)
	if err != nil {
		fatalMsg(*jsonOut, "%v", err)
	}
	reqMajor := layout.TargetJDKMajor
	strictMajor := layout.StrictJDKMajor
	if *javaVerFlag > 0 {
		reqMajor = *javaVerFlag
		strictMajor = true
	}

	jdkInfo, err := ResolveJDKHome(*jdkFlag, reqMajor, strictMajor)
	if err != nil {
		fatalMsg(*jsonOut, "%v", err)
	}
	mvnExe, err := ResolveMavenExecutable(rootDir)
	if err != nil {
		fatalMsg(*jsonOut, "%v", err)
	}
	agentJar, err := EnsureAgentJar(jdkInfo.Home, jdkInfo.Major, devDir)
	if err != nil {
		fatalMsg(*jsonOut, "%v", err)
	}
	cp, err := ResolveRuntimeClasspath(layout, devDir, jdkInfo, mvnExe, *refresh)
	if err != nil {
		fatalMsg(*jsonOut, "%v", err)
	}

	if *jsonOut {
		b, _ := json.MarshalIndent(map[string]any{
			"ok":               true,
			"project":          layout,
			"jdk":              jdkInfo,
			"nacosIp":          DetectPhysicalLANIP(),
			"agentJar":         agentJar,
			"classpathEntries": len(cp),
			"durationMs":       time.Since(start).Milliseconds(),
		}, "", "  ")
		fmt.Println(string(b))
		return
	}
	fmt.Printf("[jdev] Warmup ready in %s:\n  Project=%s Modules=%v (entry=%s, main=%s)\n  JDK=Java %s (%s, enhancedHotSwap=%v)\n  Classpath=%d entries (%d target/classes + %d jars), DefaultPort=%d%s, NacosIP=%s\n",
		formatDurationShort(time.Since(start)),
		layout.ProjectName, layout.Modules, layout.EntryModule, layout.MainClass,
		jdkInfo.VersionRaw, jdkInfo.Home, jdkInfo.EnhancedHotSwap,
		len(cp), len(layout.Modules), len(cp)-len(layout.Modules),
		layout.DefaultPort, layout.ContextPath, DetectPhysicalLANIP())
}

func fetchStatus(ctlPort int) (SupervisorStatus, error) {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/api/status", ctlPort))
	if err != nil {
		return SupervisorStatus{}, err
	}
	defer resp.Body.Close()
	var st SupervisorStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return SupervisorStatus{}, err
	}
	return st, nil
}

func callControlPostStatus(ctlPort int, path string, timeout time.Duration) (SupervisorStatus, error) {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Post(fmt.Sprintf("http://127.0.0.1:%d%s", ctlPort, path), "application/json", nil)
	if err != nil {
		return SupervisorStatus{}, err
	}
	defer resp.Body.Close()
	var st SupervisorStatus
	_ = json.NewDecoder(resp.Body).Decode(&st)
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("status %d (%s)", resp.StatusCode, st.State)
	}
	return st, nil
}

func outputStatus(st SupervisorStatus, asJSON bool) {
	if asJSON {
		b, _ := json.MarshalIndent(st, "", "  ")
		fmt.Println(string(b))
		return
	}
	fmt.Printf("[jdev:%s] ID=%s State=%s Ready=%v AppPID=%d Java=%s(enh=%v) URL=http://127.0.0.1:%d%s Gen=%d Uptime=%s CPU=%.1f%%\n",
		st.InstanceName, st.InstanceID, st.State, st.Ready, st.AppPID, st.JavaVersion, st.EnhancedHotSwap, st.Port, st.ContextPath, st.Generation, st.Uptime, st.CPUTotalPercent)
	if st.LastReloadType != "" {
		fmt.Printf("          LastReload=%s (%dms) — %s | HotSwaps=%d Restarts=%d WatchdogRestarts=%d\n",
			st.LastReloadType, st.LastReloadDurationMs, st.LastReloadReason,
			st.HotSwapCount, st.GracefulRestartCount, st.WatchdogRestartCount)
	}
	if len(st.LastChangedFiles) > 0 {
		fmt.Printf("          ChangedFiles=%v\n", limitStrings(st.LastChangedFiles, 6))
	}
	if st.LastWatchdogTrigger != "" {
		fmt.Printf("          LastWatchdog=%s at %s (%s)\n", st.LastWatchdogTrigger, st.LastWatchdogAt, st.LastWatchdogDumpPath)
	}
	if st.LastError != "" {
		fmt.Printf("          Error:\n%s\n", st.LastError)
	}
}

func fatalMsg(asJSON bool, format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if asJSON {
		b, _ := json.MarshalIndent(map[string]any{
			"state": "ERROR",
			"ready": false,
			"error": msg,
		}, "", "  ")
		fmt.Println(string(b))
	} else {
		fmt.Fprintf(os.Stderr, "[jdev] ERROR: %s\n", msg)
	}
	os.Exit(1)
}

func stopExistingJavaOnPort(port int, timeout time.Duration) error {
	pid := findListeningPIDOnPort(port)
	if pid <= 0 {
		return nil
	}
	if !isJavaProcess(pid) {
		return fmt.Errorf("port %d is held by non-java PID %d; refusing to stop it automatically", port, pid)
	}
	fmt.Printf("[jdev] Sending graceful stop signal to existing Java process (PID=%d) on port %d...\n", pid, port)
	_ = SendGracefulStopSignal(pid)

	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if !isTCPPortOpen("127.0.0.1", port, 200*time.Millisecond) && !IsProcessAlive(pid) {
			fmt.Printf("[jdev] Existing Java process (PID=%d) exited cleanly.\n", pid)
			return nil
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("existing Java process (PID=%d) on port %d is still running after %s", pid, port, timeout)
}

func copyExecutable(src, dst string) error {
	if normalizePathKey(src) == normalizePathKey(dst) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmpDst := fmt.Sprintf("%s.tmp.%d", dst, os.Getpid())
	out, err := os.OpenFile(tmpDst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(tmpDst)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmpDst)
		return closeErr
	}
	_ = os.Chmod(tmpDst, 0o755)
	if err := os.Rename(tmpDst, dst); err != nil {
		_ = os.Remove(tmpDst)
		return err
	}
	return nil
}
