package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

type ClasspathCache struct {
	PomHash string   `json:"pomHash"`
	OS      string   `json:"os"`
	JavaVer int      `json:"javaMajor"`
	Jars    []string `json:"jars"`
	SavedAt string   `json:"savedAt"`
}

type JDKInfo struct {
	Home             string `json:"home"`
	VersionRaw       string `json:"versionRaw"`
	Major            int    `json:"major"`
	Minor            int    `json:"minor"`
	Patch            int    `json:"patch"`
	Update           int    `json:"update"`
	EnhancedHotSwap  bool   `json:"enhancedHotSwap"`  // True when DCEVM (-XXaltjvm=dcevm) or JBR (-XX:+AllowEnhancedClassRedefinition) is available
	EnhancedVMOption string `json:"enhancedVmOption"` // "-XXaltjvm=dcevm" or "-XX:+AllowEnhancedClassRedefinition"
}

type jdkCacheItem struct {
	ModNano int64    `json:"modNano"`
	Size    int64    `json:"size"`
	Info    *JDKInfo `json:"info"`
}

type jdkInventoryCache struct {
	Entries map[string]jdkCacheItem `json:"entries"`
	Updated string                  `json:"updated"`
}

func exeSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func jdkToolPath(jdkHome, tool string) string {
	return filepath.Join(jdkHome, "bin", tool+exeSuffix())
}

var javaVersionQuoteRegex = regexp.MustCompile(`version\s+"([^"]+)"`)

func inspectJDKHome(dir string) *JDKInfo {
	if dir == "" {
		return nil
	}
	javaBin := jdkToolPath(dir, "java")
	javacBin := jdkToolPath(dir, "javac")
	if st, err := os.Stat(javaBin); err != nil || st.IsDir() {
		return nil
	}
	if st, err := os.Stat(javacBin); err != nil || st.IsDir() {
		return nil
	}
	cmd := exec.Command(javaBin, "-version")
	cmd.Env = cleanProbeEnv()
	configureChildSysProcAttr(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil
	}
	outStr := string(out)
	m := javaVersionQuoteRegex.FindStringSubmatch(outStr)
	if len(m) < 2 {
		return nil
	}
	verRaw := m[1]
	maj, min, pat, upd := parseJavaVersionTuple(verRaw)
	if maj <= 0 {
		return nil
	}

	info := &JDKInfo{
		Home:       filepath.Clean(dir),
		VersionRaw: verRaw,
		Major:      maj,
		Minor:      min,
		Patch:      pat,
		Update:     upd,
	}

	if maj <= 8 && HasDCEVM(info.Home) {
		info.EnhancedHotSwap = true
		info.EnhancedVMOption = "-XXaltjvm=dcevm"
	} else if maj >= 11 && supportsAllowEnhancedClassRedefinition(javaBin, outStr) {
		info.EnhancedHotSwap = true
		info.EnhancedVMOption = "-XX:+AllowEnhancedClassRedefinition"
	}
	return info
}

func parseJavaVersionTuple(raw string) (major, minor, patch, update int) {
	s := strings.TrimSpace(raw)
	if idx := strings.IndexAny(s, "-+"); idx > 0 {
		s = s[:idx]
	}
	if uIdx := strings.IndexByte(s, '_'); uIdx > 0 {
		update, _ = strconv.Atoi(s[uIdx+1:])
		s = s[:uIdx]
	}
	parts := strings.Split(s, ".")
	if len(parts) >= 2 && parts[0] == "1" {
		major, _ = strconv.Atoi(parts[1])
		if len(parts) >= 3 {
			patch, _ = strconv.Atoi(parts[2])
		}
		return
	}
	if len(parts) >= 1 {
		major, _ = strconv.Atoi(parts[0])
	}
	if len(parts) >= 2 {
		minor, _ = strconv.Atoi(parts[1])
	}
	if len(parts) >= 3 {
		patch, _ = strconv.Atoi(parts[2])
	}
	return
}

func compareJDKQuality(a, b *JDKInfo) int {
	if a.Major != b.Major {
		return a.Major - b.Major
	}
	if a.Minor != b.Minor {
		return a.Minor - b.Minor
	}
	if a.Patch != b.Patch {
		return a.Patch - b.Patch
	}
	if a.Update != b.Update {
		return a.Update - b.Update
	}
	if a.EnhancedHotSwap != b.EnhancedHotSwap {
		if a.EnhancedHotSwap {
			return 1
		}
		return -1
	}
	return 0
}

func supportsAllowEnhancedClassRedefinition(javaBin, versionBanner string) bool {
	lower := strings.ToLower(versionBanner + " " + javaBin)
	if !strings.Contains(lower, "jbr") && !strings.Contains(lower, "jetbrains") && !strings.Contains(lower, "dcevm") && !strings.Contains(lower, "trava") {
		return false
	}
	cmd := exec.Command(javaBin, "-XX:+AllowEnhancedClassRedefinition", "-version")
	cmd.Env = cleanProbeEnv()
	configureChildSysProcAttr(cmd)
	return cmd.Run() == nil
}

func cleanProbeEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw))
	for _, kv := range raw {
		eq := strings.IndexByte(kv, '=')
		if eq > 0 {
			switch strings.ToUpper(kv[:eq]) {
			case "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS":
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

func jdkInventoryCachePath() string {
	return filepath.Join(GlobalJdevDir(), "jdks-cache.json")
}

func loadJDKCache() map[string]jdkCacheItem {
	raw, err := os.ReadFile(jdkInventoryCachePath())
	if err != nil {
		return make(map[string]jdkCacheItem)
	}
	var c jdkInventoryCache
	if json.Unmarshal(raw, &c) != nil || c.Entries == nil {
		return make(map[string]jdkCacheItem)
	}
	return c.Entries
}

func saveJDKCache(entries map[string]jdkCacheItem) {
	c := jdkInventoryCache{
		Entries: entries,
		Updated: time.Now().Format(time.RFC3339),
	}
	if b, err := json.MarshalIndent(c, "", "  "); err == nil {
		_ = writeAtomicBytes(jdkInventoryCachePath(), b)
	}
}

func inspectJDKHomeCached(dir string, cache map[string]jdkCacheItem, forceRefresh bool) (*JDKInfo, bool) {
	if dir == "" {
		return nil, false
	}
	cleanDir := filepath.Clean(dir)
	javaBin := jdkToolPath(cleanDir, "java")
	javacBin := jdkToolPath(cleanDir, "javac")
	st, err := os.Stat(javaBin)
	if err != nil || st.IsDir() {
		return nil, false
	}
	if cst, err := os.Stat(javacBin); err != nil || cst.IsDir() {
		return nil, false
	}

	key := normalizePathKey(cleanDir)
	if !forceRefresh {
		if hit, ok := cache[key]; ok && hit.Info != nil && hit.ModNano == st.ModTime().UnixNano() && hit.Size == st.Size() {
			return hit.Info, false
		}
	}

	info := inspectJDKHome(cleanDir)
	if info != nil {
		cache[key] = jdkCacheItem{
			ModNano: st.ModTime().UnixNano(),
			Size:    st.Size(),
			Info:    info,
		}
		return info, true
	}
	return nil, false
}

func collectSystemJDKCandidates(requiredMajor int) (highPriority []string, discovered []string) {
	addHigh := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" {
			highPriority = append(highPriority, filepath.Clean(p))
		}
	}
	addDisc := func(p string) {
		p = strings.TrimSpace(p)
		if p != "" {
			discovered = append(discovered, filepath.Clean(p))
		}
	}
	addGlob := func(pattern string) {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return
		}
		for _, m := range matches {
			addDisc(m)
		}
	}

	if requiredMajor > 0 {
		addHigh(os.Getenv(fmt.Sprintf("JAVA%d_HOME", requiredMajor)))
		addHigh(os.Getenv(fmt.Sprintf("JDK%d_HOME", requiredMajor)))
	}
	for _, ver := range []int{8, 11, 17, 21, 25} {
		addDisc(os.Getenv(fmt.Sprintf("JAVA%d_HOME", ver)))
		addDisc(os.Getenv(fmt.Sprintf("JDK%d_HOME", ver)))
	}
	addHigh(os.Getenv("JAVA_HOME"))
	addHigh(os.Getenv("JDK_HOME"))

	for _, tool := range []string{"javac", "java"} {
		if binOnPath, err := exec.LookPath(tool); err == nil {
			if resolved, symErr := filepath.EvalSymlinks(binOnPath); symErr == nil {
				parent := filepath.Dir(filepath.Dir(resolved))
				if strings.EqualFold(filepath.Base(parent), "jre") {
					addHigh(filepath.Dir(parent))
				}
				addHigh(parent)
			}
		}
	}

	homeDir, _ := os.UserHomeDir()

	switch runtime.GOOS {
	case "windows":
		for _, regPath := range queryWindowsRegistryJDKHomes() {
			addDisc(regPath)
		}
		progDirs := []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramW6432"), os.Getenv("LOCALAPPDATA")}
		vendorFolders := []string{"Java", "Eclipse Adoptium", "AdoptOpenJDK", "Zulu", "BellSoft", "Amazon Corretto", "Microsoft", "SapMachine"}
		for _, base := range progDirs {
			if base == "" {
				continue
			}
			for _, vendor := range vendorFolders {
				addGlob(filepath.Join(base, vendor, "*"))
			}
		}
		if homeDir != "" {
			addGlob(filepath.Join(homeDir, ".jdks", "*"))
			addGlob(filepath.Join(homeDir, ".sdkman", "candidates", "java", "*"))
			addGlob(filepath.Join(homeDir, "scoop", "apps", "*jdk*", "current"))
		}
	case "darwin":
		if requiredMajor > 0 {
			verArg := strconv.Itoa(requiredMajor)
			if requiredMajor == 8 {
				verArg = "1.8"
			}
			if out, err := exec.Command("/usr/libexec/java_home", "-v", verArg).Output(); err == nil {
				addHigh(string(out))
			}
		}
		if out, err := exec.Command("/usr/libexec/java_home").Output(); err == nil {
			addDisc(string(out))
		}
		addGlob("/opt/homebrew/opt/openjdk*/libexec/openjdk.jdk/Contents/Home")
		addGlob("/usr/local/opt/openjdk*/libexec/openjdk.jdk/Contents/Home")
		addGlob("/Library/Java/JavaVirtualMachines/*/Contents/Home")
		if homeDir != "" {
			addGlob(filepath.Join(homeDir, "Library", "Java", "JavaVirtualMachines", "*", "Contents", "Home"))
			addGlob(filepath.Join(homeDir, ".sdkman", "candidates", "java", "*"))
			addGlob(filepath.Join(homeDir, ".jdks", "*"))
		}
	default:
		addGlob("/usr/lib/jvm/*")
		addGlob("/usr/java/*")
		addGlob("/opt/java/*")
		addGlob("/opt/jdk*")
		if homeDir != "" {
			addGlob(filepath.Join(homeDir, ".sdkman", "candidates", "java", "*"))
			addGlob(filepath.Join(homeDir, ".jdks", "*"))
		}
	}
	return highPriority, discovered
}

// DiscoverAllJDKs returns all valid JDK installations on the machine (cached globally in ~/.jdev/jdks-cache.json).
func DiscoverAllJDKs(forceRefresh bool) []*JDKInfo {
	cache := loadJDKCache()
	dirty := false
	high, disc := collectSystemJDKCandidates(0)

	seen := make(map[string]bool)
	var list []*JDKInfo
	for _, c := range append(high, disc...) {
		key := normalizePathKey(c)
		if seen[key] {
			continue
		}
		seen[key] = true
		info, updated := inspectJDKHomeCached(c, cache, forceRefresh)
		if updated {
			dirty = true
		}
		if info != nil {
			list = append(list, info)
		}
	}
	if dirty || forceRefresh {
		saveJDKCache(cache)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].Major != list[j].Major {
			return list[i].Major > list[j].Major
		}
		return compareJDKQuality(list[i], list[j]) > 0
	})
	return list
}

// ResolveJDKHome selects the best installed JDK matching requiredMajor (backed by the global JDK inventory cache).
func ResolveJDKHome(explicit string, requiredMajor int, strictMajor bool) (*JDKInfo, error) {
	cache := loadJDKCache()
	dirty := false
	defer func() {
		if dirty {
			saveJDKCache(cache)
		}
	}()

	if explicit != "" {
		info, updated := inspectJDKHomeCached(explicit, cache, false)
		if updated {
			dirty = true
		}
		if info == nil {
			return nil, fmt.Errorf("invalid JDK directory --jdk %q (missing bin/java or bin/javac)", explicit)
		}
		if requiredMajor > 0 && strictMajor && info.Major != requiredMajor {
			return nil, fmt.Errorf("--jdk %q is Java %d (%s), but project strictly requires Java %d", explicit, info.Major, info.VersionRaw, requiredMajor)
		}
		return info, nil
	}

	highPriority, discovered := collectSystemJDKCandidates(requiredMajor)

	for _, c := range highPriority {
		info, updated := inspectJDKHomeCached(c, cache, false)
		if updated {
			dirty = true
		}
		if info == nil {
			continue
		}
		if requiredMajor == 0 || info.Major == requiredMajor {
			return info, nil
		}
	}

	var exactMatches []*JDKInfo
	var upwardMatches []*JDKInfo
	seen := make(map[string]bool)
	for _, c := range append(highPriority, discovered...) {
		key := normalizePathKey(c)
		if seen[key] {
			continue
		}
		seen[key] = true
		info, updated := inspectJDKHomeCached(c, cache, false)
		if updated {
			dirty = true
		}
		if info == nil {
			continue
		}
		if requiredMajor == 0 || info.Major == requiredMajor {
			exactMatches = append(exactMatches, info)
		} else if !strictMajor && info.Major > requiredMajor {
			upwardMatches = append(upwardMatches, info)
		}
	}

	if len(exactMatches) > 0 {
		sort.SliceStable(exactMatches, func(i, j int) bool {
			return compareJDKQuality(exactMatches[i], exactMatches[j]) > 0
		})
		return exactMatches[0], nil
	}
	if len(upwardMatches) > 0 {
		sort.SliceStable(upwardMatches, func(i, j int) bool {
			if upwardMatches[i].Major != upwardMatches[j].Major {
				return upwardMatches[i].Major < upwardMatches[j].Major
			}
			return compareJDKQuality(upwardMatches[i], upwardMatches[j]) > 0
		})
		return upwardMatches[0], nil
	}

	if requiredMajor > 0 {
		return nil, fmt.Errorf("JDK %d not found on %s/%s (set JAVA_HOME / JAVA%d_HOME or pass --jdk <path> / --java-version)",
			requiredMajor, runtime.GOOS, runtime.GOARCH, requiredMajor)
	}
	return nil, fmt.Errorf("no valid JDK found on %s/%s (set JAVA_HOME or pass --jdk <path>)", runtime.GOOS, runtime.GOARCH)
}

func queryWindowsRegistryJDKHomes() []string {
	if runtime.GOOS != "windows" {
		return nil
	}
	var homes []string
	for _, key := range []string{
		`HKLM\SOFTWARE\JavaSoft\Java Development Kit`,
		`HKLM\SOFTWARE\JavaSoft\JDK`,
	} {
		cmd := exec.Command("reg", "query", key, "/s", "/v", "JavaHome")
		configureChildSysProcAttr(cmd)
		out, err := cmd.Output()
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			trimmed := strings.TrimSpace(line)
			if !strings.HasPrefix(strings.ToLower(trimmed), "javahome") {
				continue
			}
			idx := strings.Index(strings.ToUpper(trimmed), "REG_SZ")
			if idx > 0 {
				val := strings.TrimSpace(trimmed[idx+len("REG_SZ"):])
				if val != "" {
					homes = append(homes, val)
				}
			}
		}
	}
	return homes
}

func HasDCEVM(jdkHome string) bool {
	relCandidates := []string{
		filepath.Join("jre", "bin", "dcevm", "jvm.dll"),
		filepath.Join("bin", "dcevm", "jvm.dll"),
		filepath.Join("jre", "lib", "dcevm", "libjvm.dylib"),
		filepath.Join("lib", "dcevm", "libjvm.dylib"),
		filepath.Join("jre", "lib", "amd64", "dcevm", "libjvm.so"),
		filepath.Join("jre", "lib", "aarch64", "dcevm", "libjvm.so"),
		filepath.Join("lib", "dcevm", "libjvm.so"),
	}
	for _, rel := range relCandidates {
		if _, err := os.Stat(filepath.Join(jdkHome, rel)); err == nil {
			return true
		}
	}
	return false
}

func normalizePathKey(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func buildJDKEnv(jdkHome string) []string {
	return buildJDKEnvForMajor(jdkHome, 0)
}

// buildJDKEnvForMajor constructs an isolated environment for a child Java/Maven process,
// sanitizing global JAVA_TOOL_OPTIONS / _JAVA_OPTIONS / JDK_JAVA_OPTIONS / MAVEN_OPTS flags
// so Java 8 and Java 17/21+ processes running in parallel never crash each other.
func buildJDKEnvForMajor(jdkHome string, jdkMajor int) []string {
	binDir := filepath.Join(jdkHome, "bin")
	rawEnv := os.Environ()
	out := make([]string, 0, len(rawEnv)+2)
	pathUpdated := false
	javaHomeSet := false

	for _, kv := range rawEnv {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			out = append(out, kv)
			continue
		}
		k := kv[:eq]
		v := kv[eq+1:]
		switch strings.ToUpper(k) {
		case "JAVA_HOME":
			out = append(out, "JAVA_HOME="+jdkHome)
			javaHomeSet = true
		case "CLASSPATH":
			continue
		case "JDK_JAVA_OPTIONS":
			if jdkMajor > 0 && jdkMajor <= 8 {
				continue
			}
			san := sanitizeJVMOptionEnv(v, jdkMajor)
			if san != "" {
				out = append(out, k+"="+san)
			}
		case "JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "MAVEN_OPTS":
			san := sanitizeJVMOptionEnv(v, jdkMajor)
			if san != "" {
				out = append(out, k+"="+san)
			}
		case "PATH":
			out = append(out, k+"="+binDir+string(os.PathListSeparator)+v)
			pathUpdated = true
		default:
			out = append(out, kv)
		}
	}
	if !javaHomeSet {
		out = append(out, "JAVA_HOME="+jdkHome)
	}
	if !pathUpdated {
		out = append(out, "PATH="+binDir)
	}
	return out
}

func sanitizeJVMOptionEnv(opts string, jdkMajor int) string {
	if jdkMajor <= 0 || strings.TrimSpace(opts) == "" {
		return opts
	}
	tokens := strings.Fields(opts)
	var kept []string
	skipNext := false
	for _, tok := range tokens {
		if skipNext {
			skipNext = false
			continue
		}
		if jdkMajor <= 8 {
			// Flags introduced in Java 9+ that cause fatal startup failure on Java 8
			if tok == "--add-opens" || tok == "--add-exports" || tok == "--add-reads" || tok == "--add-modules" || tok == "--patch-module" {
				skipNext = true
				continue
			}
			if strings.HasPrefix(tok, "--add-opens=") || strings.HasPrefix(tok, "--add-exports=") ||
				strings.HasPrefix(tok, "--add-reads=") || strings.HasPrefix(tok, "--add-modules=") ||
				strings.HasPrefix(tok, "--illegal-access=") || strings.HasPrefix(tok, "--enable-native-access=") ||
				tok == "--enable-preview" {
				continue
			}
		} else if jdkMajor >= 9 {
			// Flags removed in Java 9/17+ that cause fatal startup failure on modern JVMs
			if strings.HasPrefix(tok, "-XX:PermSize=") || strings.HasPrefix(tok, "-XX:MaxPermSize=") ||
				strings.HasPrefix(tok, "-Djava.ext.dirs=") || strings.HasPrefix(tok, "-Djava.endorsed.dirs=") ||
				tok == "-Xverify:none" || tok == "-noverify" {
				continue
			}
		}
		kept = append(kept, tok)
	}
	return strings.Join(kept, " ")
}

func ResolveMavenExecutable(rootDir string) (string, error) {
	if runtime.GOOS == "windows" {
		if rootDir != "" {
			wrapper := filepath.Join(rootDir, "mvnw.cmd")
			if st, err := os.Stat(wrapper); err == nil && !st.IsDir() {
				return wrapper, nil
			}
		}
		for _, name := range []string{"mvn.cmd", "mvn.bat", "mvn"} {
			if p, err := exec.LookPath(name); err == nil {
				return p, nil
			}
		}
		return "", fmt.Errorf("Maven (mvn.cmd / mvnw.cmd) not found in PATH")
	}

	if rootDir != "" {
		wrapper := filepath.Join(rootDir, "mvnw")
		if st, err := os.Stat(wrapper); err == nil && !st.IsDir() {
			return wrapper, nil
		}
	}
	if p, err := exec.LookPath("mvn"); err == nil {
		return p, nil
	}
	homeDir, _ := os.UserHomeDir()
	fallbacks := []string{
		"/opt/homebrew/bin/mvn",
		"/usr/local/bin/mvn",
		"/usr/bin/mvn",
	}
	if homeDir != "" {
		fallbacks = append([]string{
			filepath.Join(homeDir, ".sdkman", "candidates", "maven", "current", "bin", "mvn"),
		}, fallbacks...)
	}
	for _, f := range fallbacks {
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			return f, nil
		}
	}
	return "", fmt.Errorf("Maven (mvn / ./mvnw) not found in PATH")
}

func moduleDirPath(rootDir, mod string) string {
	if mod == "." || mod == "" {
		return rootDir
	}
	return filepath.Join(rootDir, filepath.FromSlash(mod))
}

func workspaceCompileLockPath(rootDir string) string {
	return filepath.Join(rootDir, ".jdev", "locks", "maven-compile.lock")
}

func workspaceLastCompiledJavaMajorPath(rootDir string) string {
	return filepath.Join(rootDir, ".jdev", "locks", "last-java-major.txt")
}

func computePomHash(layout *ProjectLayout, javaMajor int) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "OS:%s|ARCH:%s|J:%d|ROOT:%s|ENTRY:%s\x00",
		runtime.GOOS, runtime.GOARCH, javaMajor, filepath.Clean(layout.RootDir), layout.EntryModule)

	seenPom := make(map[string]bool)
	var poms []string
	addPom := func(p string) {
		k := normalizePathKey(p)
		if !seenPom[k] {
			seenPom[k] = true
			poms = append(poms, p)
		}
	}
	addPom(filepath.Join(layout.RootDir, "pom.xml"))
	for _, m := range layout.Modules {
		addPom(filepath.Join(moduleDirPath(layout.RootDir, m), "pom.xml"))
	}

	for _, p := range poms {
		data, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("read %s: %w", p, err)
		}
		rel, _ := filepath.Rel(layout.RootDir, p)
		h.Write([]byte(filepath.ToSlash(rel)))
		h.Write([]byte{0})
		h.Write(data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func isWorkspaceModuleJar(jarPath string, artifactIDs []string) bool {
	base := strings.ToLower(filepath.Base(jarPath))
	if !strings.HasSuffix(base, ".jar") {
		return false
	}
	for _, aid := range artifactIDs {
		if aid == "" {
			continue
		}
		prefix := strings.ToLower(aid) + "-"
		if strings.HasPrefix(base, prefix) {
			rest := strings.TrimSuffix(strings.TrimPrefix(base, prefix), ".jar")
			if len(rest) > 0 && (rest[0] >= '0' && rest[0] <= '9') {
				return true
			}
		}
	}
	return false
}

// ResolveThirdPartyJars resolves and caches external dependency JARs for (entryModule, javaMajor),
// protected by the workspace Maven lock so parallel instances starting together don't duplicate work.
func ResolveThirdPartyJars(layout *ProjectLayout, devDir string, jdkInfo *JDKInfo, mvnExe string, forceRefresh bool) ([]string, error) {
	pomHash, err := computePomHash(layout, jdkInfo.Major)
	if err != nil {
		return nil, err
	}
	entrySlug := NormalizeInstanceName("", layout.EntryModule)
	cacheFile := filepath.Join(devDir, fmt.Sprintf("classpath-%s-j%d.json", entrySlug, jdkInfo.Major))

	tryReadCache := func() []string {
		if forceRefresh {
			return nil
		}
		raw, err := os.ReadFile(cacheFile)
		if err != nil {
			return nil
		}
		var cached ClasspathCache
		if json.Unmarshal(raw, &cached) != nil || cached.PomHash != pomHash || len(cached.Jars) == 0 {
			return nil
		}
		for _, j := range cached.Jars {
			if _, err := os.Stat(j); err != nil {
				return nil
			}
		}
		return cached.Jars
	}

	if jars := tryReadCache(); len(jars) > 0 {
		return jars, nil
	}

	lock, err := AcquireFileLock(workspaceCompileLockPath(layout.RootDir))
	if err == nil {
		defer lock.Release()
	}
	// Double-check cache after acquiring lock
	if jars := tryReadCache(); len(jars) > 0 {
		return jars, nil
	}

	_ = os.MkdirAll(devDir, 0o755)
	suffix := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	cpCompileFile := filepath.Join(devDir, "cp-compile-"+suffix+".tmp")
	cpRuntimeFile := filepath.Join(devDir, "cp-runtime-"+suffix+".tmp")
	defer os.Remove(cpCompileFile)
	defer os.Remove(cpRuntimeFile)

	for _, item := range []struct {
		scope string
		file  string
	}{
		{"compile", cpCompileFile},
		{"runtime", cpRuntimeFile},
	} {
		var args []string
		args = append(args, "-q")
		if layout.EntryModule != "." && layout.EntryModule != "" {
			args = append(args, "-pl", layout.EntryModule)
		}
		args = append(args,
			"dependency:build-classpath",
			"-DincludeScope="+item.scope,
			"-Dmdep.outputFile="+item.file,
		)
		if err := runMavenWithOfflineFallback(layout.RootDir, jdkInfo, mvnExe, args); err != nil {
			return nil, fmt.Errorf("resolve %s classpath failed: %w", item.scope, err)
		}
	}

	cRaw, err := os.ReadFile(cpCompileFile)
	if err != nil {
		return nil, err
	}
	rRaw, err := os.ReadFile(cpRuntimeFile)
	if err != nil {
		return nil, err
	}

	var thirdPartyJars []string
	seen := make(map[string]bool)
	for _, chunk := range []string{string(cRaw), string(rRaw)} {
		for _, part := range strings.Split(strings.TrimSpace(chunk), string(os.PathListSeparator)) {
			p := strings.TrimSpace(part)
			if p == "" || isWorkspaceModuleJar(p, layout.ArtifactIDs) {
				continue
			}
			key := normalizePathKey(p)
			if !seen[key] {
				seen[key] = true
				thirdPartyJars = append(thirdPartyJars, filepath.Clean(p))
			}
		}
	}

	cacheObj := ClasspathCache{
		PomHash: pomHash,
		OS:      runtime.GOOS + "/" + runtime.GOARCH,
		JavaVer: jdkInfo.Major,
		Jars:    thirdPartyJars,
		SavedAt: time.Now().Format(time.RFC3339),
	}
	if b, err := json.MarshalIndent(cacheObj, "", "  "); err == nil {
		_ = writeAtomicBytes(cacheFile, b)
	}
	return thirdPartyJars, nil
}

// ResolveRuntimeClasspath resolves default workspace target/classes + third-party JARs (used by `warmup`).
func ResolveRuntimeClasspath(layout *ProjectLayout, devDir string, jdkInfo *JDKInfo, mvnExe string, forceRefresh bool) ([]string, error) {
	thirdPartyJars, err := ResolveThirdPartyJars(layout, devDir, jdkInfo, mvnExe, forceRefresh)
	if err != nil {
		return nil, err
	}
	entries := make([]string, 0, len(layout.Modules)+len(thirdPartyJars))
	for i := len(layout.Modules) - 1; i >= 0; i-- {
		classesDir := filepath.Join(moduleDirPath(layout.RootDir, layout.Modules[i]), "target", "classes")
		_ = os.MkdirAll(classesDir, 0o755)
		entries = append(entries, classesDir)
	}
	entries = append(entries, thirdPartyJars...)
	return entries, nil
}

func runMavenWithOfflineFallback(rootDir string, jdkInfo *JDKInfo, mvnExe string, baseArgs []string) error {
	offlineArgs := append([]string{"-o"}, baseArgs...)
	if _, err := execMaven(rootDir, jdkInfo, mvnExe, offlineArgs); err == nil {
		return nil
	}
	out, err := execMaven(rootDir, jdkInfo, mvnExe, baseArgs)
	if err != nil {
		return fmt.Errorf("%w\n%s", err, summarizeMavenErrors(out))
	}
	return nil
}

func execMaven(rootDir string, jdkInfo *JDKInfo, mvnExe string, args []string) (string, error) {
	cmd := exec.Command(mvnExe, args...)
	cmd.Dir = rootDir
	cmd.Env = buildJDKEnvForMajor(jdkInfo.Home, jdkInfo.Major)
	configureChildSysProcAttr(cmd)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func CleanJDTCorruptedClasses(layout *ProjectLayout) int {
	needle := []byte("Unresolved compilation problem")
	removed := 0
	for _, m := range layout.Modules {
		classesDir := filepath.Join(moduleDirPath(layout.RootDir, m), "target", "classes")
		_ = filepath.Walk(classesDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".class") {
				return nil
			}
			data, readErr := os.ReadFile(path)
			if readErr == nil && bytes.Contains(data, needle) {
				if os.Remove(path) == nil {
					removed++
				}
			}
			return nil
		})
	}
	return removed
}

func cleanAllWorkspaceClassFiles(layout *ProjectLayout) {
	for _, m := range layout.Modules {
		classesDir := filepath.Join(moduleDirPath(layout.RootDir, m), "target", "classes")
		_ = filepath.Walk(classesDir, func(path string, info os.FileInfo, err error) error {
			if err == nil && !info.IsDir() && strings.HasSuffix(info.Name(), ".class") {
				_ = os.Remove(path)
			}
			return nil
		})
	}
}

func RemoveDeletedJavaClassFiles(layout *ProjectLayout, deletedRelPaths []string) int {
	removed := 0
	for _, rel := range deletedRelPaths {
		norm := filepath.ToSlash(rel)
		if !strings.HasSuffix(norm, ".java") {
			continue
		}
		for _, m := range layout.Modules {
			var prefix string
			if m == "." || m == "" {
				prefix = "src/main/java/"
			} else {
				prefix = m + "/src/main/java/"
			}
			if strings.HasPrefix(norm, prefix) {
				sub := strings.TrimSuffix(strings.TrimPrefix(norm, prefix), ".java")
				classBase := filepath.Join(moduleDirPath(layout.RootDir, m), "target", "classes", filepath.FromSlash(sub))
				if os.Remove(classBase+".class") == nil {
					removed++
				}
				matches, _ := filepath.Glob(classBase + "$*.class")
				for _, inner := range matches {
					if os.Remove(inner) == nil {
						removed++
					}
				}
			}
		}
	}
	return removed
}

// CompileAndStageLocked serializes Maven incremental builds across parallel instances in the same workspace,
// ensures bytecode major consistency when switching between e.g. Java 8 and Java 21, and stages the compiled
// output into instanceDir/classes/<module> so running JVMs are completely isolated from concurrent builds.
func CompileAndStageLocked(layout *ProjectLayout, instanceDir string, jdkInfo *JDKInfo, mvnExe string, affectedModules, deletedFiles []string, needCompile bool) (stagedDirs []string, errSummary string, err error) {
	lock, lockErr := AcquireFileLock(workspaceCompileLockPath(layout.RootDir))
	if lockErr == nil {
		defer lock.Release()
	}

	if len(deletedFiles) > 0 {
		RemoveDeletedJavaClassFiles(layout, deletedFiles)
	}

	lastMajorFile := workspaceLastCompiledJavaMajorPath(layout.RootDir)
	switchedJavaMajor := false
	if raw, readErr := os.ReadFile(lastMajorFile); readErr == nil {
		if prevMajor, convErr := strconv.Atoi(strings.TrimSpace(string(raw))); convErr == nil && prevMajor > 0 && prevMajor != jdkInfo.Major {
			switchedJavaMajor = true
		}
	}

	if switchedJavaMajor {
		// Another parallel instance compiled target/classes with a different Java major version;
		// clear .class files so javac recompiles all workspace classes cleanly for jdkInfo.Major.
		cleanAllWorkspaceClassFiles(layout)
		needCompile = true
		affectedModules = nil // Compile full entry reactor
	}

	if needCompile {
		out, compErr := incrementalCompileUnlocked(layout, jdkInfo, mvnExe, affectedModules)
		if compErr != nil {
			return nil, out, compErr
		}
		_ = writeAtomicBytes(lastMajorFile, []byte(strconv.Itoa(jdkInfo.Major)+"\n"))
	}

	staged, stageErr := SyncClassesToInstanceDir(layout, instanceDir)
	if stageErr != nil {
		return nil, stageErr.Error(), stageErr
	}
	return staged, "", nil
}

func incrementalCompileUnlocked(layout *ProjectLayout, jdkInfo *JDKInfo, mvnExe string, affectedModules []string) (string, error) {
	CleanJDTCorruptedClasses(layout)

	isSingleModule := len(layout.Modules) == 1 && (layout.Modules[0] == "." || layout.Modules[0] == "")
	var baseArgs []string
	baseArgs = append(baseArgs, "compile")

	if !isSingleModule {
		targets := affectedModules
		if len(targets) == 0 {
			targets = []string{layout.EntryModule}
		} else if layout.EntryModule != "" && layout.EntryModule != "." {
			hasEntry := false
			for _, m := range targets {
				if m == layout.EntryModule {
					hasEntry = true
					break
				}
			}
			if !hasEntry {
				targets = append([]string{}, targets...)
				targets = append(targets, layout.EntryModule)
			}
		}
		baseArgs = append(baseArgs, "-pl", strings.Join(targets, ","), "-am")
	}
	baseArgs = append(baseArgs, "-Dmaven.test.skip=true")

	out, err := execMaven(layout.RootDir, jdkInfo, mvnExe, append([]string{"-o"}, baseArgs...))
	if err != nil {
		if !strings.Contains(out, "COMPILATION ERROR") && !strings.Contains(out, "Compilation failure") {
			out2, err2 := execMaven(layout.RootDir, jdkInfo, mvnExe, baseArgs)
			if err2 == nil {
				return out2, nil
			}
			return summarizeMavenErrors(out2), err2
		}
		return summarizeMavenErrors(out), err
	}
	return out, nil
}

func summarizeMavenErrors(raw string) string {
	lines := strings.Split(raw, "\n")
	var errLines []string
	for _, l := range lines {
		trimmed := strings.TrimRight(l, "\r")
		if strings.Contains(trimmed, "[ERROR]") {
			if strings.Contains(trimmed, "To see the full stack trace") ||
				strings.Contains(trimmed, "Re-run Maven using") ||
				strings.Contains(trimmed, "For more information about the errors") ||
				strings.Contains(trimmed, "-> [Help ") {
				continue
			}
			clean := strings.TrimSpace(strings.TrimPrefix(trimmed, "[ERROR]"))
			if clean != "" {
				errLines = append(errLines, clean)
			}
		}
	}
	if len(errLines) == 0 {
		if len(lines) > 35 {
			lines = lines[len(lines)-35:]
		}
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}
	if len(errLines) > 40 {
		errLines = errLines[:40]
	}
	return strings.Join(errLines, "\n")
}

func SnapshotClassDirs(classDirs []string) (map[string]*ClassMetadata, error) {
	result := make(map[string]*ClassMetadata, 512)
	for _, classesDir := range classDirs {
		if st, err := os.Stat(classesDir); err != nil || !st.IsDir() {
			continue
		}
		err := filepath.Walk(classesDir, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".class") {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			meta, err := ParseClassMetadata(data)
			if err != nil {
				sum := sha256.Sum256(data)
				rel, _ := filepath.Rel(classesDir, path)
				clsName := strings.ReplaceAll(strings.TrimSuffix(filepath.ToSlash(rel), ".class"), "/", ".")
				meta = &ClassMetadata{
					ClassName:      clsName,
					ContentHash:    hex.EncodeToString(sum[:]),
					StructuralHash: hex.EncodeToString(sum[:]),
					AnnotationHash: hex.EncodeToString(sum[:]),
				}
			}
			result[filepath.Clean(path)] = meta
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return result, nil
}
