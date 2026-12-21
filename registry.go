package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

type RegistryEntry struct {
	InstanceID      string `json:"instanceId"` // "<projectSlug>@<hash8>:<instanceName>"
	WorkspaceHash   string `json:"workspaceHash"`
	ProjectName     string `json:"projectName"`  // Root pom artifactId or directory basename
	InstanceName    string `json:"instanceName"` // e.g. "order-web", "j17", "default"
	RootDir         string `json:"rootDir"`
	EntryModule     string `json:"entryModule"`
	MainClass       string `json:"mainClass"`
	SupervisorPID   int    `json:"supervisorPid"`
	AppPID          int    `json:"appPid"`
	ControlPort     int    `json:"controlPort"`
	AppPort         int    `json:"appPort"`
	ContextPath     string `json:"contextPath"`
	JavaMajor       int    `json:"javaMajor"`
	JavaVersion     string `json:"javaVersion"`
	JDKHome         string `json:"jdkHome"`
	EnhancedHotSwap bool   `json:"enhancedHotSwap"`
	State           string `json:"state"`
	StartedAt       string `json:"startedAt"`
	UpdatedAt       string `json:"updatedAt"`
}

func GlobalJdevDir() string {
	if custom := strings.TrimSpace(os.Getenv("JDEV_HOME")); custom != "" {
		return filepath.Clean(custom)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".jdev")
	}
	return filepath.Join(os.TempDir(), "jdev-global")
}

func GlobalInstancesDir() string {
	return filepath.Join(GlobalJdevDir(), "instances")
}

func WorkspaceHash(rootDir string) string {
	key := normalizePathKey(rootDir)
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:4])
}

var unsafeSlugChars = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func NormalizeInstanceName(explicitName, entryModule string) string {
	raw := strings.TrimSpace(explicitName)
	if raw == "" {
		if entryModule == "" || entryModule == "." {
			raw = "default"
		} else {
			raw = filepath.Base(filepath.FromSlash(entryModule))
		}
	}
	clean := unsafeSlugChars.ReplaceAllString(raw, "-")
	clean = strings.Trim(clean, "-")
	if clean == "" {
		return "default"
	}
	return clean
}

func WorkspaceInstancesDir(rootDir string) string {
	return filepath.Join(rootDir, ".jdev", "instances")
}

func InstanceDir(rootDir, instanceName string) string {
	return filepath.Join(WorkspaceInstancesDir(rootDir), instanceName)
}

func InstanceLocalLockPath(rootDir, instanceName string) string {
	return filepath.Join(InstanceDir(rootDir, instanceName), "supervisor.json")
}

func InstanceGlobalLockPath(rootDir, instanceName string) string {
	wHash := WorkspaceHash(rootDir)
	return filepath.Join(GlobalInstancesDir(), fmt.Sprintf("%s--%s.json", wHash, instanceName))
}

func WriteRegistryEntry(entry RegistryEntry) error {
	entry.UpdatedAt = time.Now().Format(time.RFC3339)
	b, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}

	localPath := InstanceLocalLockPath(entry.RootDir, entry.InstanceName)
	if err := writeAtomicBytes(localPath, b); err != nil {
		return err
	}

	globalPath := InstanceGlobalLockPath(entry.RootDir, entry.InstanceName)
	_ = writeAtomicBytes(globalPath, b)
	return nil
}

func RemoveRegistryEntry(rootDir, instanceName string, expectedSupervisorPID int) {
	for _, p := range []string{
		InstanceLocalLockPath(rootDir, instanceName),
		InstanceGlobalLockPath(rootDir, instanceName),
	} {
		if expectedSupervisorPID > 0 {
			if raw, err := os.ReadFile(p); err == nil {
				var cur RegistryEntry
				if json.Unmarshal(raw, &cur) == nil && cur.SupervisorPID != 0 && cur.SupervisorPID != expectedSupervisorPID {
					continue
				}
			}
		}
		_ = os.Remove(p)
	}
}

func writeAtomicBytes(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func readRegistryEntriesFromDir(dir string) []RegistryEntry {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []RegistryEntry
	for _, e := range entries {
		var metaPath string
		if e.IsDir() {
			metaPath = filepath.Join(dir, e.Name(), "supervisor.json")
		} else if strings.HasSuffix(e.Name(), ".json") {
			metaPath = filepath.Join(dir, e.Name())
		} else {
			continue
		}
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			continue
		}
		var item RegistryEntry
		if err := json.Unmarshal(raw, &item); err != nil || item.ControlPort <= 0 {
			continue
		}
		if !IsProcessAlive(item.SupervisorPID) {
			// Prune dead supervisor locks automatically
			_ = os.Remove(metaPath)
			if item.RootDir != "" && item.InstanceName != "" {
				_ = os.Remove(InstanceLocalLockPath(item.RootDir, item.InstanceName))
				_ = os.Remove(InstanceGlobalLockPath(item.RootDir, item.InstanceName))
			}
			continue
		}
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ProjectName != out[j].ProjectName {
			return out[i].ProjectName < out[j].ProjectName
		}
		return out[i].InstanceName < out[j].InstanceName
	})
	return out
}

func ListWorkspaceInstances(rootDir string) []RegistryEntry {
	return readRegistryEntriesFromDir(WorkspaceInstancesDir(rootDir))
}

func ListGlobalInstances() []RegistryEntry {
	global := readRegistryEntriesFromDir(GlobalInstancesDir())
	seen := make(map[string]bool, len(global))
	for _, g := range global {
		seen[fmt.Sprintf("%s:%d", g.InstanceID, g.ControlPort)] = true
	}
	return global
}

// ResolveTargetInstances selects one or more running instances based on CLI flags:
// --ctl-port, --target (global search by project/instance/module/port/path), --name (workspace instance), --all, --global.
func ResolveTargetInstances(rootDir string, explicitCtlPort int, instanceName, targetQuery string, allFlag, globalFlag bool) ([]RegistryEntry, error) {
	if explicitCtlPort > 0 {
		return []RegistryEntry{{
			InstanceName: explicitNameOr(instanceName, "explicit"),
			RootDir:      rootDir,
			ControlPort:  explicitCtlPort,
		}}, nil
	}

	if globalFlag && allFlag {
		all := ListGlobalInstances()
		return all, nil
	}

	if targetQuery != "" {
		q := strings.ToLower(strings.TrimSpace(targetQuery))
		all := ListGlobalInstances()
		// Also merge current workspace instances in case JDEV_HOME differed
		for _, w := range ListWorkspaceInstances(rootDir) {
			dup := false
			for _, g := range all {
				if g.ControlPort == w.ControlPort && g.SupervisorPID == w.SupervisorPID {
					dup = true
					break
				}
			}
			if !dup {
				all = append(all, w)
			}
		}

		var exact []RegistryEntry
		var partial []RegistryEntry
		for _, it := range all {
			portStr := strconv.Itoa(it.AppPort)
			ctlStr := strconv.Itoa(it.ControlPort)
			if strings.ToLower(it.InstanceID) == q ||
				strings.ToLower(it.InstanceName) == q ||
				strings.ToLower(it.ProjectName) == q ||
				portStr == q || ctlStr == q {
				exact = append(exact, it)
				continue
			}
			hay := strings.ToLower(strings.Join([]string{
				it.InstanceID, it.ProjectName, it.InstanceName, it.EntryModule, it.MainClass, it.RootDir,
			}, " "))
			if strings.Contains(hay, q) {
				partial = append(partial, it)
			}
		}
		if len(exact) > 0 {
			return exact, nil
		}
		if len(partial) > 0 {
			return partial, nil
		}
		return nil, fmt.Errorf("no running instance matched --target %q", targetQuery)
	}

	wsList := ListWorkspaceInstances(rootDir)
	if allFlag {
		return wsList, nil
	}

	if instanceName != "" {
		want := strings.ToLower(strings.TrimSpace(instanceName))
		for _, it := range wsList {
			if strings.ToLower(it.InstanceName) == want || strings.ToLower(it.EntryModule) == want {
				return []RegistryEntry{it}, nil
			}
		}
		return nil, fmt.Errorf("instance %q is not running in workspace %s", instanceName, rootDir)
	}

	if len(wsList) == 1 {
		return wsList, nil
	}
	return wsList, nil
}

func explicitNameOr(s, def string) string {
	if strings.TrimSpace(s) != "" {
		return s
	}
	return def
}

func mainClassExistsInDirs(mainClass string, dirs []string) bool {
	if strings.TrimSpace(mainClass) == "" {
		return true
	}
	rel := filepath.FromSlash(strings.ReplaceAll(strings.TrimSpace(mainClass), ".", "/") + ".class")
	for _, dir := range dirs {
		if st, err := os.Stat(filepath.Join(dir, rel)); err == nil && !st.IsDir() {
			return true
		}
	}
	return false
}

func dirHasClassFiles(dir string) bool {
	found := false
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}
		if strings.HasSuffix(info.Name(), ".class") {
			found = true
			return io.EOF
		}
		return nil
	})
	return found
}

// SyncClassesToInstanceDir incrementally mirrors each module's target/classes into
// .jdev/instances/<instanceName>/classes/<module> so multiple concurrent Java versions
// (e.g. Java 8 and Java 21) in the same workspace never corrupt each other's loaded bytecode
// and running JVMs on Windows never hold locks on Maven's target/classes output directory.
// It validates that MainClass exists and refuses to wipe previously staged .class files
// when an external Maven build leaves a module's target/classes empty of bytecode.
func SyncClassesToInstanceDir(layout *ProjectLayout, instanceDir string) ([]string, error) {
	baseStage := filepath.Join(instanceDir, "classes")
	srcDirs := make([]string, 0, len(layout.Modules))
	for i := len(layout.Modules) - 1; i >= 0; i-- {
		mod := layout.Modules[i]
		srcDirs = append(srcDirs, filepath.Join(moduleDirPath(layout.RootDir, mod), "target", "classes"))
	}

	if layout.MainClass != "" && !mainClassExistsInDirs(layout.MainClass, srcDirs) {
		return nil, fmt.Errorf("main class %s not found in target/classes (external Maven build may have cleaned or failed); preserving staged bytecode", layout.MainClass)
	}

	stagedDirs := make([]string, 0, len(layout.Modules))
	// Check every module before mirroring/pruning any staged directory so a partial external wipe is rejected atomically.
	for i := len(layout.Modules) - 1; i >= 0; i-- {
		mod := layout.Modules[i]
		modSlug := mod
		if modSlug == "." || modSlug == "" {
			modSlug = "_root"
		}
		srcDir := filepath.Join(moduleDirPath(layout.RootDir, mod), "target", "classes")
		dstDir := filepath.Join(baseStage, filepath.FromSlash(modSlug))
		if dirHasClassFiles(dstDir) && !dirHasClassFiles(srcDir) {
			return nil, fmt.Errorf("module %s target/classes has no .class files while staged classes exist; preserving staged bytecode", modSlug)
		}
	}

	// Reverse order so entry/web module precedes upstream modules on classpath
	for i := len(layout.Modules) - 1; i >= 0; i-- {
		mod := layout.Modules[i]
		modSlug := mod
		if modSlug == "." || modSlug == "" {
			modSlug = "_root"
		}
		srcDir := filepath.Join(moduleDirPath(layout.RootDir, mod), "target", "classes")
		dstDir := filepath.Join(baseStage, filepath.FromSlash(modSlug))
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			return nil, err
		}
		if st, err := os.Stat(srcDir); err == nil && st.IsDir() {
			if err := incrementalMirrorDir(srcDir, dstDir); err != nil {
				return nil, err
			}
		}
		stagedDirs = append(stagedDirs, dstDir)
	}
	return stagedDirs, nil
}

func incrementalMirrorDir(srcDir, dstDir string) error {
	seenRel := make(map[string]bool, 256)

	err := filepath.Walk(srcDir, func(srcPath string, srcInfo os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, err := filepath.Rel(srcDir, srcPath)
		if err != nil || rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		seenRel[relSlash] = true
		dstPath := filepath.Join(dstDir, rel)

		if srcInfo.IsDir() {
			return os.MkdirAll(dstPath, 0o755)
		}

		if dstInfo, statErr := os.Stat(dstPath); statErr == nil && !dstInfo.IsDir() {
			if dstInfo.Size() == srcInfo.Size() && dstInfo.ModTime().UnixNano() == srcInfo.ModTime().UnixNano() {
				return nil
			}
		}

		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		if err := copyFilePreserveTime(srcPath, dstPath, srcInfo.ModTime()); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Remove stale files in dstDir that no longer exist in srcDir
	var dirsToCheck []string
	_ = filepath.Walk(dstDir, func(dstPath string, dstInfo os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		rel, err := filepath.Rel(dstDir, dstPath)
		if err != nil || rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if dstInfo.IsDir() {
			if !seenRel[relSlash] {
				dirsToCheck = append(dirsToCheck, dstPath)
			}
			return nil
		}
		if !seenRel[relSlash] {
			_ = os.Remove(dstPath)
		}
		return nil
	})
	for i := len(dirsToCheck) - 1; i >= 0; i-- {
		_ = os.RemoveAll(dirsToCheck[i])
	}
	return nil
}

func copyFilePreserveTime(src, dst string, modTime time.Time) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := fmt.Sprintf("%s.tmp.%d", dst, os.Getpid())
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(tmp)
		if copyErr != nil {
			return copyErr
		}
		return closeErr
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chtimes(dst, modTime, modTime)
	return nil
}
