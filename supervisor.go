package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type AppState string

const (
	StateInit        AppState = "INIT"
	StateCompiling   AppState = "COMPILING"
	StateStarting    AppState = "STARTING"
	StateReady       AppState = "READY"
	StateReloading   AppState = "RELOADING"
	StateRestarting  AppState = "RESTARTING"
	StateBuildFailed AppState = "BUILD_FAILED"
	StateCrashed     AppState = "CRASHED"
	StateStopping    AppState = "STOPPING"
	StateStopped     AppState = "STOPPED"
)

type SupervisorConfig struct {
	RootDir           string
	DevDir            string
	InstanceName      string // Optional explicit instance name (defaults to entry module or "default")
	JDKHome           string
	JavaVersion       int // Optional explicit Java major version override (8, 11, 17, 21, 25...)
	EntryModule       string
	MainClass         string
	AppPort           int
	ExplicitPort      bool
	AutoPort          bool // Allocate a free local HTTP port automatically
	NoNacosRegister   bool // Disable Nacos service discovery registration for isolated/canary instances
	ContextPath       string
	ExplicitCtxPath   bool
	ControlPort       int // 0 = auto-allocate conflict-free loopback port
	AppArgs           []string
	ExtraJVMArgs      []string
	ExtraClasspath    []string
	SkipMaven         bool
	WatchPollInterval time.Duration
	DebounceWindow    time.Duration
	ShutdownTimeout     time.Duration
	StartupTimeout      time.Duration
	StartupRetryCount   int           // Transient startup failure retries (0 = default 2, <0 = disabled)
	StartupRetryBackoff time.Duration // Base backoff between transient startup retries (default 3s)
	ForegroundEcho      bool
	Watchdog            WatchdogConfig
}

type LogEntry struct {
	Seq        int64  `json:"seq"`
	Generation int64  `json:"generation"`
	Time       string `json:"time"`
	Source     string `json:"source"`
	Line       string `json:"line"`
}

type SupervisorStatus struct {
	InstanceID           string   `json:"instanceId"`
	ProjectName          string   `json:"projectName"`
	InstanceName         string   `json:"instanceName"`
	RootDir              string   `json:"rootDir"`
	State                AppState `json:"state"`
	Ready                bool     `json:"ready"`
	SupervisorPID        int      `json:"supervisorPid"`
	AppPID               int      `json:"appPid"`
	EntryModule          string   `json:"entryModule,omitempty"`
	MainClass            string   `json:"mainClass"`
	Modules              []string `json:"modules,omitempty"`
	Port                 int      `json:"port"`
	ContextPath          string   `json:"contextPath"`
	ControlPort          int      `json:"controlPort"`
	NacosIP              string   `json:"nacosIp,omitempty"`
	JDKHome              string   `json:"jdkHome"`
	JavaMajor            int      `json:"javaMajor"`
	JavaVersion          string   `json:"javaVersion"`
	EnhancedHotSwap      bool     `json:"enhancedHotSwap"`
	Uptime               string   `json:"uptime,omitempty"`
	Generation           int64    `json:"generation"`
	PendingChanges       int      `json:"pendingChanges"`
	LastReloadType       string   `json:"lastReloadType,omitempty"`
	LastReloadReason     string   `json:"lastReloadReason,omitempty"`
	LastReloadAt         string   `json:"lastReloadAt,omitempty"`
	LastReloadDurationMs int64    `json:"lastReloadDurationMs,omitempty"`
	HotSwapCount         int      `json:"hotSwapCount"`
	GracefulRestartCount int      `json:"gracefulRestartCount"`
	WatchdogRestartCount int      `json:"watchdogRestartCount"`
	LastWatchdogTrigger  string   `json:"lastWatchdogTrigger,omitempty"`
	LastWatchdogReason   string   `json:"lastWatchdogReason,omitempty"`
	LastWatchdogAt       string   `json:"lastWatchdogAt,omitempty"`
	LastWatchdogDumpPath string   `json:"lastWatchdogDumpPath,omitempty"`
	CPUTotalPercent      float64  `json:"cpuTotalPercent"`
	CPUCorePercent       float64  `json:"cpuCorePercent"`
	LastChangedFiles     []string `json:"lastChangedFiles,omitempty"`
	LastError            string   `json:"lastError,omitempty"`
	AppLogPath           string   `json:"appLogPath"`
}

type reloadRequest struct {
	forceRestart  bool
	forceCompile  bool
	reason        string
	watchdogCause *WatchdogDecision
	batch         ChangeBatch
	doneCh        chan error
}

type Supervisor struct {
	cfg          SupervisorConfig
	layout       *ProjectLayout
	jdkInfo      *JDKInfo
	instanceName string
	instanceID   string
	instanceDir  string
	supervisorAt time.Time
	mvnExe       string
	agentJar     string
	nacosIP      string

	job      *ProcessJob
	watcher  *WorkspaceWatcher
	watchdog *CPUWatchdog

	mu                   sync.Mutex
	cond                 *sync.Cond
	state                AppState
	generation           int64
	appCmd               *exec.Cmd
	appPID               int
	appStartedAt         time.Time
	appReadyAt           time.Time
	startupFailedAt      time.Time
	appBannerSeen        bool
	containerPortSeen    bool
	httpProbeStreak      int
	appExitCh            chan error
	intentionalStop      bool
	agentClient          *AgentClient
	agentPortFile        string
	loadedClasses        map[string]*ClassMetadata
	thirdPartyJars       []string
	stagedClassDirs      []string
	pendingBatch         ChangeBatch
	debounceDue          time.Time
	busy                 bool
	activeReqs           int
	lastReloadType       string
	lastReloadReason     string
	lastReloadAt         time.Time
	lastReloadDurationMs int64
	hotSwapCount         int
	gracefulRestartCount int
	watchdogRestartCount int
	lastWatchdogTrigger  string
	lastWatchdogReason   string
	lastWatchdogAt       time.Time
	lastWatchdogDumpPath string
	latestCPU            CPUSample
	lastChangedFiles     []string
	lastError            string

	logMu      sync.Mutex
	logRing    []LogEntry
	logMax     int
	logSeq     int64
	logFile    *os.File
	appLogPath string

	reqCh      chan reloadRequest
	flushCh    chan struct{}
	stopOnce   sync.Once
	stopCh     chan struct{}
	httpServer *http.Server
}

var (
	bannerURLRegex        = regexp.MustCompile(`http://localhost:(\d+)(/\S*)?`)
	containerStartedRegex = regexp.MustCompile(`(?:Tomcat|Undertow|Jetty|Netty)\s+started\s+on\s+port(?:\(s\))?:?\s+(\d+)(?:[^\n]*?context\s+path\s+'([^']*)')?`)
	startedAppLineRegex   = regexp.MustCompile(`Started\s+[A-Za-z0-9_.$]+\s+in\s+[0-9.,]+\s+second`)
	springBootJarRegex    = regexp.MustCompile(`^spring-boot-(\d+)\.(\d+)\.`)
)

func allocateFreeLocalPort() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port, nil
}

func NewSupervisor(cfg SupervisorConfig) (*Supervisor, error) {
	if cfg.RootDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		cfg.RootDir = wd
	}
	cfg.RootDir = filepath.Clean(cfg.RootDir)
	if cfg.DevDir == "" {
		cfg.DevDir = filepath.Join(cfg.RootDir, ".jdev")
	}
	_ = EnsureJdevDir(cfg.DevDir)
	if cfg.WatchPollInterval <= 0 {
		cfg.WatchPollInterval = 400 * time.Millisecond
	}
	if cfg.DebounceWindow <= 0 {
		cfg.DebounceWindow = 750 * time.Millisecond
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = 20 * time.Second
	}
	if cfg.StartupTimeout <= 0 {
		cfg.StartupTimeout = 120 * time.Second
	}

	var layout *ProjectLayout
	if cfg.SkipMaven {
		basePkg := ""
		if dot := strings.LastIndexByte(cfg.MainClass, '.'); dot > 0 {
			basePkg = cfg.MainClass[:dot]
		}
		projName := filepath.Base(cfg.RootDir)
		layout = &ProjectLayout{
			RootDir:     cfg.RootDir,
			ProjectName: projName,
			Modules:     []string{"."},
			EntryModule: ".",
			MainClass:   cfg.MainClass,
			BasePackage: basePkg,
			DefaultPort: cfg.AppPort,
			ContextPath: cfg.ContextPath,
		}
	} else {
		var err error
		layout, err = DiscoverProjectLayout(cfg.RootDir, cfg.EntryModule, cfg.MainClass)
		if err != nil {
			return nil, err
		}
		if layout.MainClass == "" {
			return nil, fmt.Errorf("could not auto-discover mainClass from pom.xml or @SpringBootApplication (pass --main-class)")
		}
		cfg.MainClass = layout.MainClass
		cfg.EntryModule = layout.EntryModule
		if !cfg.AutoPort && !cfg.ExplicitPort && cfg.AppPort <= 0 {
			if layout.DefaultPort > 0 {
				cfg.AppPort = layout.DefaultPort
			} else {
				cfg.AppPort = 8080
			}
		}
		if !cfg.ExplicitCtxPath && cfg.ContextPath == "" {
			cfg.ContextPath = layout.ContextPath
		}
	}

	if cfg.AutoPort || (cfg.ExplicitPort && cfg.AppPort == 0) {
		p, err := allocateFreeLocalPort()
		if err != nil {
			return nil, fmt.Errorf("allocate auto port: %w", err)
		}
		cfg.AppPort = p
		cfg.ExplicitPort = true
	}

	reqMajor := layout.TargetJDKMajor
	strictMajor := layout.StrictJDKMajor
	if cfg.JavaVersion > 0 {
		reqMajor = cfg.JavaVersion
		strictMajor = true
	}

	jdkInfo, err := ResolveJDKHome(cfg.JDKHome, reqMajor, strictMajor)
	if err != nil {
		return nil, err
	}
	cfg.JDKHome = jdkInfo.Home

	var mvnExe string
	if !cfg.SkipMaven {
		mvnExe, err = ResolveMavenExecutable(cfg.RootDir)
		if err != nil {
			return nil, err
		}
	}

	instName := NormalizeInstanceName(cfg.InstanceName, layout.EntryModule)
	instDir := InstanceDir(cfg.RootDir, instName)
	wHash := WorkspaceHash(cfg.RootDir)
	instID := fmt.Sprintf("%s@%s:%s", layout.ProjectName, wHash, instName)

	logDir := filepath.Join(instDir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return nil, err
	}
	appLogPath := filepath.Join(logDir, "app.log")
	lf, err := os.OpenFile(appLogPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, err
	}

	agentJar, err := EnsureAgentJar(jdkInfo.Home, jdkInfo.Major, cfg.DevDir)
	if err != nil {
		lf.Close()
		return nil, err
	}

	job, _ := NewKillOnCloseJob()

	s := &Supervisor{
		cfg:           cfg,
		layout:        layout,
		jdkInfo:       jdkInfo,
		instanceName:  instName,
		instanceID:    instID,
		instanceDir:   instDir,
		supervisorAt:  time.Now(),
		mvnExe:        mvnExe,
		agentJar:      agentJar,
		nacosIP:       DetectPhysicalLANIP(),
		job:           job,
		watcher:       NewWorkspaceWatcher(cfg.RootDir, layout.Modules, layout.EntryModule),
		watchdog:      NewCPUWatchdog(cfg.Watchdog, jdkInfo.Home, logDir),
		state:         StateInit,
		loadedClasses: make(map[string]*ClassMetadata),
		logRing:       make([]LogEntry, 0, 2000),
		logMax:        2000,
		logFile:       lf,
		appLogPath:    appLogPath,
		reqCh:         make(chan reloadRequest, 16),
		flushCh:       make(chan struct{}, 4),
		stopCh:        make(chan struct{}),
	}
	s.cond = sync.NewCond(&s.mu)
	return s, nil
}

func (s *Supervisor) Start() error {
	// Reject duplicate supervisor ONLY for the same (workspace, instanceName)
	for _, existing := range ListWorkspaceInstances(s.cfg.RootDir) {
		if strings.EqualFold(existing.InstanceName, s.instanceName) && existing.SupervisorPID != os.Getpid() {
			if isTCPPortOpen("127.0.0.1", existing.ControlPort, 200*time.Millisecond) {
				return fmt.Errorf("instance %q is already running in this workspace (PID=%d, Port=%d, ControlPort=%d); pass --name <other> to run another instance in parallel",
					s.instanceName, existing.SupervisorPID, existing.AppPort, existing.ControlPort)
			}
		}
	}

	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.cfg.ControlPort))
	if err != nil {
		return fmt.Errorf("bind control port 127.0.0.1:%d failed: %w", s.cfg.ControlPort, err)
	}
	s.cfg.ControlPort = ln.Addr().(*net.TCPAddr).Port

	if s.cfg.AppPort > 0 && isTCPPortOpen("127.0.0.1", s.cfg.AppPort, 250*time.Millisecond) {
		ln.Close()
		return fmt.Errorf("application port %d is already in use (pass --auto-port or --port <N> to run in parallel, or --replace to take over)", s.cfg.AppPort)
	}

	s.syncRegistry()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", s.httpStatus)
	mux.HandleFunc("/api/wait", s.httpWait)
	mux.HandleFunc("/api/reload", s.httpReload)
	mux.HandleFunc("/api/restart", s.httpRestart)
	mux.HandleFunc("/api/logs", s.httpLogs)
	mux.HandleFunc("/api/stop", s.httpStop)

	s.httpServer = &http.Server{Handler: mux}
	go func() {
		_ = s.httpServer.Serve(ln)
	}()

	s.logSupervisor("Instance %s listening on ctl=127.0.0.1:%d (Java %s [%s], EnhancedHotSwap=%v, Entry=%s -> %s, Port=%d, NacosIP=%s)",
		s.instanceID, s.cfg.ControlPort, s.jdkInfo.VersionRaw, s.jdkInfo.Home, s.jdkInfo.EnhancedHotSwap,
		s.layout.EntryModule, s.cfg.MainClass, s.cfg.AppPort, s.nacosIP)

	go s.workerLoop()
	go s.watchLoop()
	go s.watchdogLoop()

	s.enqueueReload(reloadRequest{
		forceRestart: true,
		forceCompile: !s.cfg.SkipMaven,
		reason:       "Initial startup",
	})
	return nil
}

func (s *Supervisor) syncRegistry() {
	s.mu.Lock()
	entry := RegistryEntry{
		InstanceID:      s.instanceID,
		WorkspaceHash:   WorkspaceHash(s.cfg.RootDir),
		ProjectName:     s.layout.ProjectName,
		InstanceName:    s.instanceName,
		RootDir:         s.cfg.RootDir,
		EntryModule:     s.layout.EntryModule,
		MainClass:       s.cfg.MainClass,
		SupervisorPID:   os.Getpid(),
		AppPID:          s.appPID,
		ControlPort:     s.cfg.ControlPort,
		AppPort:         s.cfg.AppPort,
		ContextPath:     s.cleanContextPathLocked(),
		JavaMajor:       s.jdkInfo.Major,
		JavaVersion:     s.jdkInfo.VersionRaw,
		JDKHome:         s.jdkInfo.Home,
		EnhancedHotSwap: s.jdkInfo.EnhancedHotSwap,
		State:           string(s.state),
		StartedAt:       s.supervisorAt.Format(time.RFC3339),
	}
	s.mu.Unlock()
	_ = WriteRegistryEntry(entry)
}

func (s *Supervisor) enqueueReload(req reloadRequest) bool {
	s.mu.Lock()
	if s.state == StateStopping || s.state == StateStopped {
		s.mu.Unlock()
		return false
	}
	s.activeReqs++
	s.cond.Broadcast()
	s.mu.Unlock()

	select {
	case s.reqCh <- req:
		return true
	case <-s.stopCh:
		s.mu.Lock()
		s.activeReqs--
		s.cond.Broadcast()
		s.mu.Unlock()
		return false
	}
}

func (s *Supervisor) WaitStopped() {
	<-s.stopCh
}

func (s *Supervisor) Shutdown() {
	s.stopOnce.Do(func() {
		s.mu.Lock()
		s.state = StateStopping
		s.cond.Broadcast()
		s.mu.Unlock()

		s.logSupervisor("Stopping managed JVM gracefully...")
		s.stopJVMGracefully()

		RemoveRegistryEntry(s.cfg.RootDir, s.instanceName, os.Getpid())

		if s.httpServer != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = s.httpServer.Shutdown(ctx)
			cancel()
		}
		if s.job != nil {
			s.job.Close()
		}
		s.mu.Lock()
		s.state = StateStopped
		s.cond.Broadcast()
		s.mu.Unlock()

		s.logMu.Lock()
		if s.logFile != nil {
			_ = s.logFile.Close()
			s.logFile = nil
		}
		s.logMu.Unlock()

		close(s.stopCh)
	})
}

func (s *Supervisor) setState(st AppState, errMsg string) {
	s.mu.Lock()
	s.state = st
	if errMsg != "" {
		s.lastError = errMsg
	} else if st == StateReady {
		s.lastError = ""
	}
	s.cond.Broadcast()
	s.mu.Unlock()
	s.syncRegistry()
}

func (s *Supervisor) watchLoop() {
	ticker := time.NewTicker(s.cfg.WatchPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-s.flushCh:
			s.scanAndFlushIfDue(true)
		case <-ticker.C:
			s.scanAndFlushIfDue(false)
		}
	}
}

func (s *Supervisor) scanAndFlushIfDue(forceFlush bool) {
	diff := s.watcher.DiffAndAdvance()

	s.mu.Lock()
	if !diff.IsEmpty() {
		s.pendingBatch = MergeBatches(s.pendingBatch, diff, s.layout.Modules, s.layout.EntryModule)
		s.debounceDue = time.Now().Add(s.cfg.DebounceWindow)
		s.cond.Broadcast()
	}
	if s.pendingBatch.IsEmpty() || s.busy {
		s.mu.Unlock()
		return
	}
	if !forceFlush && time.Now().Before(s.debounceDue) {
		s.mu.Unlock()
		return
	}
	batch := s.pendingBatch
	s.pendingBatch = ChangeBatch{}
	s.debounceDue = time.Time{}
	s.cond.Broadcast()
	s.mu.Unlock()

	s.enqueueReload(reloadRequest{
		reason: "File change detected",
		batch:  batch,
	})
}

func (s *Supervisor) watchdogLoop() {
	interval := s.cfg.Watchdog.PollInterval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.mu.Lock()
			pid := s.appPID
			ready := s.state == StateReady
			readyAt := s.appReadyAt
			busy := s.busy
			agent := s.agentClient
			s.mu.Unlock()

			if pid <= 0 || busy {
				continue
			}
			sample, decision := s.watchdog.Evaluate(ready, readyAt, agent)
			s.mu.Lock()
			s.latestCPU = sample
			s.mu.Unlock()

			if decision.ShouldRestart {
				s.logSupervisor("[WATCHDOG] %s -> scheduling automatic graceful restart (dump: %s)",
					decision.Reason, decision.DiagnosticDumpPath)
				decCopy := decision
				s.enqueueReload(reloadRequest{
					forceRestart:  true,
					forceCompile:  false,
					reason:        decision.Reason,
					watchdogCause: &decCopy,
				})
			}
		}
	}
}

func (s *Supervisor) workerLoop() {
	for {
		select {
		case <-s.stopCh:
			return
		case req := <-s.reqCh:
			err := s.processReload(req)
			if req.doneCh != nil {
				req.doneCh <- err
			}
		}
	}
}

func (s *Supervisor) processReload(req reloadRequest) error {
	start := time.Now()
	s.mu.Lock()
	s.busy = true
	if !s.pendingBatch.IsEmpty() {
		req.batch = MergeBatches(req.batch, s.pendingBatch, s.layout.Modules, s.layout.EntryModule)
		s.pendingBatch = ChangeBatch{}
		s.debounceDue = time.Time{}
	}
	isInitial := s.lastReloadType == "" && s.appPID == 0
	haveStaged := len(s.stagedClassDirs) > 0
	s.cond.Broadcast()
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		s.busy = false
		if s.activeReqs > 0 {
			s.activeReqs--
		}
		hasPending := !s.pendingBatch.IsEmpty()
		s.cond.Broadcast()
		s.mu.Unlock()
		if hasPending {
			select {
			case s.flushCh <- struct{}{}:
			default:
			}
		}
	}()

	changedList := append([]string{}, req.batch.ChangedFiles...)
	for _, d := range req.batch.DeletedFiles {
		changedList = append(changedList, "deleted:"+d)
	}

	needCompile := req.forceCompile || !req.batch.IsEmpty()

	// 1. Cross-process locked compile + isolated per-instance bytecode staging
	if s.cfg.SkipMaven {
		s.mu.Lock()
		s.stagedClassDirs = append([]string{}, s.cfg.ExtraClasspath...)
		s.mu.Unlock()
	} else if needCompile || !haveStaged {
		if needCompile {
			s.setState(StateCompiling, "")
			s.logSupervisor("Compiling affected modules %v (Java %d, instance=%s)...",
				defaultSlice(req.batch.AffectedModules, []string{s.layout.EntryModule}), s.jdkInfo.Major, s.instanceName)
		}
		staged, errSummary, compErr := CompileAndStageLocked(
			s.layout, s.instanceDir, s.jdkInfo, s.mvnExe,
			req.batch.AffectedModules, req.batch.DeletedFiles, needCompile,
		)
		if compErr != nil {
			s.logSupervisor("[BUILD FAILED]\n%s", errSummary)
			s.mu.Lock()
			if len(changedList) > 0 {
				s.lastChangedFiles = changedList
			}
			s.mu.Unlock()
			s.setState(StateBuildFailed, errSummary)
			return fmt.Errorf("compilation failed:\n%s", errSummary)
		}
		s.mu.Lock()
		s.stagedClassDirs = staged
		s.mu.Unlock()
	}

	// 2. Resolve 3rd-party dependency JARs if initial boot or pom.xml changed
	s.mu.Lock()
	needJars := !s.cfg.SkipMaven && (len(s.thirdPartyJars) == 0 || req.batch.PomChanged)
	s.mu.Unlock()

	if needJars {
		s.logSupervisor("Resolving 3rd-party dependencies for %s (Java %d)...", s.layout.EntryModule, s.jdkInfo.Major)
		jars, err := ResolveThirdPartyJars(s.layout, s.cfg.DevDir, s.jdkInfo, s.mvnExe, req.batch.PomChanged)
		if err != nil {
			s.setState(StateBuildFailed, err.Error())
			return err
		}
		s.mu.Lock()
		s.thirdPartyJars = jars
		s.mu.Unlock()
	}

	// 3. Snapshot isolated class directories for this instance
	s.mu.Lock()
	classDirs := append([]string{}, s.stagedClassDirs...)
	s.mu.Unlock()

	newSnap, err := SnapshotClassDirs(classDirs)
	if err != nil {
		s.setState(StateBuildFailed, err.Error())
		return err
	}

	s.mu.Lock()
	runningAlive := s.appPID > 0 && IsProcessAlive(s.appPID) && s.agentClient != nil
	oldSnap := s.loadedClasses
	agent := s.agentClient
	s.mu.Unlock()

	mustRestart := req.forceRestart || !runningAlive || req.batch.PomChanged || req.batch.ResourceChanged
	restartReason := req.reason
	if !mustRestart {
		if req.batch.PomChanged {
			mustRestart = true
			restartReason = "pom.xml changed"
		} else if req.batch.ResourceChanged {
			mustRestart = true
			restartReason = "resource/config/Mapper XML changed"
		}
	}

	var redefineEntries []AgentRedefineEntry
	if !mustRestart {
		for path, oldMeta := range oldSnap {
			if _, ok := newSnap[path]; !ok {
				mustRestart = true
				restartReason = fmt.Sprintf("class removed: %s", oldMeta.ClassName)
				break
			}
		}
		if !mustRestart {
			for path, newMeta := range newSnap {
				oldMeta, existed := oldSnap[path]
				if !existed {
					if newMeta.IsComponentClass {
						mustRestart = true
						restartReason = fmt.Sprintf("new Spring/Mapper bean added: %s", newMeta.ClassName)
						break
					}
					continue
				}
				if oldMeta.ContentHash == newMeta.ContentHash {
					continue
				}
				if oldMeta.AnnotationHash != newMeta.AnnotationHash {
					mustRestart = true
					restartReason = fmt.Sprintf("annotations/constants changed: %s", newMeta.ClassName)
					break
				}
				if oldMeta.StructuralHash != newMeta.StructuralHash && !s.jdkInfo.EnhancedHotSwap {
					mustRestart = true
					restartReason = fmt.Sprintf("class structure changed: %s", newMeta.ClassName)
					break
				}
				redefineEntries = append(redefineEntries, AgentRedefineEntry{
					ClassName: newMeta.ClassName,
					ClassFile: path,
				})
			}
		}
	}

	if !mustRestart {
		if len(redefineEntries) == 0 {
			s.mu.Lock()
			s.loadedClasses = newSnap
			if len(changedList) > 0 {
				s.lastChangedFiles = changedList
			}
			s.mu.Unlock()
			s.setState(StateReady, "")
			s.logSupervisor("No bytecode changes detected (%s); keeping running JVM.", formatDurationShort(time.Since(start)))
			return nil
		}

		s.setState(StateReloading, "")
		redefined, unloaded, needsRestartWhy, hotswapErr := agent.Redefine(redefineEntries)
		if hotswapErr == nil && needsRestartWhy == "" {
			dur := time.Since(start)
			s.mu.Lock()
			s.generation++
			s.loadedClasses = newSnap
			s.hotSwapCount++
			s.lastReloadType = "HOTSWAP"
			s.lastReloadReason = fmt.Sprintf("HotSwapped %d loaded class(es) (%d unloaded)", redefined, unloaded)
			s.lastReloadAt = time.Now()
			s.lastReloadDurationMs = dur.Milliseconds()
			if len(changedList) > 0 {
				s.lastChangedFiles = changedList
			}
			s.mu.Unlock()
			s.setState(StateReady, "")
			s.logSupervisor("[HOTSWAP OK] Redefined %d class(es) (%d unloaded) in %s (zero downtime)",
				redefined, unloaded, formatDurationShort(dur))
			return nil
		}

		if needsRestartWhy != "" {
			restartReason = "HotSwap fallback (" + needsRestartWhy + ")"
		} else if hotswapErr != nil {
			restartReason = "HotSwap agent error (" + hotswapErr.Error() + ")"
		}
		s.logSupervisor("%s -> falling back to graceful restart...", restartReason)
	}

	if isInitial {
		s.setState(StateStarting, "")
	} else {
		s.setState(StateRestarting, "")
	}

	if err := s.restartJVMWithRetry(newSnap, req.watchdogCause != nil); err != nil {
		s.setState(StateCrashed, err.Error())
		return err
	}

	dur := time.Since(start)
	s.mu.Lock()
	if isInitial {
		s.lastReloadType = "INITIAL_START"
	} else if req.watchdogCause != nil {
		s.lastReloadType = "WATCHDOG_RESTART"
		s.watchdogRestartCount++
		s.lastWatchdogTrigger = req.watchdogCause.TriggerType
		s.lastWatchdogReason = req.watchdogCause.Reason
		s.lastWatchdogAt = time.Now()
		s.lastWatchdogDumpPath = req.watchdogCause.DiagnosticDumpPath
	} else {
		s.lastReloadType = "GRACEFUL_RESTART"
		s.gracefulRestartCount++
	}
	s.lastReloadReason = restartReason
	s.lastReloadAt = time.Now()
	s.lastReloadDurationMs = dur.Milliseconds()
	if len(changedList) > 0 {
		s.lastChangedFiles = changedList
	}
	readyPID := s.appPID
	readyMode := s.lastReloadType
	readyPort := s.cfg.AppPort
	s.mu.Unlock()

	s.setState(StateReady, "")
	s.logSupervisor("[READY] %s ready on http://127.0.0.1:%d%s (PID=%d, Java=%s, mode=%s, took=%s)",
		s.instanceID, readyPort, s.normalizeContextPath(), readyPID, s.jdkInfo.VersionRaw, readyMode, formatDurationShort(dur))
	return nil
}

func (s *Supervisor) restartJVMWithRetry(classSnap map[string]*ClassMetadata, isWatchdog bool) error {
	maxRetries := s.cfg.StartupRetryCount
	if maxRetries == 0 {
		maxRetries = 2
	} else if maxRetries < 0 {
		maxRetries = 0
	}
	baseBackoff := s.cfg.StartupRetryBackoff
	if baseBackoff <= 0 {
		baseBackoff = 3 * time.Second
	}

	for attempt := 0; ; attempt++ {
		err := s.restartJVM(classSnap)
		if err == nil {
			return nil
		}

		s.mu.Lock()
		gen := s.generation
		s.mu.Unlock()
		genLogs := s.generationLogs(gen)

		// Always terminate any lingering/wedged failed JVM process (e.g. non-daemon threads after Spring boot failure)
		s.stopJVMGracefully()

		select {
		case <-s.stopCh:
			return err
		default:
		}

		transient, cause := classifyTransientStartupFailure(err, genLogs, isWatchdog)
		if !transient || attempt >= maxRetries {
			return err
		}

		delay := baseBackoff * time.Duration(attempt+1)
		s.logSupervisor("[RETRY] Transient startup failure (%s, retry %d/%d): %v -> retrying in %s...",
			cause, attempt+1, maxRetries, err, formatDurationShort(delay))

		timer := time.NewTimer(delay)
		select {
		case <-s.stopCh:
			timer.Stop()
			return fmt.Errorf("supervisor stopping")
		case <-timer.C:
		}
	}
}

func classifyTransientStartupFailure(err error, genLogs []string, isWatchdog bool) (bool, string) {
	patterns := []struct {
		needle string
		label  string
	}{
		{"unable to establish loopback connection", "windows loopback pipe refused"},
		{"permission denied: connect", "loopback socket permission denied"},
		{"failed to open a new selector", "nio selector creation failed"},
		{"address already in use", "port transiently in use"},
		{"was already in use", "port transiently in use"},
	}
	checkText := func(text string) (bool, string) {
		lower := strings.ToLower(text)
		for _, p := range patterns {
			if strings.Contains(lower, p.needle) {
				return true, p.label
			}
		}
		return false, ""
	}
	if err != nil {
		if ok, label := checkText(err.Error()); ok {
			return true, label
		}
	}
	for _, line := range genLogs {
		if ok, label := checkText(line); ok {
			return true, label
		}
	}
	if isWatchdog && err != nil && strings.Contains(strings.ToLower(err.Error()), "startup timed out") {
		return true, "watchdog restart startup timed out"
	}
	return false, ""
}

func (s *Supervisor) generationLogs(gen int64) []string {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	var lines []string
	for _, e := range s.logRing {
		if e.Generation == gen {
			lines = append(lines, e.Line)
		}
	}
	return lines
}

func (s *Supervisor) restartJVM(classSnap map[string]*ClassMetadata) error {
	if !s.cfg.SkipMaven && s.cfg.MainClass != "" {
		s.mu.Lock()
		staged := append([]string{}, s.stagedClassDirs...)
		s.mu.Unlock()
		if !mainClassExistsInDirs(s.cfg.MainClass, staged) {
			return fmt.Errorf("main class %s not found in staged class directories; refusing to restart JVM", s.cfg.MainClass)
		}
	}

	s.stopJVMGracefully()

	token := randomTokenHex(12)
	portFile := filepath.Join(s.instanceDir, fmt.Sprintf("agent-port-%d.txt", time.Now().UnixNano()))
	_ = os.Remove(portFile)

	s.mu.Lock()
	var cpList []string
	cpList = append(cpList, s.stagedClassDirs...)
	if !s.cfg.SkipMaven {
		cpList = append(cpList, s.thirdPartyJars...)
		cpList = append(cpList, s.cfg.ExtraClasspath...)
	}
	s.generation++
	gen := s.generation
	s.mu.Unlock()

	cpJoined := strings.Join(cpList, string(os.PathListSeparator))
	var argFileToClean string

	javaExe := jdkToolPath(s.jdkInfo.Home, "java")
	var jvmArgs []string
	if s.jdkInfo.EnhancedHotSwap && s.jdkInfo.EnhancedVMOption != "" {
		jvmArgs = append(jvmArgs, s.jdkInfo.EnhancedVMOption)
	}
	if s.jdkInfo.Major <= 12 {
		jvmArgs = append(jvmArgs, "-Xverify:none")
	}
	jvmArgs = append(jvmArgs,
		"-XX:TieredStopAtLevel=1",
		"-Dfile.encoding=UTF-8",
	)
	agentArgStr := fmt.Sprintf("port=0,token=%s,portFile=%s", token, portFile)
	if s.layout.BasePackage != "" {
		agentArgStr += ",appPkg=" + s.layout.BasePackage
	}
	jvmArgs = append(jvmArgs, fmt.Sprintf("-javaagent:%s=%s", s.agentJar, agentArgStr))
	jvmArgs = append(jvmArgs, s.cfg.ExtraJVMArgs...)

	env := buildJDKEnvForMajor(s.jdkInfo.Home, s.jdkInfo.Major)
	if s.jdkInfo.Major >= 9 && len(cpJoined) > 24000 {
		argFile := filepath.Join(s.instanceDir, fmt.Sprintf("cp-%d.argfile", gen))
		quotedCP := `"` + strings.ReplaceAll(cpJoined, `\`, `\\`) + `"`
		if err := os.WriteFile(argFile, []byte("-cp\n"+quotedCP+"\n"), 0o644); err == nil {
			jvmArgs = append(jvmArgs, "@"+argFile)
			argFileToClean = argFile
		} else {
			env = append(env, "CLASSPATH="+cpJoined)
		}
	} else {
		env = append(env, "CLASSPATH="+cpJoined)
	}

	jvmArgs = append(jvmArgs, s.cfg.MainClass)
	jvmArgs = append(jvmArgs, s.buildSpringAppArgs()...)

	cmd := exec.Command(javaExe, jvmArgs...)
	cmd.Dir = s.cfg.RootDir
	cmd.Env = env
	configureChildSysProcAttr(cmd)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}

	if err := cmd.Start(); err != nil {
		if argFileToClean != "" {
			_ = os.Remove(argFileToClean)
		}
		return fmt.Errorf("start java failed: %w", err)
	}
	pid := cmd.Process.Pid
	if s.job != nil {
		_ = s.job.AssignPID(pid)
	}

	exitCh := make(chan error, 1)
	s.mu.Lock()
	s.appCmd = cmd
	s.appPID = pid
	s.appStartedAt = time.Now()
	s.appReadyAt = time.Time{}
	s.startupFailedAt = time.Time{}
	s.appBannerSeen = false
	s.containerPortSeen = false
	s.httpProbeStreak = 0
	s.appExitCh = exitCh
	s.intentionalStop = false
	s.agentClient = nil
	s.agentPortFile = portFile
	s.loadedClasses = classSnap
	s.latestCPU = CPUSample{}
	s.mu.Unlock()
	s.syncRegistry()

	s.watchdog.BindProcess(pid)
	s.logSupervisor("Spawned JVM PID=%d (Java %s, instance=%s, generation=%d)", pid, s.jdkInfo.VersionRaw, s.instanceName, gen)

	go s.streamPipe(stdout, gen)
	go s.streamPipe(stderr, gen)
	go func() {
		waitErr := cmd.Wait()
		_ = os.Remove(portFile)
		if argFileToClean != "" {
			_ = os.Remove(argFileToClean)
		}
		exitCh <- waitErr
		close(exitCh)

		s.mu.Lock()
		wasIntentional := s.intentionalStop
		stillCurrent := s.appPID == pid
		if stillCurrent {
			s.appPID = 0
			s.agentClient = nil
			if !wasIntentional && s.state != StateStopping && s.state != StateStopped {
				msg := fmt.Sprintf("JVM PID=%d exited unexpectedly: %v", pid, waitErr)
				s.state = StateCrashed
				s.lastError = msg
				s.cond.Broadcast()
			}
		}
		s.mu.Unlock()
		if !wasIntentional && stillCurrent {
			s.syncRegistry()
			s.logSupervisor("[WARN] JVM PID=%d exited unexpectedly (%v)", pid, waitErr)
		}
	}()

	deadline := time.Now().Add(s.cfg.StartupTimeout)
	var boundAgent *AgentClient

	for time.Now().Before(deadline) {
		select {
		case <-s.stopCh:
			return fmt.Errorf("supervisor stopping")
		case waitErr := <-exitCh:
			return fmt.Errorf("JVM exited during startup: %v", waitErr)
		default:
		}

		if boundAgent == nil {
			if raw, err := os.ReadFile(portFile); err == nil {
				if p, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && p > 0 {
					ac := NewAgentClient(p, token)
					if ac.Ping() == nil {
						boundAgent = ac
						s.mu.Lock()
						if s.appPID == pid {
							s.agentClient = ac
						}
						s.mu.Unlock()
					}
				}
			}
		}

		if s.probeAppReady() {
			s.mu.Lock()
			if s.appPID == pid {
				s.appReadyAt = time.Now()
			}
			s.mu.Unlock()
			return nil
		}

		s.mu.Lock()
		failedAt := s.startupFailedAt
		s.mu.Unlock()
		if !failedAt.IsZero() && time.Since(failedAt) >= 1200*time.Millisecond {
			return fmt.Errorf("application failed during startup")
		}
		time.Sleep(350 * time.Millisecond)
	}

	return fmt.Errorf("startup timed out after %s waiting for HTTP port %d", s.cfg.StartupTimeout, s.cfg.AppPort)
}

func detectSpringBootMajorMinor(jars []string) (major, minor int) {
	for _, j := range jars {
		base := filepath.Base(j)
		if m := springBootJarRegex.FindStringSubmatch(base); len(m) >= 3 {
			maj, _ := strconv.Atoi(m[1])
			min, _ := strconv.Atoi(m[2])
			return maj, min
		}
	}
	return 0, 0
}

func hasEmbeddedWebContainerJar(jars []string) bool {
	if len(jars) == 0 {
		return true
	}
	for _, j := range jars {
		lower := strings.ToLower(filepath.Base(j))
		if strings.HasPrefix(lower, "tomcat-embed-core-") ||
			strings.HasPrefix(lower, "jetty-server-") ||
			strings.HasPrefix(lower, "undertow-core-") ||
			strings.HasPrefix(lower, "reactor-netty-http-") ||
			strings.HasPrefix(lower, "spring-boot-starter-web-") ||
			strings.HasPrefix(lower, "spring-boot-starter-webflux-") {
			return true
		}
	}
	return false
}

func (s *Supervisor) buildSpringAppArgs() []string {
	if s.cfg.SkipMaven {
		return append([]string{}, s.cfg.AppArgs...)
	}
	args := append([]string{}, s.cfg.AppArgs...)
	hasArg := func(prefix string) bool {
		lower := strings.ToLower(prefix)
		for _, a := range args {
			if strings.HasPrefix(strings.ToLower(a), lower) {
				return true
			}
		}
		return false
	}

	s.mu.Lock()
	sbMajor, sbMinor := detectSpringBootMajorMinor(s.thirdPartyJars)
	s.mu.Unlock()

	// Native server.shutdown=graceful was introduced in Spring Boot 2.3
	supportsGracefulProp := sbMajor > 2 || (sbMajor == 2 && sbMinor >= 3) || sbMajor == 0
	if supportsGracefulProp {
		if !hasArg("--server.shutdown=") {
			args = append(args, "--server.shutdown=graceful")
		}
		if !hasArg("--spring.lifecycle.timeout-per-shutdown-phase=") {
			args = append(args, "--spring.lifecycle.timeout-per-shutdown-phase=15s")
		}
	}
	if s.cfg.ExplicitPort && s.cfg.AppPort > 0 && !hasArg("--server.port=") {
		args = append(args, fmt.Sprintf("--server.port=%d", s.cfg.AppPort))
	}
	if s.cfg.ExplicitCtxPath && s.cfg.ContextPath != "" && !hasArg("--server.servlet.context-path=") {
		if sbMajor == 1 {
			args = append(args, "--server.context-path="+s.cfg.ContextPath)
		} else {
			args = append(args, "--server.servlet.context-path="+s.cfg.ContextPath)
		}
	}
	if s.cfg.NoNacosRegister && !hasArg("--spring.cloud.nacos.discovery.register-enabled=") {
		args = append(args, "--spring.cloud.nacos.discovery.register-enabled=false")
	}
	if s.nacosIP != "" && !hasArg("--spring.cloud.nacos.discovery.ip=") {
		args = append(args, "--spring.cloud.nacos.discovery.ip="+s.nacosIP)
	}
	return args
}

func (s *Supervisor) cleanContextPathLocked() string {
	cp := strings.TrimSpace(s.cfg.ContextPath)
	if cp == "" || cp == "/" {
		return ""
	}
	if !strings.HasPrefix(cp, "/") {
		cp = "/" + cp
	}
	return strings.TrimRight(cp, "/")
}

func (s *Supervisor) normalizeContextPath() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cleanContextPathLocked()
}

func (s *Supervisor) probeAppReady() bool {
	s.mu.Lock()
	port := s.cfg.AppPort
	bannerSeen := s.appBannerSeen
	containerSeen := s.containerPortSeen
	skipMaven := s.cfg.SkipMaven
	hasWeb := skipMaven || hasEmbeddedWebContainerJar(s.thirdPartyJars)
	agentReady := s.agentClient != nil
	s.mu.Unlock()

	// Pure non-web Spring Boot workers (e.g. MQ consumer / Batch / Dubbo with web-application-type=none)
	if !hasWeb {
		return bannerSeen && agentReady
	}
	if port <= 0 {
		return false
	}
	if !skipMaven && !bannerSeen && !containerSeen {
		if !isTCPPortOpen("127.0.0.1", port, 250*time.Millisecond) {
			return false
		}
	}

	probeURL := fmt.Sprintf("http://127.0.0.1:%d%s/actuator/health", port, s.normalizeContextPath())
	client := &http.Client{Timeout: 800 * time.Millisecond}
	resp, err := client.Get(probeURL)
	if err != nil {
		s.mu.Lock()
		s.httpProbeStreak = 0
		s.mu.Unlock()
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if skipMaven {
		return resp.StatusCode > 0
	}
	s.mu.Lock()
	s.httpProbeStreak++
	seen := s.appBannerSeen
	streak := s.httpProbeStreak
	s.mu.Unlock()
	// Ready immediately once StartupInfoLogger banner is seen + HTTP responds, OR if banner was suppressed
	// (e.g. logging.level.root=WARN / log-startup-info=false) once HTTP responds across 3 consecutive checks.
	return resp.StatusCode > 0 && (seen || (agentReady && streak >= 3))
}

func (s *Supervisor) stopJVMGracefully() {
	s.mu.Lock()
	pid := s.appPID
	cmd := s.appCmd
	exitCh := s.appExitCh
	agent := s.agentClient
	if pid <= 0 || cmd == nil || cmd.Process == nil {
		s.mu.Unlock()
		return
	}
	s.intentionalStop = true
	s.mu.Unlock()

	if !IsProcessAlive(pid) {
		if exitCh != nil {
			select {
			case <-exitCh:
			case <-time.After(300 * time.Millisecond):
			}
		}
		return
	}

	sentShutdown := false
	if agent != nil {
		if err := agent.RequestShutdown(); err == nil {
			sentShutdown = true
			s.logSupervisor("Sent graceful shutdown signal to JVM PID=%d (draining HTTP & @PreDestroy)...", pid)
		}
	}

	if !sentShutdown {
		s.logSupervisor("Agent shutdown endpoint unavailable; dispatching graceful stop signal to PID=%d...", pid)
		_ = SendGracefulStopSignal(pid)
	}

	timer := time.NewTimer(s.cfg.ShutdownTimeout)
	defer timer.Stop()

	select {
	case <-exitCh:
		s.logSupervisor("JVM PID=%d exited cleanly.", pid)
		return
	case <-timer.C:
		s.logSupervisor("[WARN] JVM PID=%d did not exit within %s; forcing termination.", pid, s.cfg.ShutdownTimeout)
		_ = cmd.Process.Kill()
		select {
		case <-exitCh:
		case <-time.After(2 * time.Second):
		}
	}
}

const maxRetainedLogLineBytes = 256 * 1024

func (s *Supervisor) streamPipe(r io.Reader, gen int64) {
	reader := bufio.NewReaderSize(r, 64*1024)
	var lineBuf strings.Builder
	truncatedBytes := 0

	flushLine := func() {
		line := strings.TrimRight(lineBuf.String(), "\r\n")
		if truncatedBytes > 0 {
			line = fmt.Sprintf("%s ... [jdev truncated %d bytes]", line, truncatedBytes)
		}
		lineBuf.Reset()
		truncatedBytes = 0
		s.inspectJVMLine(line)
		s.appendLog("jvm", gen, line)
	}

	for {
		chunk, err := reader.ReadSlice('\n')
		if len(chunk) > 0 {
			if lineBuf.Len() < maxRetainedLogLineBytes {
				remain := maxRetainedLogLineBytes - lineBuf.Len()
				if len(chunk) <= remain {
					lineBuf.Write(chunk)
				} else {
					lineBuf.Write(chunk[:remain])
					truncatedBytes += len(chunk) - remain
				}
			} else {
				truncatedBytes += len(chunk)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err == nil {
			flushLine()
			continue
		}
		if lineBuf.Len() > 0 || truncatedBytes > 0 {
			flushLine()
		}
		return
	}
}

func (s *Supervisor) inspectJVMLine(line string) {
	updated := false
	if m := containerStartedRegex.FindStringSubmatch(line); len(m) >= 2 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
			s.mu.Lock()
			s.containerPortSeen = true
			if s.cfg.AppPort != p {
				s.cfg.AppPort = p
				updated = true
			}
			if len(m) >= 3 && !s.cfg.ExplicitCtxPath && s.cfg.ContextPath != m[2] {
				s.cfg.ContextPath = m[2]
				updated = true
			}
			s.mu.Unlock()
		}
	}
	if strings.Contains(line, "Application run failed") || strings.Contains(line, "APPLICATION FAILED TO START") {
		s.mu.Lock()
		if s.appReadyAt.IsZero() && s.startupFailedAt.IsZero() {
			s.startupFailedAt = time.Now()
		}
		s.mu.Unlock()
	}
	if strings.Contains(line, "启动成功，服务已就绪") || startedAppLineRegex.MatchString(line) {
		s.mu.Lock()
		s.appBannerSeen = true
		s.mu.Unlock()
	}
	if m := bannerURLRegex.FindStringSubmatch(line); len(m) >= 2 {
		if p, err := strconv.Atoi(m[1]); err == nil && p > 0 {
			s.mu.Lock()
			if s.cfg.AppPort != p {
				s.cfg.AppPort = p
				updated = true
			}
			if len(m) >= 3 && m[2] != "" && !s.cfg.ExplicitCtxPath && s.cfg.ContextPath != m[2] {
				s.cfg.ContextPath = m[2]
				updated = true
			}
			s.appBannerSeen = true
			s.mu.Unlock()
		}
	}
	if updated {
		s.syncRegistry()
	}
}

func (s *Supervisor) logSupervisor(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	s.mu.Lock()
	gen := s.generation
	s.mu.Unlock()
	s.appendLog("supervisor", gen, fmt.Sprintf("[jdev:%s] %s", s.instanceName, msg))
}

func (s *Supervisor) appendLog(source string, gen int64, line string) {
	ts := time.Now().Format("15:04:05.000")
	s.logMu.Lock()
	s.logSeq++
	entry := LogEntry{
		Seq:        s.logSeq,
		Generation: gen,
		Time:       ts,
		Source:     source,
		Line:       line,
	}
	if len(s.logRing) >= s.logMax {
		copy(s.logRing, s.logRing[1:])
		s.logRing[len(s.logRing)-1] = entry
	} else {
		s.logRing = append(s.logRing, entry)
	}
	if s.logFile != nil {
		_, _ = fmt.Fprintf(s.logFile, "%s [G%d] %s\n", ts, gen, line)
	}
	echo := s.cfg.ForegroundEcho
	s.logMu.Unlock()

	if echo {
		fmt.Println(line)
	}
}

func (s *Supervisor) StatusSnapshot() SupervisorStatus {
	s.mu.Lock()
	defer s.mu.Unlock()

	pendingCount := len(s.pendingBatch.ChangedFiles) + len(s.pendingBatch.DeletedFiles)
	cp := s.cleanContextPathLocked()

	st := SupervisorStatus{
		InstanceID:           s.instanceID,
		ProjectName:          s.layout.ProjectName,
		InstanceName:         s.instanceName,
		RootDir:              s.cfg.RootDir,
		State:                s.state,
		Ready:                s.state == StateReady && pendingCount == 0 && s.activeReqs == 0 && !s.busy,
		SupervisorPID:        os.Getpid(),
		AppPID:               s.appPID,
		EntryModule:          s.layout.EntryModule,
		MainClass:            s.cfg.MainClass,
		Modules:              append([]string{}, s.layout.Modules...),
		Port:                 s.cfg.AppPort,
		ContextPath:          cp,
		ControlPort:          s.cfg.ControlPort,
		NacosIP:              s.nacosIP,
		JDKHome:              s.jdkInfo.Home,
		JavaMajor:            s.jdkInfo.Major,
		JavaVersion:          s.jdkInfo.VersionRaw,
		EnhancedHotSwap:      s.jdkInfo.EnhancedHotSwap,
		Generation:           s.generation,
		PendingChanges:       pendingCount,
		LastReloadType:       s.lastReloadType,
		LastReloadReason:     s.lastReloadReason,
		LastReloadDurationMs: s.lastReloadDurationMs,
		HotSwapCount:         s.hotSwapCount,
		GracefulRestartCount: s.gracefulRestartCount,
		WatchdogRestartCount: s.watchdogRestartCount,
		LastWatchdogTrigger:  s.lastWatchdogTrigger,
		LastWatchdogReason:   s.lastWatchdogReason,
		LastWatchdogDumpPath: s.lastWatchdogDumpPath,
		CPUTotalPercent:      round1(s.latestCPU.TotalPercent),
		CPUCorePercent:       round1(s.latestCPU.CorePercent),
		LastChangedFiles:     append([]string{}, s.lastChangedFiles...),
		LastError:            s.lastError,
		AppLogPath:           s.appLogPath,
	}
	if s.appPID > 0 && !s.appStartedAt.IsZero() {
		st.Uptime = formatDurationShort(time.Since(s.appStartedAt))
	}
	if !s.lastReloadAt.IsZero() {
		st.LastReloadAt = s.lastReloadAt.Format(time.RFC3339)
	}
	if !s.lastWatchdogAt.IsZero() {
		st.LastWatchdogAt = s.lastWatchdogAt.Format(time.RFC3339)
	}
	return st
}

func (s *Supervisor) WaitUntilSettled(timeout time.Duration) (SupervisorStatus, error) {
	s.scanAndFlushIfDue(true)

	deadline := time.Now().Add(timeout)
	doneTimer := time.AfterFunc(timeout, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer doneTimer.Stop()

	s.mu.Lock()
	for {
		pending := len(s.pendingBatch.ChangedFiles) + len(s.pendingBatch.DeletedFiles)
		settled := !s.busy && s.activeReqs == 0 && pending == 0 &&
			(s.state == StateReady || s.state == StateBuildFailed || s.state == StateCrashed || s.state == StateStopped)
		if settled {
			break
		}
		if time.Now().After(deadline) {
			s.mu.Unlock()
			return s.StatusSnapshot(), fmt.Errorf("timed out after %s waiting for state to settle (current=%s)", timeout, s.state)
		}
		s.cond.Wait()
	}
	s.mu.Unlock()

	snap := s.StatusSnapshot()
	if snap.State != StateReady {
		if snap.LastError != "" {
			return snap, fmt.Errorf("%s: %s", snap.State, snap.LastError)
		}
		return snap, fmt.Errorf("service settled in non-ready state: %s", snap.State)
	}
	return snap, nil
}

func (s *Supervisor) httpStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.StatusSnapshot())
}

func (s *Supervisor) httpWait(w http.ResponseWriter, r *http.Request) {
	timeout := parseTimeoutParam(r.URL.Query().Get("timeout"), 120*time.Second)
	snap, err := s.WaitUntilSettled(timeout)
	if err != nil {
		writeJSON(w, http.StatusConflict, snap)
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Supervisor) httpReload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	wait := r.URL.Query().Get("wait") != "false"
	timeout := parseTimeoutParam(r.URL.Query().Get("timeout"), 120*time.Second)

	diff := s.watcher.DiffAndAdvance()
	s.mu.Lock()
	batch := MergeBatches(s.pendingBatch, diff, s.layout.Modules, s.layout.EntryModule)
	s.pendingBatch = ChangeBatch{}
	s.debounceDue = time.Time{}
	s.cond.Broadcast()
	s.mu.Unlock()

	doneCh := make(chan error, 1)
	s.enqueueReload(reloadRequest{
		forceRestart: false,
		forceCompile: !s.cfg.SkipMaven,
		reason:       "Manual reload requested",
		batch:        batch,
		doneCh:       doneCh,
	})

	if !wait {
		writeJSON(w, http.StatusAccepted, s.StatusSnapshot())
		return
	}

	select {
	case err := <-doneCh:
		snap := s.StatusSnapshot()
		if err != nil {
			writeJSON(w, http.StatusConflict, snap)
			return
		}
		writeJSON(w, http.StatusOK, snap)
	case <-time.After(timeout):
		writeJSON(w, http.StatusGatewayTimeout, s.StatusSnapshot())
	}
}

func (s *Supervisor) httpRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	wait := r.URL.Query().Get("wait") != "false"
	timeout := parseTimeoutParam(r.URL.Query().Get("timeout"), 120*time.Second)

	diff := s.watcher.DiffAndAdvance()
	s.mu.Lock()
	batch := MergeBatches(s.pendingBatch, diff, s.layout.Modules, s.layout.EntryModule)
	s.pendingBatch = ChangeBatch{}
	s.debounceDue = time.Time{}
	s.cond.Broadcast()
	s.mu.Unlock()

	doneCh := make(chan error, 1)
	s.enqueueReload(reloadRequest{
		forceRestart: true,
		forceCompile: !s.cfg.SkipMaven,
		reason:       "Manual graceful restart requested",
		batch:        batch,
		doneCh:       doneCh,
	})

	if !wait {
		writeJSON(w, http.StatusAccepted, s.StatusSnapshot())
		return
	}

	select {
	case err := <-doneCh:
		snap := s.StatusSnapshot()
		if err != nil {
			writeJSON(w, http.StatusConflict, snap)
			return
		}
		writeJSON(w, http.StatusOK, snap)
	case <-time.After(timeout):
		writeJSON(w, http.StatusGatewayTimeout, s.StatusSnapshot())
	}
}

func (s *Supervisor) httpLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	lines, _ := strconv.Atoi(q.Get("lines"))
	if lines <= 0 {
		lines = 120
	}
	if lines > 2000 {
		lines = 2000
	}
	sinceReload := q.Get("sinceReload") == "true" || q.Get("sinceReload") == "1"
	errorsOnly := q.Get("errorsOnly") == "true" || q.Get("errorsOnly") == "1"

	s.mu.Lock()
	curGen := s.generation
	s.mu.Unlock()

	s.logMu.Lock()
	var filtered []LogEntry
	for _, e := range s.logRing {
		if sinceReload && e.Generation != curGen {
			continue
		}
		if errorsOnly && !isErrorOrWarnLogLine(e.Line) {
			continue
		}
		filtered = append(filtered, e)
	}
	if len(filtered) > lines {
		filtered = filtered[len(filtered)-lines:]
	}
	s.logMu.Unlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"instanceId": s.instanceID,
		"generation": curGen,
		"count":      len(filtered),
		"entries":    filtered,
	})
}

func (s *Supervisor) httpStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"stopping": true, "instanceId": s.instanceID})
	go func() {
		time.Sleep(50 * time.Millisecond)
		s.Shutdown()
	}()
}

func isErrorOrWarnLogLine(line string) bool {
	if strings.Contains(line, " ERROR ") || strings.Contains(line, " WARN ") ||
		strings.Contains(line, "[ERROR]") || strings.Contains(line, "[BUILD FAILED]") ||
		strings.Contains(line, "[WATCHDOG]") || strings.Contains(line, "Exception") ||
		strings.HasPrefix(line, "\tat ") || strings.HasPrefix(line, "Caused by:") {
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func parseTimeoutParam(raw string, def time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return def
}

func isTCPPortOpen(host string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func randomTokenHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func defaultSlice(s, fallback []string) []string {
	if len(s) > 0 {
		return s
	}
	return fallback
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10.0
}
