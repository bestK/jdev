package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

//go:embed agent/DevHotSwapAgent.java
var embeddedAgentJava []byte

type AgentRedefineEntry struct {
	ClassName string
	ClassFile string
}

type AgentThreadSample struct {
	ThreadID      int64
	CPUNanos      int64
	State         string
	SelectorSpin  bool
	IOReactor     bool
	Name          string
	TopStackTrace string
}

type AgentDiagSnapshot struct {
	NowNanos         int64
	ActiveBizThreads int
	Threads          []AgentThreadSample
}

type AgentClient struct {
	Port      int
	Token     string
	transport *http.Transport
	http      *http.Client
}

func NewAgentClient(port int, token string) *AgentClient {
	tr := &http.Transport{
		DisableKeepAlives: true,
	}
	return &AgentClient{
		Port:      port,
		Token:     token,
		transport: tr,
		http: &http.Client{
			Transport: tr,
			Timeout:   5 * time.Second,
		},
	}
}

func EnsureJdevDir(jdevDir string) error {
	if err := os.MkdirAll(jdevDir, 0o755); err != nil {
		return err
	}
	gi := filepath.Join(jdevDir, ".gitignore")
	if _, err := os.Stat(gi); os.IsNotExist(err) {
		_ = os.WriteFile(gi, []byte("# Automatically created by jdev\n*\n"), 0o644)
	}
	return nil
}

func EnsureAgentJar(jdkHome string, jdkMajor int, jdevDir string) (string, error) {
	if err := EnsureJdevDir(jdevDir); err != nil {
		return "", err
	}
	agentDir := filepath.Join(jdevDir, "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		return "", err
	}
	if jdkMajor <= 0 {
		jdkMajor = 8
	}

	hash := sha256.Sum256(embeddedAgentJava)
	hashHex := hex.EncodeToString(hash[:8])
	jarPath := filepath.Join(agentDir, fmt.Sprintf("hotswap-agent-j%d-%s.jar", jdkMajor, hashHex))
	if st, err := os.Stat(jarPath); err == nil && st.Size() > 200 {
		return jarPath, nil
	}

	buildDir := filepath.Join(agentDir, fmt.Sprintf("build-j%d-%s-%d", jdkMajor, hashHex, os.Getpid()))
	_ = os.RemoveAll(buildDir)
	if err := os.MkdirAll(filepath.Join(buildDir, "jdev", "agent"), 0o755); err != nil {
		return "", err
	}
	defer os.RemoveAll(buildDir)

	srcFile := filepath.Join(buildDir, "jdev", "agent", "DevHotSwapAgent.java")
	if err := os.WriteFile(srcFile, embeddedAgentJava, 0o644); err != nil {
		return "", err
	}

	javacExe := jdkToolPath(jdkHome, "javac")
	var javacArgs []string
	javacArgs = append(javacArgs, "-encoding", "UTF-8")
	if jdkMajor <= 8 {
		javacArgs = append(javacArgs, "-source", "1.8", "-target", "1.8")
	}
	javacArgs = append(javacArgs, "-g", "-d", buildDir, srcFile)

	cmd := exec.Command(javacExe, javacArgs...)
	cmd.Env = buildJDKEnvForMajor(jdkHome, jdkMajor)
	configureChildSysProcAttr(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("compile DevHotSwapAgent.java failed: %w\n%s", err, string(out))
	}

	tmpJar := fmt.Sprintf("%s.tmp.%d", jarPath, os.Getpid())
	if err := packAgentJar(buildDir, tmpJar); err != nil {
		_ = os.Remove(tmpJar)
		return "", err
	}
	if err := os.Rename(tmpJar, jarPath); err != nil {
		_ = os.Remove(tmpJar)
		if st, statErr := os.Stat(jarPath); statErr == nil && st.Size() > 200 {
			return jarPath, nil
		}
		return "", err
	}
	return jarPath, nil
}

func packAgentJar(classesDir, outJar string) error {
	f, err := os.Create(outJar)
	if err != nil {
		return err
	}
	defer f.Close()

	zw := zip.NewWriter(f)
	manifest := strings.Join([]string{
		"Manifest-Version: 1.0",
		"Premain-Class: jdev.agent.DevHotSwapAgent",
		"Can-Redefine-Classes: true",
		"Can-Retransform-Classes: false",
		"",
		"",
	}, "\r\n")

	mw, err := zw.Create("META-INF/MANIFEST.MF")
	if err != nil {
		zw.Close()
		return err
	}
	if _, err := mw.Write([]byte(manifest)); err != nil {
		zw.Close()
		return err
	}

	err = filepath.Walk(classesDir, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() || !strings.HasSuffix(info.Name(), ".class") {
			return nil
		}
		rel, err := filepath.Rel(classesDir, path)
		if err != nil {
			return err
		}
		zipName := filepath.ToSlash(rel)
		w, err := zw.Create(zipName)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		_, err = w.Write(data)
		return err
	})
	if err != nil {
		zw.Close()
		return err
	}
	return zw.Close()
}

func (c *AgentClient) do(method, path string, body []byte, timeout time.Duration) (int, string, error) {
	if c == nil || c.Port <= 0 {
		return 0, "", fmt.Errorf("agent port not ready")
	}
	url := fmt.Sprintf("http://127.0.0.1:%d%s", c.Port, path)
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return 0, "", err
	}
	if c.Token != "" {
		req.Header.Set("X-Jdev-Token", c.Token)
	}
	client := c.http
	if timeout > 0 {
		client = &http.Client{
			Transport: c.transport,
			Timeout:   timeout,
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(b), nil
}

func (c *AgentClient) Ping() error {
	code, body, err := c.do(http.MethodGet, "/ping", nil, 2*time.Second)
	if err != nil {
		return err
	}
	if code != http.StatusOK || !strings.HasPrefix(body, "OK\t") {
		return fmt.Errorf("unexpected agent ping (%d): %s", code, strings.TrimSpace(body))
	}
	return nil
}

func (c *AgentClient) Redefine(entries []AgentRedefineEntry) (redefined int, unloaded int, needsRestartReason string, err error) {
	var buf strings.Builder
	for _, e := range entries {
		buf.WriteString(e.ClassName)
		buf.WriteByte('\t')
		buf.WriteString(e.ClassFile)
		buf.WriteByte('\n')
	}
	code, body, reqErr := c.do(http.MethodPost, "/redefine", []byte(buf.String()), 10*time.Second)
	if reqErr != nil {
		return 0, 0, "", reqErr
	}
	line := strings.TrimSpace(body)
	parts := strings.Split(line, "\t")
	if code == http.StatusOK && len(parts) >= 3 && parts[0] == "OK" {
		r, _ := strconv.Atoi(parts[1])
		u, _ := strconv.Atoi(parts[2])
		return r, u, "", nil
	}
	if code == http.StatusConflict && len(parts) >= 2 && parts[0] == "NEEDS_RESTART" {
		return 0, 0, strings.Join(parts[1:], " "), nil
	}
	return 0, 0, "", fmt.Errorf("agent redefine failed (%d): %s", code, line)
}

func (c *AgentClient) Diag() (*AgentDiagSnapshot, error) {
	code, body, err := c.do(http.MethodGet, "/diag", nil, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("agent diag status %d: %s", code, strings.TrimSpace(body))
	}
	snap := &AgentDiagSnapshot{}
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimRight(raw, "\r")
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 8)
		if parts[0] == "NOW" && len(parts) >= 3 {
			snap.NowNanos, _ = strconv.ParseInt(parts[1], 10, 64)
			snap.ActiveBizThreads, _ = strconv.Atoi(parts[2])
			continue
		}
		if parts[0] == "THREAD" && len(parts) >= 8 {
			tid, _ := strconv.ParseInt(parts[1], 10, 64)
			cpuNs, _ := strconv.ParseInt(parts[2], 10, 64)
			snap.Threads = append(snap.Threads, AgentThreadSample{
				ThreadID:      tid,
				CPUNanos:      cpuNs,
				State:         parts[3],
				SelectorSpin:  parts[4] == "1",
				IOReactor:     parts[5] == "1",
				Name:          parts[6],
				TopStackTrace: parts[7],
			})
		}
	}
	return snap, nil
}

func (c *AgentClient) RequestShutdown() error {
	code, _, err := c.do(http.MethodPost, "/shutdown", nil, 2*time.Second)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("shutdown status %d", code)
	}
	return nil
}
