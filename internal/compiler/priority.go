package compiler

import (
	"path/filepath"

	"github.com/xoai/sage-wiki/internal/config"
	"github.com/xoai/sage-wiki/internal/store"
)

// ResolveSourcePriorities converts configured sources into normalized
// SourcePriority rules relative to projectDir (longest prefix first).
func ResolveSourcePriorities(projectDir string, sources []config.Source) []store.SourcePriority {
	raw := make([]store.SourcePriority, 0, len(sources))
	for _, src := range sources {
		if src.Priority == 0 {
			continue
		}
		prefix := filepath.ToSlash(filepath.Clean(src.Path))
		if filepath.IsAbs(prefix) {
			if rel, err := filepath.Rel(projectDir, prefix); err == nil {
				prefix = filepath.ToSlash(rel)
			}
		}
		raw = append(raw, store.SourcePriority{
			Prefix:   prefix,
			Priority: src.Priority,
		})
	}
	return store.NormalizeSourcePriorities(raw)
}
