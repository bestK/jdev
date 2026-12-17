package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type ChangeBatch struct {
	ChangedFiles    []string
	DeletedFiles    []string
	AffectedModules []string
	PomChanged      bool
	ResourceChanged bool
	JavaChanged     bool
}

func (b ChangeBatch) IsEmpty() bool {
	return len(b.ChangedFiles) == 0 && len(b.DeletedFiles) == 0
}

type fileStamp struct {
	modNano int64
	size    int64
}

type WorkspaceWatcher struct {
	rootDir  string
	modules  []string
	entryMod string
	mu       sync.Mutex
	baseline map[string]fileStamp
}

func NewWorkspaceWatcher(rootDir string, modules []string, entryMod string) *WorkspaceWatcher {
	if len(modules) == 0 {
		modules = []string{"."}
	}
	w := &WorkspaceWatcher{
		rootDir:  rootDir,
		modules:  modules,
		entryMod: entryMod,
		baseline: make(map[string]fileStamp, 512),
	}
	w.ResetBaseline()
	return w
}

func (w *WorkspaceWatcher) ResetBaseline() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.baseline = w.scanFilesLocked()
}

func (w *WorkspaceWatcher) DiffAndAdvance() ChangeBatch {
	w.mu.Lock()
	defer w.mu.Unlock()

	current := w.scanFilesLocked()
	var changed []string
	var deleted []string

	for rel, cur := range current {
		prev, exists := w.baseline[rel]
		if !exists || prev.modNano != cur.modNano || prev.size != cur.size {
			changed = append(changed, rel)
		}
	}
	for rel := range w.baseline {
		if _, exists := current[rel]; !exists {
			deleted = append(deleted, rel)
		}
	}

	if len(changed) == 0 && len(deleted) == 0 {
		return ChangeBatch{}
	}
	w.baseline = current
	sort.Strings(changed)
	sort.Strings(deleted)
	return classifyChanges(w.modules, w.entryMod, changed, deleted)
}

func classifyChanges(modules []string, entryMod string, changed, deleted []string) ChangeBatch {
	var batch ChangeBatch
	batch.ChangedFiles = changed
	batch.DeletedFiles = deleted

	modSet := make(map[string]bool)
	all := make([]string, 0, len(changed)+len(deleted))
	all = append(all, changed...)
	all = append(all, deleted...)

	for _, rel := range all {
		slash := filepath.ToSlash(rel)
		lower := strings.ToLower(slash)
		if lower == "pom.xml" || strings.HasSuffix(lower, "/pom.xml") {
			batch.PomChanged = true
		}
		for _, m := range modules {
			if m == "." || m == "" {
				if strings.HasPrefix(slash, "src/main/") || lower == "pom.xml" {
					modSet["."] = true
				}
			} else if strings.HasPrefix(slash, m+"/") {
				modSet[m] = true
				break
			}
		}
		if strings.HasSuffix(lower, ".java") {
			batch.JavaChanged = true
		} else if !strings.HasSuffix(lower, "pom.xml") {
			batch.ResourceChanged = true
		}
	}

	for _, m := range modules {
		if modSet[m] {
			batch.AffectedModules = append(batch.AffectedModules, m)
		}
	}
	if batch.PomChanged && len(batch.AffectedModules) == 0 && entryMod != "" {
		batch.AffectedModules = []string{entryMod}
	}
	return batch
}

func MergeBatches(a, b ChangeBatch, modules []string, entryMod string) ChangeBatch {
	if a.IsEmpty() {
		return b
	}
	if b.IsEmpty() {
		return a
	}
	cSet := make(map[string]bool)
	dSet := make(map[string]bool)
	for _, f := range a.ChangedFiles {
		cSet[f] = true
	}
	for _, f := range a.DeletedFiles {
		dSet[f] = true
	}
	for _, f := range b.ChangedFiles {
		delete(dSet, f)
		cSet[f] = true
	}
	for _, f := range b.DeletedFiles {
		delete(cSet, f)
		dSet[f] = true
	}

	var changed, deleted []string
	for f := range cSet {
		changed = append(changed, f)
	}
	for f := range dSet {
		deleted = append(deleted, f)
	}
	sort.Strings(changed)
	sort.Strings(deleted)
	return classifyChanges(modules, entryMod, changed, deleted)
}

func isIgnoredWatchFile(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, ".") ||
		strings.HasSuffix(lower, "~") ||
		strings.HasSuffix(lower, ".swp") ||
		strings.HasSuffix(lower, ".swo") ||
		strings.HasSuffix(lower, ".tmp") ||
		strings.HasSuffix(lower, ".bak") {
		return true
	}
	for _, ext := range []string{".java", ".xml", ".yml", ".yaml", ".properties", ".json", ".txt", ".sql", ".html"} {
		if strings.HasSuffix(lower, ext) {
			return false
		}
	}
	return true
}

func (w *WorkspaceWatcher) scanFilesLocked() map[string]fileStamp {
	res := make(map[string]fileStamp, 512)

	addFile := func(absPath, relSlash string) {
		st, err := os.Stat(absPath)
		if err == nil && !st.IsDir() {
			res[relSlash] = fileStamp{
				modNano: st.ModTime().UnixNano(),
				size:    st.Size(),
			}
		}
	}

	addFile(filepath.Join(w.rootDir, "pom.xml"), "pom.xml")
	for _, m := range w.modules {
		modDir := moduleDirPath(w.rootDir, m)
		if m != "." && m != "" {
			addFile(filepath.Join(modDir, "pom.xml"), m+"/pom.xml")
		}
		srcMain := filepath.Join(modDir, "src", "main")
		if _, err := os.Stat(srcMain); err != nil {
			continue
		}
		_ = filepath.Walk(srcMain, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			if info.IsDir() {
				if strings.HasPrefix(info.Name(), ".") || info.Name() == "target" || info.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if isIgnoredWatchFile(info.Name()) {
				return nil
			}
			rel, relErr := filepath.Rel(w.rootDir, path)
			if relErr != nil {
				return nil
			}
			res[filepath.ToSlash(rel)] = fileStamp{
				modNano: info.ModTime().UnixNano(),
				size:    info.Size(),
			}
			return nil
		})
	}
	return res
}

func formatDurationShort(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(10 * time.Millisecond).String()
}
