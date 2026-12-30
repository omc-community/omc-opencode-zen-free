package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

// The last good list outlives the process. A restart that could not read Zen's
// live list would otherwise fall back to the shipped bootstrap, which goes stale
// as Zen retires models and makes others free. Keeping the list beside the auth
// material means a network hiccup at start-up costs nothing, and the bootstrap is
// only the first-run answer.
//
// The document holds no credential: model ids, names, limits and reasoning
// levels are public. It must not use a .json suffix: CPA's token stores and
// auth-directory watcher treat every *.json file in the auth directory
// (including dotfiles) as a credential, turning a typeless JSON file into an
// "unknown" credential entry. Every failure here is silent; a list that cannot
// be saved still serves this process, and losing it costs one live read.

// modelsFileName is the document's name inside the auth directory.
const modelsFileName = ".opencode-zen-free-models.state"

// legacyModelsFileName is the pre-fix filename inside the auth directory.
// Existing deployments that upgraded from an older plugin may still have it on
// disk; ensureStoredModels migrates any valid snapshot and removes the legacy
// file.
const legacyModelsFileName = ".opencode-zen-free-models.json"

type storedModels struct {
	Version int        `json:"version"`
	SavedAt time.Time  `json:"saved_at"`
	Models  []zenModel `json:"models"`
}

var storeMu sync.Mutex
var storeLoaded bool

func modelsFilePath() string {
	dir := knownAuthDir()
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Join(dir, modelsFileName)
}

func legacyModelsFilePath() string {
	dir := knownAuthDir()
	if strings.TrimSpace(dir) == "" {
		return ""
	}
	return filepath.Join(dir, legacyModelsFileName)
}

func parseStoredModels(raw []byte) (storedModels, map[string]zenModel, bool) {
	var document storedModels
	if json.Unmarshal(raw, &document) != nil || len(document.Models) == 0 {
		return storedModels{}, nil, false
	}
	loaded := make(map[string]zenModel, len(document.Models))
	for _, m := range document.Models {
		if key := strings.TrimSpace(m.Key); key != "" {
			loaded[key] = m
		}
	}
	if len(loaded) == 0 {
		return storedModels{}, nil, false
	}
	return document, loaded, true
}

// writeStoredModelsLocked atomically replaces path with raw. Caller must hold
// storeMu.
func writeStoredModelsLocked(path string, raw []byte) bool {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	tmp, err := os.CreateTemp(dir, modelsFileName+".*")
	if err != nil {
		return false
	}
	name := tmp.Name()
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(name)
		return false
	}
	if err = os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return false
	}
	if err = os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return false
	}
	return true
}

// ensureStoredModels reads the last good list once per process, unless a live
// list has already been read. It never overwrites a fresher answer, and it
// migrates any legacy .json snapshot to the current non-.json path.
func ensureStoredModels() {
	path := modelsFilePath()
	legacyPath := legacyModelsFilePath()
	storeMu.Lock()
	if storeLoaded {
		storeMu.Unlock()
		return
	}
	storeLoaded = true
	if path == "" {
		storeMu.Unlock()
		return
	}

	var doc storedModels
	var loaded map[string]zenModel
	var ok bool
	if raw, err := os.ReadFile(path); err == nil {
		doc, loaded, ok = parseStoredModels(raw)
	}

	legacyExists := false
	var legacyRaw []byte
	var legacyDoc storedModels
	var legacyLoaded map[string]zenModel
	var legacyOK bool
	if legacyPath != "" {
		if raw, err := os.ReadFile(legacyPath); err == nil {
			legacyExists = true
			legacyRaw = raw
			legacyDoc, legacyLoaded, legacyOK = parseStoredModels(raw)
		}
	}

	chosen := loaded
	needWrite := false
	if legacyOK && (!ok || legacyDoc.SavedAt.After(doc.SavedAt)) {
		chosen = legacyLoaded
		needWrite = true
	}

	if legacyExists {
		if needWrite {
			if writeStoredModelsLocked(path, legacyRaw) {
				_ = os.Remove(legacyPath)
			}
		} else {
			_ = os.Remove(legacyPath)
		}
	}

	if len(chosen) == 0 {
		storeMu.Unlock()
		return
	}
	zen.mu.Lock()
	if !zen.listed {
		zen.known = chosen
		zen.stored = true
	}
	zen.mu.Unlock()
	storeMu.Unlock()
}

// saveStoredModels writes the list that was just read. The document is replaced
// atomically so a reader never sees half a file.
func saveStoredModels(models map[string]zenModel) {
	path := modelsFilePath()
	if path == "" {
		return
	}
	legacyPath := legacyModelsFilePath()
	list := modelSlice(models)
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	document := storedModels{Version: 1, SavedAt: time.Now().UTC(), Models: list}
	raw, err := json.Marshal(document)
	if err != nil {
		return
	}
	storeMu.Lock()
	defer storeMu.Unlock()
	if writeStoredModelsLocked(path, raw) && legacyPath != "" {
		_ = os.Remove(legacyPath)
	}
}

// sameModels reports a list that did not change, so an unchanged answer does not
// rewrite the document every minute.
func sameModels(a, b map[string]zenModel) bool { return reflect.DeepEqual(a, b) }
