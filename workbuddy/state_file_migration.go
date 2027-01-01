package main

import (
	"os"
	"path/filepath"
	"strings"
)

// legacyStateFilePaths finds legacy state JSON in both the configured data
// directory and the paths CPA itself reports. The latter matters when
// WORKBUDDY_DATA_DIR changed after the old files were created, or when the old
// CPA credential list caused a nested data directory to be selected.
func legacyStateFilePaths(name string) []string {
	if strings.TrimSpace(name) == "" {
		return nil
	}
	paths := make([]string, 0, 4)
	seen := make(map[string]struct{})
	add := func(path string) {
		path = strings.TrimSpace(path)
		if path == "" {
			return
		}
		path = filepath.Clean(path)
		key := strings.ToLower(path)
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		paths = append(paths, path)
	}
	add(filepath.Join(wbDataDir(), name))

	files, err := hostAuthListAll()
	if err != nil {
		return paths
	}
	if authDir := authDataDirFromHostFiles(files); authDir != "" {
		add(filepath.Join(authDir, ".codebuddy_data", name))
	}
	for _, file := range files {
		for _, candidate := range []string{file.Path, file.Name} {
			candidate = strings.TrimSpace(candidate)
			if candidate == "" {
				continue
			}
			base := filepath.Base(candidate)
			if strings.EqualFold(base, name) {
				add(candidate)
			}
			if strings.EqualFold(name, legacySessionAffinityFileName) && strings.EqualFold(base, mmLegacyStateFileName) {
				add(filepath.Join(filepath.Dir(candidate), name))
			}
		}
	}
	return paths
}

func archiveLegacyStateFiles(paths []string) {
	for _, path := range paths {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		if err := archiveLegacyStateFile(path); err != nil && !os.IsNotExist(err) {
			guardLogf("state migration: could not archive legacy file %s: %v", filepath.Base(path), err)
		}
	}
}
