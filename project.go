package main

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// ProjectLayout holds auto-discovered Maven modules, runnable entry module, main class,
// target JDK major version, base package, and default HTTP port/context-path.
type ProjectLayout struct {
	RootDir        string   `json:"rootDir"`
	ProjectName    string   `json:"projectName"`    // Root pom artifactId or directory basename
	Modules        []string `json:"modules"`        // Relative module dirs (e.g. "order-model", ...; "." for single-module)
	ArtifactIDs    []string `json:"artifactIds"`    // All workspace artifactIds
	EntryModule    string   `json:"entryModule"`    // Runnable module dir (e.g. "order-web" or ".")
	MainClass      string   `json:"mainClass"`      // Discovered main class
	BasePackage    string   `json:"basePackage"`    // Package of MainClass
	TargetJDKMajor int      `json:"targetJdkMajor"` // e.g. 8, 11, 17, 21 (0 = any available JDK)
	StrictJDKMajor bool     `json:"strictJdkMajor"` // True when exact major is required (e.g. old Lombok < 1.18.20 requires JDK 8)
	DefaultPort    int      `json:"defaultPort"`    // Discovered server.port (0 if unknown until runtime container log)
	ContextPath    string   `json:"contextPath"`    // Discovered context-path
}

type pomXML struct {
	Parent struct {
		GroupID    string `xml:"groupId"`
		ArtifactID string `xml:"artifactId"`
		Version    string `xml:"version"`
	} `xml:"parent"`
	ArtifactID string   `xml:"artifactId"`
	Packaging  string   `xml:"packaging"`
	Modules    []string `xml:"modules>module"`
	Properties struct {
		Inner []pomPropNode `xml:",any"`
	} `xml:"properties"`
	Build struct {
		Plugins    []pomPlugin `xml:"plugins>plugin"`
		PluginMgmt []pomPlugin `xml:"pluginManagement>plugins>plugin"`
	} `xml:"build"`
	Dependencies []pomDep `xml:"dependencies>dependency"`
	DepMgmt      []pomDep `xml:"dependencyManagement>dependencies>dependency"`
}

type pomPropNode struct {
	XMLName xml.Name
	Value   string `xml:",chardata"`
}

type pomDep struct {
	GroupID    string `xml:"groupId"`
	ArtifactID string `xml:"artifactId"`
	Version    string `xml:"version"`
}

type pomPlugin struct {
	GroupID       string `xml:"groupId"`
	ArtifactID    string `xml:"artifactId"`
	Configuration struct {
		MainClass            string   `xml:"mainClass"`
		StartClass           string   `xml:"start-class"`
		Source               string   `xml:"source"`
		Target               string   `xml:"target"`
		Release              string   `xml:"release"`
		Skip                 string   `xml:"skip"`
		AnnotationProcessors []pomDep `xml:"annotationProcessorPaths>path"`
	} `xml:"configuration"`
}

type pomModuleEntry struct {
	relDir string
	pom    *pomXML
}

func DiscoverProjectLayout(rootDir, explicitEntryModule, explicitMainClass string) (*ProjectLayout, error) {
	rootPomPath := filepath.Join(rootDir, "pom.xml")
	rootPom, err := parsePomFile(rootPomPath)
	if err != nil {
		return nil, fmt.Errorf("parse root pom.xml: %w", err)
	}

	projName := strings.TrimSpace(rootPom.ArtifactID)
	if projName == "" {
		projName = filepath.Base(filepath.Clean(rootDir))
	}
	layout := &ProjectLayout{
		RootDir:     rootDir,
		ProjectName: projName,
	}

	props := make(map[string]string)
	collectPomProps(rootPom, props)

	var allMods []pomModuleEntry

	var walkModules func(relDir string, p *pomXML)
	walkModules = func(relDir string, p *pomXML) {
		if p.ArtifactID != "" {
			layout.ArtifactIDs = append(layout.ArtifactIDs, p.ArtifactID)
		}
		collectPomProps(p, props)
		if len(p.Modules) == 0 {
			layout.Modules = append(layout.Modules, relDir)
			allMods = append(allMods, pomModuleEntry{relDir: relDir, pom: p})
			return
		}
		for _, child := range p.Modules {
			child = strings.TrimSpace(child)
			if child == "" {
				continue
			}
			var childRel string
			if relDir == "." || relDir == "" {
				childRel = filepath.ToSlash(filepath.Clean(child))
			} else {
				childRel = filepath.ToSlash(filepath.Join(relDir, child))
			}
			childPomPath := filepath.Join(rootDir, filepath.FromSlash(childRel), "pom.xml")
			if cp, err := parsePomFile(childPomPath); err == nil {
				walkModules(childRel, cp)
			}
		}
	}

	walkModules(".", rootPom)
	if len(layout.Modules) == 0 {
		layout.Modules = []string{"."}
		allMods = append(allMods, pomModuleEntry{relDir: ".", pom: rootPom})
	}

	// 1. Discover target JDK major version
	layout.TargetJDKMajor, layout.StrictJDKMajor = detectTargetJDKMajor(rootDir, rootPom, allMods, props)

	// 2. Discover runnable entry module and mainClass
	if explicitEntryModule != "" {
		layout.EntryModule = filepath.ToSlash(filepath.Clean(explicitEntryModule))
	}
	if explicitMainClass != "" {
		layout.MainClass = strings.TrimSpace(explicitMainClass)
	}

	if layout.EntryModule == "" || layout.MainClass == "" {
		// Check plugins (spring-boot-maven-plugin / exec-maven-plugin / maven-jar-plugin) across leaf modules
		for _, m := range allMods {
			if layout.EntryModule != "" && m.relDir != layout.EntryModule {
				continue
			}
			hasBootPlugin, mc := inspectEntryPlugins(m.pom, props)
			if hasBootPlugin || mc != "" {
				if layout.EntryModule == "" {
					layout.EntryModule = m.relDir
				}
				if layout.MainClass == "" && mc != "" {
					layout.MainClass = mc
				}
			}
		}
	}

	// Fallback: scan Java sources for @SpringBootApplication or public static void main(String
	if layout.MainClass == "" {
		for i := len(allMods) - 1; i >= 0; i-- {
			m := allMods[i]
			if layout.EntryModule != "" && m.relDir != layout.EntryModule {
				continue
			}
			if mc := scanModuleForMainClass(rootDir, m.relDir); mc != "" {
				layout.MainClass = mc
				if layout.EntryModule == "" {
					layout.EntryModule = m.relDir
				}
				break
			}
		}
	}

	if layout.EntryModule == "" {
		layout.EntryModule = layout.Modules[len(layout.Modules)-1]
	}
	if layout.MainClass != "" {
		if dot := strings.LastIndexByte(layout.MainClass, '.'); dot > 0 {
			layout.BasePackage = layout.MainClass[:dot]
		}
	}

	// 3. Discover default server.port and context-path from local config files (if present)
	port, ctxPath := discoverServerConfig(rootDir, layout.EntryModule)
	layout.DefaultPort = port
	layout.ContextPath = ctxPath

	return layout, nil
}

func parsePomFile(path string) (*pomXML, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var p pomXML
	if err := xml.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

func collectPomProps(p *pomXML, out map[string]string) {
	for _, n := range p.Properties.Inner {
		k := strings.TrimSpace(n.XMLName.Local)
		v := strings.TrimSpace(n.Value)
		if k != "" && v != "" {
			out[k] = v
		}
	}
}

func resolvePropValue(val string, props map[string]string) string {
	val = strings.TrimSpace(val)
	for i := 0; i < 4; i++ {
		if strings.HasPrefix(val, "${") && strings.HasSuffix(val, "}") {
			key := val[2 : len(val)-1]
			if next, ok := props[key]; ok {
				val = strings.TrimSpace(next)
				continue
			}
			return ""
		}
		break
	}
	return val
}

func parseJavaMajor(raw string) int {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	if strings.HasPrefix(s, "1.") {
		s = strings.TrimPrefix(s, "1.")
	}
	// Take leading digits (e.g. "8", "17", "21.0.2" -> 8, 17, 21)
	end := 0
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0
	}
	n, err := strconv.Atoi(s[:end])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func detectTargetJDKMajor(rootDir string, rootPom *pomXML, mods []pomModuleEntry, props map[string]string) (major int, strict bool) {
	// Check if legacy Lombok (< 1.18.20) is used; if so, JDK > 11 breaks javac due to jdk.compiler module encapsulation
	allPoms := []*pomXML{rootPom}
	for _, m := range mods {
		if m.pom != rootPom {
			allPoms = append(allPoms, m.pom)
		}
	}
	var lombokVer string
	var explicitCompilerMajor int
	for _, p := range allPoms {
		plugins := append([]pomPlugin{}, p.Build.Plugins...)
		plugins = append(plugins, p.Build.PluginMgmt...)
		for _, pl := range plugins {
			if pl.ArtifactID == "maven-compiler-plugin" {
				for _, cand := range []string{pl.Configuration.Release, pl.Configuration.Target, pl.Configuration.Source} {
					if v := parseJavaMajor(resolvePropValue(cand, props)); v > 0 && explicitCompilerMajor == 0 {
						explicitCompilerMajor = v
					}
				}
				for _, ap := range pl.Configuration.AnnotationProcessors {
					if ap.ArtifactID == "lombok" && ap.Version != "" {
						lombokVer = resolvePropValue(ap.Version, props)
					}
				}
			}
		}
		deps := append([]pomDep{}, p.Dependencies...)
		deps = append(deps, p.DepMgmt...)
		for _, d := range deps {
			if d.ArtifactID == "lombok" && d.Version != "" && lombokVer == "" {
				lombokVer = resolvePropValue(d.Version, props)
			}
		}
	}
	strictLegacy8 := isLegacyJDK8Lombok(lombokVer)

	// 1. Check .java-version / .sdkmanrc in workspace root
	if b, err := os.ReadFile(filepath.Join(rootDir, ".java-version")); err == nil {
		if v := parseJavaMajor(string(b)); v > 0 {
			return v, true
		}
	}
	if b, err := os.ReadFile(filepath.Join(rootDir, ".sdkmanrc")); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "java=") {
				if v := parseJavaMajor(strings.TrimPrefix(line, "java=")); v > 0 {
					return v, true
				}
			}
		}
	}

	// 2. Check explicit POM properties
	for _, key := range []string{"maven.compiler.release", "maven.compiler.target", "maven.compiler.source", "java.version", "jdk.version"} {
		if raw, ok := props[key]; ok {
			if v := parseJavaMajor(resolvePropValue(raw, props)); v > 0 {
				return v, strictLegacy8 && v == 8
			}
		}
	}

	if explicitCompilerMajor > 0 {
		return explicitCompilerMajor, strictLegacy8 && explicitCompilerMajor == 8
	}

	if strictLegacy8 {
		return 8, true
	}
	sbVer := resolvePropValue(props["spring-boot.version"], props)
	if sbVer == "" && (rootPom.Parent.ArtifactID == "spring-boot-starter-parent" || rootPom.Parent.ArtifactID == "spring-boot-dependencies") {
		sbVer = resolvePropValue(rootPom.Parent.Version, props)
	}
	if strings.HasPrefix(sbVer, "3.") || strings.HasPrefix(sbVer, "4.") {
		return 17, false
	}
	return 0, false
}

func isLegacyJDK8Lombok(ver string) bool {
	if !strings.HasPrefix(ver, "1.18.") && !strings.HasPrefix(ver, "1.16.") {
		return false
	}
	if strings.HasPrefix(ver, "1.16.") {
		return true
	}
	patchStr := strings.TrimPrefix(ver, "1.18.")
	end := 0
	for end < len(patchStr) && patchStr[end] >= '0' && patchStr[end] <= '9' {
		end++
	}
	if end == 0 {
		return false
	}
	patch, err := strconv.Atoi(patchStr[:end])
	return err == nil && patch < 20
}

func inspectEntryPlugins(p *pomXML, props map[string]string) (hasBootPlugin bool, mainClass string) {
	if raw, ok := props["start-class"]; ok {
		if resolved := resolvePropValue(raw, props); resolved != "" {
			mainClass = resolved
		}
	}
	for _, pl := range p.Build.Plugins {
		if strings.EqualFold(strings.TrimSpace(pl.Configuration.Skip), "true") {
			continue
		}
		if pl.ArtifactID == "spring-boot-maven-plugin" {
			hasBootPlugin = true
			if mc := resolvePropValue(pl.Configuration.MainClass, props); mc != "" {
				return true, mc
			}
			if sc := resolvePropValue(pl.Configuration.StartClass, props); sc != "" {
				return true, sc
			}
		}
		if pl.ArtifactID == "exec-maven-plugin" || pl.ArtifactID == "maven-jar-plugin" || pl.ArtifactID == "maven-shade-plugin" {
			if mc := resolvePropValue(pl.Configuration.MainClass, props); mc != "" && mainClass == "" {
				mainClass = mc
			}
		}
	}
	return hasBootPlugin, mainClass
}

var (
	javaPkgRegex  = regexp.MustCompile(`(?m)^\s*package\s+([a-zA-Z0-9_.]+)\s*;`)
	javaMainRegex = regexp.MustCompile(`public\s+static\s+void\s+main\s*\(\s*String`)
)

func scanModuleForMainClass(rootDir, modRel string) string {
	srcDir := filepath.Join(rootDir, filepath.FromSlash(modRel), "src", "main", "java")
	if _, err := os.Stat(srcDir); err != nil {
		return ""
	}
	var fallbackMain string
	var bootMain string
	_ = filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".java") {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		src := string(data)
		if !javaMainRegex.MatchString(src) {
			return nil
		}
		clsSimple := strings.TrimSuffix(info.Name(), ".java")
		fqcn := clsSimple
		if m := javaPkgRegex.FindStringSubmatch(src); len(m) >= 2 {
			fqcn = m[1] + "." + clsSimple
		}
		if strings.Contains(src, "@SpringBootApplication") {
			bootMain = fqcn
			return filepath.SkipAll
		}
		if fallbackMain == "" {
			fallbackMain = fqcn
		}
		return nil
	})
	if bootMain != "" {
		return bootMain
	}
	return fallbackMain
}

var (
	propPortRegex    = regexp.MustCompile(`(?m)^\s*server\.port\s*=\s*(\d+)`)
	propCtxPathRegex = regexp.MustCompile(`(?m)^\s*(?:server\.servlet\.context-path|server\.context-path|server\.contextPath|spring\.webflux\.base-path)\s*=\s*(\S+)`)
)

func discoverServerConfig(rootDir, entryMod string) (port int, contextPath string) {
	resDir := filepath.Join(rootDir, filepath.FromSlash(entryMod), "src", "main", "resources")
	var candidates []string
	if entries, err := os.ReadDir(resDir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			lower := strings.ToLower(e.Name())
			if (strings.HasPrefix(lower, "application") || strings.HasPrefix(lower, "bootstrap")) &&
				(strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".properties")) {
				candidates = append(candidates, filepath.Join(resDir, e.Name()))
			}
		}
	}
	// Also check local Nacos/config mirror YAML files under script/ or config/ if present
	for _, extraGlob := range []string{
		filepath.Join(rootDir, "script", "*.yaml"),
		filepath.Join(rootDir, "script", "*.yml"),
		filepath.Join(rootDir, "config", "*.yaml"),
		filepath.Join(rootDir, "config", "*.yml"),
	} {
		if matches, err := filepath.Glob(extraGlob); err == nil {
			candidates = append(candidates, matches...)
		}
	}

	for _, file := range candidates {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		text := string(raw)
		if strings.HasSuffix(strings.ToLower(file), ".properties") {
			if port == 0 {
				if m := propPortRegex.FindStringSubmatch(text); len(m) >= 2 {
					port, _ = strconv.Atoi(m[1])
				}
			}
			if contextPath == "" {
				if m := propCtxPathRegex.FindStringSubmatch(text); len(m) >= 2 {
					contextPath = strings.Trim(m[1], `"'`)
				}
			}
		} else {
			p, c := parseYAMLServerSection(text)
			if port == 0 && p > 0 {
				port = p
			}
			if contextPath == "" && c != "" {
				contextPath = c
			}
		}
	}
	return port, contextPath
}

func parseYAMLServerSection(text string) (port int, contextPath string) {
	inServer := false
	inServlet := false
	serverIndent := 0
	servletIndent := 0

	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimRight(rawLine, "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if inServer && indent <= serverIndent && !strings.HasPrefix(trimmed, "server:") {
			inServer = false
			inServlet = false
		}
		if inServlet && indent <= servletIndent && !strings.HasPrefix(trimmed, "servlet:") {
			inServlet = false
		}

		if trimmed == "server:" {
			inServer = true
			inServlet = false
			serverIndent = indent
			continue
		}
		if !inServer {
			continue
		}
		if trimmed == "servlet:" {
			inServlet = true
			servletIndent = indent
			continue
		}
		if strings.HasPrefix(trimmed, "port:") && !inServlet {
			val := strings.TrimSpace(strings.TrimPrefix(trimmed, "port:"))
			if idx := strings.IndexByte(val, '#'); idx >= 0 {
				val = strings.TrimSpace(val[:idx])
			}
			if p, err := strconv.Atoi(strings.Trim(val, `"'`)); err == nil && p > 0 {
				port = p
			}
		}
		if strings.HasPrefix(trimmed, "context-path:") || strings.HasPrefix(trimmed, "contextPath:") {
			val := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(trimmed, "context-path:"), "contextPath:"))
			if idx := strings.IndexByte(val, '#'); idx >= 0 {
				val = strings.TrimSpace(val[:idx])
			}
			contextPath = strings.Trim(val, `"'`)
		}
	}
	return port, contextPath
}
