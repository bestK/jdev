package main

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func getFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("getFreeTCPPort: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func compileJavaFiles(t *testing.T, jdkHome, outDir string, files map[string]string) {
	t.Helper()
	srcDir := filepath.Join(outDir, "_src")
	_ = os.RemoveAll(srcDir)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var srcPaths []string
	for rel, code := range files {
		full := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
		srcPaths = append(srcPaths, full)
	}
	javac := jdkToolPath(jdkHome, "javac")
	args := append([]string{"-encoding", "UTF-8", "-g", "-d", outDir}, srcPaths...)
	cmd := exec.Command(javac, args...)
	cmd.Env = cleanProbeEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("javac failed: %v\n%s", err, string(out))
	}
	_ = os.RemoveAll(srcDir)
}

func httpGetString(t *testing.T, url string) string {
	t.Helper()
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s failed: %v", url, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s failed: %v", url, err)
	}
	return strings.TrimSpace(string(b))
}

func TestClassMetadata_MethodBodyVsStructuralAndAnnotationChanges(t *testing.T) {
	jdkInfo, err := ResolveJDKHome("", 8, true)
	if err != nil {
		t.Skipf("JDK 8 not available: %v", err)
	}
	jdkHome := jdkInfo.Home

	tmp := t.TempDir()
	clsDir1 := filepath.Join(tmp, "c1")
	clsDir2 := filepath.Join(tmp, "c2")
	clsDir3 := filepath.Join(tmp, "c3")
	clsDir4 := filepath.Join(tmp, "c4")

	annSrc := `package demo;
import java.lang.annotation.*;
@Retention(RetentionPolicy.RUNTIME)
public @interface Route { String value(); }
`
	// Version 1: initial method body
	compileJavaFiles(t, jdkHome, clsDir1, map[string]string{
		"demo/Route.java": annSrc,
		"demo/Svc.java": `package demo;
public class Svc {
    private static final String PREFIX = "P";
    @Route("/v1")
    public String greet(String who) {
        return PREFIX + ":hello:" + who;
    }
}`,
	})

	// Version 2: method body changed with extra string literals (shifts constant pool indices!)
	compileJavaFiles(t, jdkHome, clsDir2, map[string]string{
		"demo/Route.java": annSrc,
		"demo/Svc.java": `package demo;
public class Svc {
    private static final String PREFIX = "P";
    @Route("/v1")
    public String greet(String who) {
        String extra = "brand-new-constant-pool-entry-12345";
        return PREFIX + ":" + extra + ":" + who.toUpperCase();
    }
}`,
	})

	// Version 3: annotation attribute changed (@Route("/v2")) -> MUST change StructuralHash
	compileJavaFiles(t, jdkHome, clsDir3, map[string]string{
		"demo/Route.java": annSrc,
		"demo/Svc.java": `package demo;
public class Svc {
    private static final String PREFIX = "P";
    @Route("/v2")
    public String greet(String who) {
        return PREFIX + ":hello:" + who;
    }
}`,
	})

	// Version 4: new method added -> MUST change StructuralHash
	compileJavaFiles(t, jdkHome, clsDir4, map[string]string{
		"demo/Route.java": annSrc,
		"demo/Svc.java": `package demo;
public class Svc {
    private static final String PREFIX = "P";
    @Route("/v1")
    public String greet(String who) {
        return helper(who);
    }
    private String helper(String who) {
        return PREFIX + ":" + who;
    }
}`,
	})

	readMeta := func(dir string) *ClassMetadata {
		b, err := os.ReadFile(filepath.Join(dir, "demo", "Svc.class"))
		if err != nil {
			t.Fatal(err)
		}
		m, err := ParseClassMetadata(b)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}

	m1 := readMeta(clsDir1)
	m2 := readMeta(clsDir2)
	m3 := readMeta(clsDir3)
	m4 := readMeta(clsDir4)

	if m1.ClassName != "demo.Svc" {
		t.Fatalf("expected className demo.Svc, got %s", m1.ClassName)
	}
	if m1.ContentHash == m2.ContentHash {
		t.Fatalf("expected ContentHash to differ on method body edit")
	}
	if m1.StructuralHash != m2.StructuralHash {
		t.Fatalf("expected StructuralHash to stay identical on method body edit despite constant pool shift")
	}
	if m1.StructuralHash == m3.StructuralHash {
		t.Fatalf("expected StructuralHash to change when runtime annotation value changed")
	}
	if m1.StructuralHash == m4.StructuralHash {
		t.Fatalf("expected StructuralHash to change when a method was added")
	}
}

func TestHotSwapAndGracefulRestartAndSelectorSpinWatchdog_RealJDK8(t *testing.T) {
	jdkInfo, err := ResolveJDKHome("", 8, true)
	if err != nil {
		t.Skipf("JDK 8 not available: %v", err)
	}
	jdkHome := jdkInfo.Home

	tmp := t.TempDir()
	classesDir := filepath.Join(tmp, "classes")
	markersDir := filepath.Join(tmp, "markers")
	devDir := filepath.Join(tmp, ".jdev")
	if err := os.MkdirAll(markersDir, 0o755); err != nil {
		t.Fatal(err)
	}

	appPort := getFreeTCPPort(t)
	ctlPort := getFreeTCPPort(t)

	appJava := `package demo;

import com.sun.net.httpserver.HttpServer;
import java.io.File;
import java.io.FileOutputStream;
import java.io.OutputStream;
import java.lang.management.ManagementFactory;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

public class TestServer {
    public static void main(String[] args) throws Exception {
        int port = Integer.parseInt(args[0]);
        String markerDir = args[1];
        String pid = ManagementFactory.getRuntimeMXBean().getName().split("@")[0];

        Runtime.getRuntime().addShutdownHook(new Thread(() -> {
            try {
                File f = new File(markerDir, "shutdown-" + pid + ".ok");
                try (FileOutputStream out = new FileOutputStream(f)) {
                    out.write(("graceful:" + pid).getBytes(StandardCharsets.UTF_8));
                }
            } catch (Exception ignored) {}
        }, "pre-destroy-hook"));

        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", port), 16);
        server.createContext("/demo/actuator/health", ex -> {
            byte[] b = "{\"status\":\"UP\"}".getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.createContext("/demo/hello", ex -> {
            byte[] b = Greeter.message().getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.createContext("/demo/trigger-selector-spin", ex -> {
            FakeWindowsSelectorImpl.startSpinThreads(2);
            byte[] b = "SPINNING".getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.start();
        System.out.println("  test-app 启动成功，服务已就绪！");
        System.out.println("  本机: http://localhost:" + port + "/demo");
    }
}
`
	selectorSpinJava := `package demo;

public class FakeWindowsSelectorImpl {
    private static volatile boolean running = true;
    public static volatile long sink = 0;

    public static void startSpinThreads(int count) {
        for (int i = 1; i <= count; i++) {
            Thread t = new Thread(FakeWindowsSelectorImpl::doSelect, "I/O dispatcher " + i);
            t.setDaemon(true);
            t.start();
        }
    }

    public static void doSelect() {
        long x = 1;
        while (running) {
            x = x * 1664525L + 1013904223L;
            if ((x & 0xFFFFFL) == 0) {
                sink = x;
            }
        }
    }
}
`
	greeterV1 := `package demo;
public class Greeter {
    public static String message() {
        return "v1-initial";
    }
}
`
	compileJavaFiles(t, jdkHome, classesDir, map[string]string{
		"demo/TestServer.java":              appJava,
		"demo/FakeWindowsSelectorImpl.java": selectorSpinJava,
		"demo/Greeter.java":                 greeterV1,
	})

	sup, err := NewSupervisor(SupervisorConfig{
		RootDir:        tmp,
		DevDir:         devDir,
		JDKHome:        jdkHome,
		MainClass:      "demo.TestServer",
		AppPort:        appPort,
		ContextPath:    "/demo",
		ControlPort:    ctlPort,
		AppArgs:        []string{fmt.Sprintf("%d", appPort), markersDir},
		ExtraClasspath: []string{classesDir},
		SkipMaven:      true,
		StartupTimeout: 20 * time.Second,
		Watchdog: WatchdogConfig{
			PollInterval:         450 * time.Millisecond,
			WarmupAfterReady:     500 * time.Millisecond,
			CPUThresholdPercent:  95.0,
			CPUSustainedDuration: 15 * time.Second,
			SelectorSpinChecks:   2,
			RestartCooldown:      30 * time.Second,
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	defer sup.Shutdown()

	if err := sup.Start(); err != nil {
		t.Fatalf("Supervisor.Start: %v", err)
	}

	st1, err := sup.WaitUntilSettled(20 * time.Second)
	if err != nil {
		t.Fatalf("initial WaitUntilSettled failed: %v", err)
	}
	if st1.AppPID <= 0 {
		t.Fatalf("expected valid AppPID, got %+v", st1)
	}
	pid1 := st1.AppPID

	got1 := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/demo/hello", appPort))
	if got1 != "v1-initial" {
		t.Fatalf("expected v1-initial, got %q", got1)
	}

	// --- Phase 1: In-Place Method-Body HotSwap (zero restart, same PID!) ---
	greeterV2 := `package demo;
public class Greeter {
    public static String message() {
        String tag = "hotswap-ok";
        return "v2-" + tag;
    }
}
`
	compileJavaFiles(t, jdkHome, classesDir, map[string]string{
		"demo/Greeter.java": greeterV2,
	})

	st2, err := callControlPostStatus(ctlPort, "/api/reload?wait=true&timeout=15s", 20*time.Second)
	if err != nil {
		t.Fatalf("HotSwap reload failed: %v (%+v)", err, st2)
	}
	if st2.LastReloadType != "HOTSWAP" {
		t.Fatalf("expected LastReloadType=HOTSWAP, got %s (reason=%s)", st2.LastReloadType, st2.LastReloadReason)
	}
	if st2.AppPID != pid1 {
		t.Fatalf("expected HotSwap to keep same JVM PID %d, got %d", pid1, st2.AppPID)
	}
	got2 := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/demo/hello", appPort))
	if got2 != "v2-hotswap-ok" {
		t.Fatalf("expected v2-hotswap-ok after HotSwap, got %q", got2)
	}

	// --- Phase 2: Structural Class Change -> Automatic Graceful Restart Fallback ---
	greeterV3 := `package demo;
public class Greeter {
    public static String message() {
        return buildV3();
    }
    private static String buildV3() {
        return "v3-structural-restarted";
    }
}
`
	compileJavaFiles(t, jdkHome, classesDir, map[string]string{
		"demo/Greeter.java": greeterV3,
	})

	st3, err := callControlPostStatus(ctlPort, "/api/reload?wait=true&timeout=20s", 25*time.Second)
	if err != nil {
		t.Fatalf("structural fallback reload failed: %v (%+v)", err, st3)
	}
	if st3.LastReloadType != "GRACEFUL_RESTART" {
		t.Fatalf("expected LastReloadType=GRACEFUL_RESTART, got %s", st3.LastReloadType)
	}
	if st3.AppPID == pid1 || st3.AppPID <= 0 {
		t.Fatalf("expected new JVM PID after structural restart (old=%d, new=%d)", pid1, st3.AppPID)
	}
	// Verify JVM ShutdownHook (@PreDestroy equivalent) ran cleanly on old PID!
	marker1 := filepath.Join(markersDir, fmt.Sprintf("shutdown-%d.ok", pid1))
	if _, err := os.Stat(marker1); err != nil {
		t.Fatalf("expected graceful shutdown hook marker %s to exist: %v", marker1, err)
	}
	got3 := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/demo/hello", appPort))
	if got3 != "v3-structural-restarted" {
		t.Fatalf("expected v3-structural-restarted, got %q", got3)
	}
	pid2 := st3.AppPID

	// --- Phase 3: Windows JDK 8 WindowsSelectorImpl CPU Spin -> Automatic Graceful Restart ---
	spinResp := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/demo/trigger-selector-spin", appPort))
	if spinResp != "SPINNING" {
		t.Fatalf("unexpected trigger-selector-spin response: %q", spinResp)
	}

	deadline := time.Now().Add(18 * time.Second)
	var recovered SupervisorStatus
	watchdogTriggered := false
	for time.Now().Before(deadline) {
		time.Sleep(400 * time.Millisecond)
		st, err := fetchStatus(ctlPort)
		if err == nil && st.WatchdogRestartCount >= 1 && st.State == StateReady && st.AppPID != pid2 && st.AppPID > 0 {
			recovered = st
			watchdogTriggered = true
			break
		}
	}
	if !watchdogTriggered {
		cur, _ := fetchStatus(ctlPort)
		t.Fatalf("expected watchdog to detect WindowsSelectorImpl spin and gracefully restart JVM within 18s; current status=%+v", cur)
	}
	if recovered.LastWatchdogTrigger != "JDK_WINDOWS_SELECTOR_SPIN" {
		t.Fatalf("expected trigger JDK_WINDOWS_SELECTOR_SPIN, got %s", recovered.LastWatchdogTrigger)
	}
	// Verify diagnostic dump file was written
	if recovered.LastWatchdogDumpPath == "" {
		t.Fatalf("expected LastWatchdogDumpPath to be recorded")
	}
	if _, err := os.Stat(recovered.LastWatchdogDumpPath); err != nil {
		t.Fatalf("expected watchdog diagnostic dump file to exist at %s: %v", recovered.LastWatchdogDumpPath, err)
	}
	// Verify spinning JVM was STILL shut down gracefully (ShutdownHook ran!)
	marker2 := filepath.Join(markersDir, fmt.Sprintf("shutdown-%d.ok", pid2))
	if _, err := os.Stat(marker2); err != nil {
		t.Fatalf("expected graceful shutdown hook marker %s to exist on watchdog restart: %v", marker2, err)
	}
	// Verify newly restarted JVM is healthy and serving HTTP
	gotAfterRecovery := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/demo/hello", appPort))
	if gotAfterRecovery != "v3-structural-restarted" {
		t.Fatalf("expected healthy HTTP response after watchdog restart, got %q", gotAfterRecovery)
	}
}

func TestWatchdog_GeneralCPUMaxedOut_GracefulAutoRestart(t *testing.T) {
	jdkInfo, err := ResolveJDKHome("", 8, true)
	if err != nil {
		t.Skipf("JDK 8 not available: %v", err)
	}
	jdkHome := jdkInfo.Home

	tmp := t.TempDir()
	classesDir := filepath.Join(tmp, "classes")
	markersDir := filepath.Join(tmp, "markers")
	devDir := filepath.Join(tmp, ".jdev")
	if err := os.MkdirAll(markersDir, 0o755); err != nil {
		t.Fatal(err)
	}

	appPort := getFreeTCPPort(t)
	ctlPort := getFreeTCPPort(t)

	// Generic dead-loop CPU burner WITHOUT WindowsSelectorImpl in stack trace
	burnAppJava := `package demo;

import com.sun.net.httpserver.HttpServer;
import java.io.File;
import java.io.FileOutputStream;
import java.io.OutputStream;
import java.lang.management.ManagementFactory;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

public class BurnServer {
    public static volatile long sink = 0;

    public static void main(String[] args) throws Exception {
        int port = Integer.parseInt(args[0]);
        String markerDir = args[1];
        String pid = ManagementFactory.getRuntimeMXBean().getName().split("@")[0];

        Runtime.getRuntime().addShutdownHook(new Thread(() -> {
            try {
                File f = new File(markerDir, "burn-shutdown-" + pid + ".ok");
                try (FileOutputStream out = new FileOutputStream(f)) {
                    out.write(("graceful:" + pid).getBytes(StandardCharsets.UTF_8));
                }
            } catch (Exception ignored) {}
        }, "burn-pre-destroy"));

        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", port), 16);
        server.createContext("/demo/actuator/health", ex -> {
            byte[] b = "{\"status\":\"UP\"}".getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.createContext("/demo/burn", ex -> {
            int cores = Runtime.getRuntime().availableProcessors();
            for (int i = 0; i < cores; i++) {
                Thread t = new Thread(() -> {
                    long v = 7;
                    while (true) {
                        v = v * 6364136223846793005L + 1L;
                        if ((v & 0xFFFFFL) == 0) sink = v;
                    }
                }, "runaway-worker-" + i);
                t.setDaemon(true);
                t.start();
            }
            byte[] b = "BURNING".getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.start();
    }
}
`
	compileJavaFiles(t, jdkHome, classesDir, map[string]string{
		"demo/BurnServer.java": burnAppJava,
	})

	sup, err := NewSupervisor(SupervisorConfig{
		RootDir:        tmp,
		DevDir:         devDir,
		JDKHome:        jdkHome,
		MainClass:      "demo.BurnServer",
		AppPort:        appPort,
		ContextPath:    "/demo",
		ControlPort:    ctlPort,
		AppArgs:        []string{fmt.Sprintf("%d", appPort), markersDir},
		ExtraClasspath: []string{classesDir},
		SkipMaven:      true,
		StartupTimeout: 20 * time.Second,
		Watchdog: WatchdogConfig{
			PollInterval:         400 * time.Millisecond,
			WarmupAfterReady:     400 * time.Millisecond,
			CPUThresholdPercent:  45.0,
			CPUSustainedDuration: 1200 * time.Millisecond,
			SelectorSpinChecks:   3,
			RestartCooldown:      30 * time.Second,
		},
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	defer sup.Shutdown()

	if err := sup.Start(); err != nil {
		t.Fatalf("Supervisor.Start: %v", err)
	}
	st1, err := sup.WaitUntilSettled(15 * time.Second)
	if err != nil {
		t.Fatalf("WaitUntilSettled: %v", err)
	}
	pid1 := st1.AppPID

	resp := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/demo/burn", appPort))
	if resp != "BURNING" {
		t.Fatalf("unexpected burn response: %q", resp)
	}

	deadline := time.Now().Add(18 * time.Second)
	var recovered SupervisorStatus
	ok := false
	for time.Now().Before(deadline) {
		time.Sleep(400 * time.Millisecond)
		st, err := fetchStatus(ctlPort)
		if err == nil && st.WatchdogRestartCount >= 1 && st.State == StateReady && st.AppPID != pid1 && st.AppPID > 0 {
			recovered = st
			ok = true
			break
		}
	}
	if !ok {
		cur, _ := fetchStatus(ctlPort)
		t.Fatalf("expected CPU_MAXED_OUT graceful restart within 18s; status=%+v", cur)
	}
	if recovered.LastWatchdogTrigger != "CPU_MAXED_OUT" {
		t.Fatalf("expected trigger CPU_MAXED_OUT, got %s", recovered.LastWatchdogTrigger)
	}
	marker := filepath.Join(markersDir, fmt.Sprintf("burn-shutdown-%d.ok", pid1))
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected graceful shutdown marker %s: %v", marker, err)
	}
}

func TestDetectPhysicalLANIP_ExcludesFlClashTUN(t *testing.T) {
	ip := DetectPhysicalLANIP()
	if strings.HasPrefix(ip, "198.18.") || strings.HasPrefix(ip, "198.19.") || strings.HasPrefix(ip, "127.") {
		t.Fatalf("DetectPhysicalLANIP returned TUN/loopback IP: %s", ip)
	}
	t.Logf("Detected physical LAN IP for Nacos: %s", ip)
}

func TestParsePSTimeToNanos_MacOSAndPOSIX(t *testing.T) {
	cases := []struct {
		in   string
		want time.Duration
	}{
		{"0:04.52", 4*time.Second + 520*time.Millisecond},
		{"125:30.08", 125*time.Minute + 30*time.Second + 80*time.Millisecond},
		{"00:01:23", 1*time.Minute + 23*time.Second},
		{"2-03:04:05", (51*time.Hour + 4*time.Minute + 5*time.Second)},
	}
	for _, tc := range cases {
		got, ok := parsePSTimeToNanos(tc.in)
		if !ok {
			t.Fatalf("parsePSTimeToNanos(%q) failed", tc.in)
		}
		if got != tc.want.Nanoseconds() {
			t.Fatalf("parsePSTimeToNanos(%q) = %d, want %d", tc.in, got, tc.want.Nanoseconds())
		}
	}
}

func TestAutoDiscoverProjectLayout_NoHardcodedModules(t *testing.T) {
	tmp := t.TempDir()
	mustWrite := func(rel, content string) {
		full := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite("pom.xml", `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
    <modelVersion>4.0.0</modelVersion>
    <groupId>com.example</groupId>
    <artifactId>acme-platform</artifactId>
    <version>0.1.0</version>
    <packaging>pom</packaging>
    <modules>
        <module>acme-model</module>
        <module>acme-service</module>
        <module>acme-web</module>
    </modules>
    <build>
        <plugins>
            <plugin>
                <groupId>org.apache.maven.plugins</groupId>
                <artifactId>maven-compiler-plugin</artifactId>
                <configuration>
                    <annotationProcessorPaths>
                        <path>
                            <groupId>org.projectlombok</groupId>
                            <artifactId>lombok</artifactId>
                            <version>1.18.16</version>
                        </path>
                    </annotationProcessorPaths>
                </configuration>
            </plugin>
        </plugins>
    </build>
</project>`)
	mustWrite("acme-model/pom.xml", `<project><artifactId>acme-model</artifactId></project>`)
	mustWrite("acme-service/pom.xml", `<project><artifactId>acme-service</artifactId></project>`)
	mustWrite("acme-web/pom.xml", `<project>
    <artifactId>acme-web</artifactId>
    <build>
        <plugins>
            <plugin>
                <groupId>org.springframework.boot</groupId>
                <artifactId>spring-boot-maven-plugin</artifactId>
                <configuration>
                    <mainClass>com.example.acme.AcmeApplication</mainClass>
                </configuration>
            </plugin>
        </plugins>
    </build>
</project>`)
	mustWrite("acme-web/src/main/resources/application.yml", "server:\n  port: 18088\n  servlet:\n    context-path: /acme\n")

	layout, err := DiscoverProjectLayout(tmp, "", "")
	if err != nil {
		t.Fatalf("DiscoverProjectLayout failed: %v", err)
	}
	if layout.ProjectName != "acme-platform" || len(layout.Modules) != 3 ||
		layout.EntryModule != "acme-web" || layout.MainClass != "com.example.acme.AcmeApplication" {
		t.Fatalf("unexpected discovered layout: %+v", layout)
	}
	if layout.TargetJDKMajor != 8 || !layout.StrictJDKMajor {
		t.Fatalf("expected legacy Lombok to infer strict JDK 8, got major=%d strict=%v", layout.TargetJDKMajor, layout.StrictJDKMajor)
	}
	if layout.DefaultPort != 18088 || layout.ContextPath != "/acme" {
		t.Fatalf("expected port 18088 and /acme, got %d %q", layout.DefaultPort, layout.ContextPath)
	}
}

func TestMultiVersionJDK_Java17AndJava21_HotSwap(t *testing.T) {
	for _, targetMajor := range []int{17, 21} {
		t.Run(fmt.Sprintf("Java%d", targetMajor), func(t *testing.T) {
			jdkInfo, err := ResolveJDKHome("", targetMajor, true)
			if err != nil {
				t.Skipf("JDK %d not installed on this host: %v", targetMajor, err)
			}
			t.Logf("Testing Java %d using %s (version=%s, enhancedHotSwap=%v)",
				targetMajor, jdkInfo.Home, jdkInfo.VersionRaw, jdkInfo.EnhancedHotSwap)

			tmp := t.TempDir()
			classesDir := filepath.Join(tmp, "classes")
			devDir := filepath.Join(tmp, ".jdev")
			appPort := getFreeTCPPort(t)

			// Uses Java 16+ record syntax to exercise modern .class attributes (Record, NestHost/NestMembers)
			serverJava := `package modern;

import com.sun.net.httpserver.HttpServer;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

public class ModernServer {
    public record Payload(String label, int ver) {
        public String render() { return label + "#" + ver; }
    }

    public static void main(String[] args) throws Exception {
        int port = Integer.parseInt(args[0]);
        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", port), 16);
        server.createContext("/actuator/health", ex -> {
            byte[] b = "{\"status\":\"UP\"}".getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.createContext("/msg", ex -> {
            byte[] b = Handler.reply().getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.start();
    }
}
`
			compileJavaFiles(t, jdkInfo.Home, classesDir, map[string]string{
				"modern/ModernServer.java": serverJava,
				"modern/Handler.java": `package modern;
public class Handler {
    public static String reply() {
        return new ModernServer.Payload("init-j" + Runtime.version().feature(), 1).render();
    }
}`,
			})

			sup, err := NewSupervisor(SupervisorConfig{
				RootDir:        tmp,
				DevDir:         devDir,
				JDKHome:        jdkInfo.Home,
				JavaVersion:    targetMajor,
				MainClass:      "modern.ModernServer",
				AppPort:        appPort,
				ExplicitPort:   true,
				ControlPort:    0, // Dynamic per-workspace control port!
				AppArgs:        []string{fmt.Sprintf("%d", appPort)},
				ExtraClasspath: []string{classesDir},
				SkipMaven:      true,
				StartupTimeout: 20 * time.Second,
			})
			if err != nil {
				t.Fatalf("NewSupervisor(Java %d): %v", targetMajor, err)
			}
			defer sup.Shutdown()

			if err := sup.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			st1, err := sup.WaitUntilSettled(20 * time.Second)
			if err != nil {
				t.Fatalf("WaitUntilSettled: %v", err)
			}
			if st1.JavaMajor != targetMajor {
				t.Fatalf("expected JavaMajor=%d, got %d", targetMajor, st1.JavaMajor)
			}
			pid1 := st1.AppPID
			ctlPort := st1.ControlPort

			want1 := fmt.Sprintf("init-j%d#1", targetMajor)
			if got := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/msg", appPort)); got != want1 {
				t.Fatalf("expected %q, got %q", want1, got)
			}

			// Method-body HotSwap on Java 17 / Java 21
			compileJavaFiles(t, jdkInfo.Home, classesDir, map[string]string{
				"modern/ModernServer.java": serverJava,
				"modern/Handler.java": `package modern;
public class Handler {
    public static String reply() {
        return new ModernServer.Payload("hotswap-j" + Runtime.version().feature(), 2).render();
    }
}`,
			})
			st2, err := callControlPostStatus(ctlPort, "/api/reload?wait=true&timeout=15s", 20*time.Second)
			if err != nil {
				t.Fatalf("reload failed: %v", err)
			}
			if st2.LastReloadType != "HOTSWAP" || st2.AppPID != pid1 {
				t.Fatalf("expected in-place HOTSWAP keeping PID %d, got mode=%s pid=%d", pid1, st2.LastReloadType, st2.AppPID)
			}
			want2 := fmt.Sprintf("hotswap-j%d#2", targetMajor)
			if got := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/msg", appPort)); got != want2 {
				t.Fatalf("expected %q after HotSwap, got %q", want2, got)
			}

			// If EnhancedHotSwap is supported (e.g. JBR 17 -XX:+AllowEnhancedClassRedefinition),
			// verify that ADDING A BRAND NEW METHOD ALSO hot-swaps in place without restarting!
			if jdkInfo.EnhancedHotSwap {
				compileJavaFiles(t, jdkInfo.Home, classesDir, map[string]string{
					"modern/ModernServer.java": serverJava,
					"modern/Handler.java": `package modern;
public class Handler {
    public static String reply() {
        return addedMethodOnJBR();
    }
    private static String addedMethodOnJBR() {
        return "enhanced-method-add-j" + Runtime.version().feature();
    }
}`,
				})
				st3, err := callControlPostStatus(ctlPort, "/api/reload?wait=true&timeout=15s", 20*time.Second)
				if err != nil {
					t.Fatalf("JBR enhanced reload failed: %v", err)
				}
				if st3.LastReloadType != "HOTSWAP" || st3.AppPID != pid1 {
					t.Fatalf("expected JBR EnhancedHotSwap to hot-swap added method in-place (PID=%d), got mode=%s pid=%d (reason=%s)",
						pid1, st3.LastReloadType, st3.AppPID, st3.LastReloadReason)
				}
				want3 := fmt.Sprintf("enhanced-method-add-j%d", targetMajor)
				if got := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/msg", appPort)); got != want3 {
					t.Fatalf("expected %q after JBR structural HotSwap, got %q", want3, got)
				}
			}
		})
	}
}

func TestMultiProjectAndMultiJavaVersionParallel_LiveHotSwap(t *testing.T) {
	baseTmp := t.TempDir()
	t.Setenv("JDEV_HOME", filepath.Join(baseTmp, "global-home"))
	// Inject mutually incompatible Java 8 vs Java 17/21 flags into JAVA_TOOL_OPTIONS
	// to verify buildJDKEnvForMajor sanitizes per-version environments cleanly.
	t.Setenv("JAVA_TOOL_OPTIONS", "--add-opens=java.base/java.lang=ALL-UNNAMED -XX:PermSize=64m")

	jdk8, err8 := ResolveJDKHome("", 8, true)
	jdk17, err17 := ResolveJDKHome("", 17, true)
	jdk21, err21 := ResolveJDKHome("", 21, true)
	if err8 != nil || err17 != nil || err21 != nil {
		t.Skipf("requires Java 8, 17, and 21 installed (%v / %v / %v)", err8, err17, err21)
	}

	projADir := filepath.Join(baseTmp, "project-alpha")
	projBDir := filepath.Join(baseTmp, "project-beta")

	serverCode := `package par;

import com.sun.net.httpserver.HttpServer;
import java.io.OutputStream;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;

public class ParServer {
    public static void main(String[] args) throws Exception {
        int port = 0;
        for (String a : args) {
            if (a.startsWith("--server.port=")) {
                port = Integer.parseInt(a.substring("--server.port=".length()));
            }
        }
        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", port), 16);
        server.createContext("/actuator/health", ex -> {
            byte[] b = "UP".getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.createContext("/who", ex -> {
            String body = Msg.text() + "|java=" + System.getProperty("java.specification.version");
            byte[] b = body.getBytes(StandardCharsets.UTF_8);
            ex.sendResponseHeaders(200, b.length);
            try (OutputStream os = ex.getResponseBody()) { os.write(b); }
        });
        server.start();
    }
}
`
	type instSpec struct {
		name       string
		rootDir    string
		classesDir string
		jdk        *JDKInfo
		sup        *Supervisor
		status     SupervisorStatus
	}

	specs := []*instSpec{
		{name: "alpha-j8", rootDir: projADir, classesDir: filepath.Join(projADir, "cls-j8"), jdk: jdk8},
		{name: "alpha-j17", rootDir: projADir, classesDir: filepath.Join(projADir, "cls-j17"), jdk: jdk17},
		{name: "beta-j21", rootDir: projBDir, classesDir: filepath.Join(projBDir, "cls-j21"), jdk: jdk21},
	}

	// Compile & start all 3 instances across 2 workspaces and 3 Java versions concurrently
	for _, sp := range specs {
		compileJavaFiles(t, sp.jdk.Home, sp.classesDir, map[string]string{
			"par/ParServer.java": serverCode,
			"par/Msg.java": fmt.Sprintf(`package par;
public class Msg {
    public static String text() { return "%s:v1"; }
}`, sp.name),
		})

		port := getFreeTCPPort(t)
		sup, err := NewSupervisor(SupervisorConfig{
			RootDir:        sp.rootDir,
			InstanceName:   sp.name,
			JDKHome:        sp.jdk.Home,
			JavaVersion:    sp.jdk.Major,
			MainClass:      "par.ParServer",
			AppPort:        port,
			ExplicitPort:   true,
			AppArgs:        []string{fmt.Sprintf("--server.port=%d", port)},
			ExtraClasspath: []string{sp.classesDir},
			SkipMaven:      true,
			StartupTimeout: 20 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewSupervisor(%s): %v", sp.name, err)
		}
		sp.sup = sup
		defer sup.Shutdown()

		if err := sup.Start(); err != nil {
			t.Fatalf("Start(%s): %v", sp.name, err)
		}
	}

	for _, sp := range specs {
		st, err := sp.sup.WaitUntilSettled(20 * time.Second)
		if err != nil {
			t.Fatalf("WaitUntilSettled(%s): %v", sp.name, err)
		}
		sp.status = st
	}

	// 1. Verify global registry sees all 3 running instances across both projects & all 3 Java versions
	globalList := ListGlobalInstances()
	if len(globalList) != 3 {
		t.Fatalf("expected 3 global instances, got %d: %+v", len(globalList), globalList)
	}
	// 2. Verify Project A workspace sees its 2 parallel multi-version instances (Java 8 + Java 17)
	projAList := ListWorkspaceInstances(projADir)
	if len(projAList) != 2 {
		t.Fatalf("expected 2 parallel instances in Project A, got %d: %+v", len(projAList), projAList)
	}
	// 3. Verify --target selector resolves by port and by project/instance name
	byPort, err := ResolveTargetInstances(projADir, 0, "", fmt.Sprintf("%d", specs[2].status.Port), false, false)
	if err != nil || len(byPort) != 1 || byPort[0].InstanceName != "beta-j21" {
		t.Fatalf("ResolveTargetInstances by port failed: err=%v got=%+v", err, byPort)
	}

	// 4. Verify live HTTP responses from all 3 concurrent JVMs (Java 8 = "1.8", Java 17 = "17", Java 21 = "21")
	expectedSpecVer := map[string]string{
		"alpha-j8":  "1.8",
		"alpha-j17": "17",
		"beta-j21":  "21",
	}
	for _, sp := range specs {
		got := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/who", sp.status.Port))
		want := fmt.Sprintf("%s:v1|java=%s", sp.name, expectedSpecVer[sp.name])
		if got != want {
			t.Fatalf("[%s] expected %q, got %q", sp.name, want, got)
		}
	}

	// 5. Perform simultaneous HotSwap across all 3 running JVMs in parallel
	for _, sp := range specs {
		compileJavaFiles(t, sp.jdk.Home, sp.classesDir, map[string]string{
			"par/ParServer.java": serverCode,
			"par/Msg.java": fmt.Sprintf(`package par;
public class Msg {
    public static String text() { return "%s:v2-parallel-hotswap"; }
}`, sp.name),
		})
	}
	for _, sp := range specs {
		st2, err := callControlPostStatus(sp.status.ControlPort, "/api/reload?wait=true&timeout=15s", 20*time.Second)
		if err != nil {
			t.Fatalf("[%s] parallel HotSwap failed: %v", sp.name, err)
		}
		if st2.LastReloadType != "HOTSWAP" || st2.AppPID != sp.status.AppPID {
			t.Fatalf("[%s] expected in-place HOTSWAP keeping PID %d, got mode=%s pid=%d",
				sp.name, sp.status.AppPID, st2.LastReloadType, st2.AppPID)
		}
		got := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/who", sp.status.Port))
		want := fmt.Sprintf("%s:v2-parallel-hotswap|java=%s", sp.name, expectedSpecVer[sp.name])
		if got != want {
			t.Fatalf("[%s] expected %q after parallel HotSwap, got %q", sp.name, want, got)
		}
	}

	// 6. Shut down all 3 and verify global & workspace registries are completely clean
	for _, sp := range specs {
		sp.sup.Shutdown()
	}
	if rem := ListGlobalInstances(); len(rem) != 0 {
		t.Fatalf("expected 0 global instances after shutdown, got %+v", rem)
	}
}

func TestSpringBootCrossVersionCompatibility(t *testing.T) {
	// 1. Version detection from classpath JARs across Spring Boot 1.x, 2.1, 2.3+, 3.x, 4.x
	maj, min := detectSpringBootMajorMinor([]string{"/repo/spring-boot-1.5.22.RELEASE.jar"})
	if maj != 1 || min != 5 {
		t.Fatalf("expected 1.5, got %d.%d", maj, min)
	}
	maj, min = detectSpringBootMajorMinor([]string{"/repo/spring-boot-2.1.9.RELEASE.jar"})
	if maj != 2 || min != 1 {
		t.Fatalf("expected 2.1, got %d.%d", maj, min)
	}
	maj, min = detectSpringBootMajorMinor([]string{"/repo/spring-boot-3.4.1.jar"})
	if maj != 3 || min != 4 {
		t.Fatalf("expected 3.4, got %d.%d", maj, min)
	}

	// 2. Container startup log regex across Spring Boot 1.x, 2.x, 3.2+/4.x, Tomcat, Jetty, Undertow, WebFlux Netty
	logSamples := []struct {
		line string
		port string
		ctx  string
	}{
		{"Tomcat started on port(s): 8081 (http)", "8081", ""},
		{"Tomcat started on port(s): 8082 (http) with context path '/v2'", "8082", "/v2"},
		{"Tomcat started on port 8083 (http) with context path '/v3'", "8083", "/v3"},
		{"Netty started on port 8084 (http)", "8084", ""},
		{"Undertow started on port(s) 8085 (http) with context path ''", "8085", ""},
		{"Jetty started on port(s) 8086 (http/1.1) with context path '/api'", "8086", "/api"},
	}
	for _, tc := range logSamples {
		m := containerStartedRegex.FindStringSubmatch(tc.line)
		if len(m) < 2 || m[1] != tc.port || m[2] != tc.ctx {
			t.Fatalf("containerStartedRegex(%q) => %v, want port=%s ctx=%q", tc.line, m, tc.port, tc.ctx)
		}
	}

	// 3. StartupInfoLogger across locales & Spring Boot 1.x -> 3.4+/4.x
	for _, banner := range []string{
		"Started Application in 3.421 seconds (JVM running for 4.01)",
		"Started DemoApp in 0,85 seconds (process running for 1,12)",
		"Started FastApp in 1 second",
	} {
		if !startedAppLineRegex.MatchString(banner) {
			t.Fatalf("startedAppLineRegex failed to match %q", banner)
		}
	}

	// 4. Spring Boot 3.x parent POM auto-infers Java 17+ even without explicit <java.version>
	tmp := t.TempDir()
	sb3Pom := `<?xml version="1.0" encoding="UTF-8"?>
<project xmlns="http://maven.apache.org/POM/4.0.0">
    <parent>
        <groupId>org.springframework.boot</groupId>
        <artifactId>spring-boot-starter-parent</artifactId>
        <version>3.4.1</version>
    </parent>
    <artifactId>sb3-demo</artifactId>
    <build>
        <plugins>
            <plugin>
                <groupId>org.springframework.boot</groupId>
                <artifactId>spring-boot-maven-plugin</artifactId>
                <configuration>
                    <mainClass>com.example.Sb3App</mainClass>
                </configuration>
            </plugin>
        </plugins>
    </build>
</project>`
	if err := os.WriteFile(filepath.Join(tmp, "pom.xml"), []byte(sb3Pom), 0o644); err != nil {
		t.Fatal(err)
	}
	layout, err := DiscoverProjectLayout(tmp, "", "")
	if err != nil {
		t.Fatalf("DiscoverProjectLayout(sb3): %v", err)
	}
	if layout.TargetJDKMajor != 17 || layout.StrictJDKMajor {
		t.Fatalf("expected TargetJDKMajor=17 (non-strict upward-compatible for Java 21+), got major=%d strict=%v",
			layout.TargetJDKMajor, layout.StrictJDKMajor)
	}
}

func TestStreamPipe_HandlesMultiMegabyteSingleLineWithoutStalling(t *testing.T) {
	t.Setenv("JDEV_HOME", t.TempDir())
	s := &Supervisor{
		cfg:          SupervisorConfig{RootDir: t.TempDir()},
		layout:       &ProjectLayout{ProjectName: "demo", EntryModule: "."},
		instanceID:   "demo@12345678:default",
		instanceName: "default",
		jdkInfo:      &JDKInfo{Major: 8, VersionRaw: "1.8.0_181"},
		logRing:      make([]LogEntry, 0, 16),
		logMax:       16,
	}
	hugeLine := strings.Repeat("A", 3*1024*1024) // 3 MB single line (exceeds old 1 MB bufio.Scanner cap)
	input := "line-before\r\n" + hugeLine + "\n" + "Tomcat started on port 9091 (http) with context path '/ok'\nline-after\n"
	s.streamPipe(strings.NewReader(input), 1)

	s.logMu.Lock()
	defer s.logMu.Unlock()
	if len(s.logRing) != 4 {
		t.Fatalf("expected 4 log entries (must continue reading after 3MB line), got %d", len(s.logRing))
	}
	if s.logRing[0].Line != "line-before" {
		t.Fatalf("unexpected first line: %q", s.logRing[0].Line)
	}
	if !strings.Contains(s.logRing[1].Line, "[jdev truncated ") {
		t.Fatalf("expected huge line to be cleanly truncated marker, len=%d", len(s.logRing[1].Line))
	}
	if s.logRing[3].Line != "line-after" {
		t.Fatalf("expected final line after huge line, got %q", s.logRing[3].Line)
	}
	if !s.containerPortSeen || s.cfg.AppPort != 9091 {
		t.Fatalf("expected inspectJVMLine to keep working after huge line, got portSeen=%v port=%d", s.containerPortSeen, s.cfg.AppPort)
	}
}

func TestAgentBlockingServerSocket_NoNIOSelectorThread_RealJDK8(t *testing.T) {
	t.Setenv("JDEV_HOME", t.TempDir())
	jdkInfo, err := ResolveJDKHome("", 8, true)
	if err != nil {
		t.Skipf("JDK 8 not available: %v", err)
	}

	tmp := t.TempDir()
	classesDir := filepath.Join(tmp, "classes")
	appPort := getFreeTCPPort(t)

	// App itself uses pure blocking ServerSocket too, so if ANY NIO Selector / HttpServer
	// thread exists in the JVM, it would have come from DevHotSwapAgent.
	compileJavaFiles(t, jdkInfo.Home, classesDir, map[string]string{
		"blocking/PlainServer.java": `package blocking;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;

public class PlainServer {
    public static void main(String[] args) throws Exception {
        int port = Integer.parseInt(args[0]);
        ServerSocket ss = new ServerSocket(port, 8, InetAddress.getByName("127.0.0.1"));
        while (true) {
            try (Socket s = ss.accept()) {
                byte[] body = "OK".getBytes(StandardCharsets.UTF_8);
                String resp = "HTTP/1.1 200 OK\r\nContent-Length: " + body.length + "\r\nConnection: close\r\n\r\n";
                OutputStream os = s.getOutputStream();
                os.write(resp.getBytes(StandardCharsets.US_ASCII));
                os.write(body);
                os.flush();
            } catch (Throwable ignored) {}
        }
    }
}`,
	})

	sup, err := NewSupervisor(SupervisorConfig{
		RootDir:        tmp,
		JDKHome:        jdkInfo.Home,
		JavaVersion:    8,
		MainClass:      "blocking.PlainServer",
		AppPort:        appPort,
		ExplicitPort:   true,
		AppArgs:        []string{fmt.Sprintf("%d", appPort)},
		ExtraClasspath: []string{classesDir},
		SkipMaven:      true,
		StartupTimeout: 20 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	defer sup.Shutdown()

	if err := sup.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := sup.WaitUntilSettled(20 * time.Second); err != nil {
		t.Fatalf("WaitUntilSettled: %v", err)
	}

	sup.mu.Lock()
	agent := sup.agentClient
	sup.mu.Unlock()
	if agent == nil {
		t.Fatalf("expected agentClient to be bound")
	}
	diag, err := agent.Diag()
	if err != nil {
		t.Fatalf("agent.Diag: %v", err)
	}
	for _, th := range diag.Threads {
		if strings.Contains(th.TopStackTrace, "sun.net.httpserver.ServerImpl") {
			t.Fatalf("DevHotSwapAgent must not use com.sun.net.httpserver (found thread %q: %s)", th.Name, th.TopStackTrace)
		}
		if strings.Contains(th.TopStackTrace, "WindowsSelectorImpl") || th.SelectorSpin {
			t.Fatalf("unexpected NIO Selector thread in pure blocking JVM: %q (%s)", th.Name, th.TopStackTrace)
		}
	}
}

func TestSupervisor_TransientLoopbackStartupRetry_RealJDK8(t *testing.T) {
	t.Setenv("JDEV_HOME", t.TempDir())
	jdkInfo, err := ResolveJDKHome("", 8, true)
	if err != nil {
		t.Skipf("JDK 8 not available: %v", err)
	}

	tmp := t.TempDir()
	classesDir := filepath.Join(tmp, "classes")
	attemptFile := filepath.Join(tmp, "attempts.txt")
	appPort := getFreeTCPPort(t)

	compileJavaFiles(t, jdkInfo.Home, classesDir, map[string]string{
		"flaky/FlakyBootApp.java": `package flaky;
import java.io.File;
import java.io.FileOutputStream;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;

public class FlakyBootApp {
    public static void main(String[] args) throws Exception {
        int port = Integer.parseInt(args[0]);
        File marker = new File(args[1]);
        boolean firstAttempt = !marker.exists();
        try (FileOutputStream out = new FileOutputStream(marker, true)) {
            out.write(("run\n").getBytes(StandardCharsets.UTF_8));
        }
        if (firstAttempt) {
            // Simulate Spring Boot failing on Windows loopback pipe refusal while a non-daemon
            // thread keeps the failed JVM process lingering (exactly like Nacos threads).
            System.out.println("ERROR 1234 --- [main] o.s.boot.SpringApplication : Application run failed");
            System.out.println("Caused by: java.io.IOException: Unable to establish loopback connection");
            System.out.println("Caused by: java.net.SocketException: Permission denied: connect");
            System.out.flush();
            Thread linger = new Thread(() -> {
                try { Thread.sleep(60000L); } catch (InterruptedException ignored) {}
            }, "lingering-non-daemon");
            linger.setDaemon(false);
            linger.start();
            return;
        }
        ServerSocket ss = new ServerSocket(port, 8, InetAddress.getByName("127.0.0.1"));
        while (true) {
            try (Socket s = ss.accept()) {
                byte[] body = "RECOVERED_OK".getBytes(StandardCharsets.UTF_8);
                String resp = "HTTP/1.1 200 OK\r\nContent-Length: " + body.length + "\r\nConnection: close\r\n\r\n";
                OutputStream os = s.getOutputStream();
                os.write(resp.getBytes(StandardCharsets.US_ASCII));
                os.write(body);
                os.flush();
            } catch (Throwable ignored) {}
        }
    }
}`,
	})

	startAt := time.Now()
	sup, err := NewSupervisor(SupervisorConfig{
		RootDir:             tmp,
		JDKHome:             jdkInfo.Home,
		JavaVersion:         8,
		MainClass:           "flaky.FlakyBootApp",
		AppPort:             appPort,
		ExplicitPort:        true,
		AppArgs:             []string{fmt.Sprintf("%d", appPort), attemptFile},
		ExtraClasspath:      []string{classesDir},
		SkipMaven:           true,
		StartupTimeout:      25 * time.Second,
		StartupRetryCount:   2,
		StartupRetryBackoff: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewSupervisor: %v", err)
	}
	defer sup.Shutdown()

	if err := sup.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	st, err := sup.WaitUntilSettled(20 * time.Second)
	if err != nil {
		t.Fatalf("expected transient startup failure to auto-retry and recover, got err: %v", err)
	}
	elapsed := time.Since(startAt)
	if st.State != StateReady || !st.Ready {
		t.Fatalf("expected READY after retry, got state=%s ready=%v", st.State, st.Ready)
	}
	if elapsed >= 20*time.Second {
		t.Fatalf("expected early detection of Application run failed (far below 25s StartupTimeout), took %s", elapsed)
	}
	if got := httpGetString(t, fmt.Sprintf("http://127.0.0.1:%d/actuator/health", appPort)); got != "RECOVERED_OK" {
		t.Fatalf("expected RECOVERED_OK, got %q", got)
	}
	rawAttempts, _ := os.ReadFile(attemptFile)
	if count := strings.Count(string(rawAttempts), "run"); count != 2 {
		t.Fatalf("expected exactly 2 boot attempts (1 failed + 1 recovered), got %d", count)
	}
}

func TestSyncClassesToInstanceDirPreservesStagedOnMissingMainOrEmptyModule(t *testing.T) {
	root := t.TempDir()
	instanceDir := filepath.Join(root, ".jdev", "instances", "app-web")
	layout := &ProjectLayout{
		RootDir:     root,
		EntryModule: "app-web",
		Modules:     []string{"app-core", "app-web"},
		MainClass:   "demo.Application",
	}

	coreSrc := filepath.Join(root, "app-core", "target", "classes", "demo", "Core.class")
	webMain := filepath.Join(root, "app-web", "target", "classes", "demo", "Application.class")
	webRes := filepath.Join(root, "app-web", "target", "classes", "application.yml")
	if err := os.MkdirAll(filepath.Dir(coreSrc), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(webMain), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(coreSrc, []byte("core-bytes"), 0o644)
	_ = os.WriteFile(webMain, []byte("main-bytes"), 0o644)
	_ = os.WriteFile(webRes, []byte("server:\n  port: 8080\n"), 0o644)

	staged, err := SyncClassesToInstanceDir(layout, instanceDir)
	if err != nil {
		t.Fatalf("initial sync failed: %v", err)
	}
	if len(staged) != 2 {
		t.Fatalf("expected 2 staged dirs, got %d", len(staged))
	}

	stagedMain := filepath.Join(instanceDir, "classes", "app-web", "demo", "Application.class")
	stagedCore := filepath.Join(instanceDir, "classes", "app-core", "demo", "Core.class")

	// Simulate external failed mvn compile leaving only resource files in app-web/target/classes.
	_ = os.Remove(webMain)
	if _, err := SyncClassesToInstanceDir(layout, instanceDir); err == nil {
		t.Fatal("expected sync error when main class is missing from target/classes")
	}
	if _, err := os.Stat(stagedMain); err != nil {
		t.Fatalf("expected previously staged main class to be preserved, got: %v", err)
	}

	// Restore main class, then simulate external wipe of upstream app-core .class files.
	_ = os.WriteFile(webMain, []byte("main-bytes"), 0o644)
	_ = os.Remove(coreSrc)
	if _, err := SyncClassesToInstanceDir(layout, instanceDir); err == nil {
		t.Fatal("expected sync error when upstream module target/classes loses all .class files")
	}
	if _, err := os.Stat(stagedCore); err != nil {
		t.Fatalf("expected previously staged core class to be preserved, got: %v", err)
	}
}
