package store

import (
	"fmt"
	"sort"
	"strings"
)

// SourcePriority maps a normalized relative source root prefix to a scheduling priority.
// Higher Priority values are claimed and processed first; default priority is 0.
type SourcePriority struct {
	Prefix   string
	Priority int
}

// PriorityAwareItemStore is optionally implemented by CompileItemStore backends
// that support source-level priority ordering in Claim.
type PriorityAwareItemStore interface {
	SetSourcePriorities(priorities []SourcePriority)
}

// ApplySourcePriorities configures source priorities on items if supported.
func ApplySourcePriorities(items CompileItemStore, priorities []SourcePriority) {
	if pa, ok := items.(PriorityAwareItemStore); ok {
		pa.SetSourcePriorities(priorities)
	}
}

// NormalizeSourcePriorities filters out zero-priority entries and sorts by
// descending prefix length so more specific paths match first.
func NormalizeSourcePriorities(priorities []SourcePriority) []SourcePriority {
	var out []SourcePriority
	for _, p := range priorities {
		prefix := strings.TrimSuffix(strings.TrimSpace(p.Prefix), "/")
		if prefix == "" || p.Priority == 0 {
			continue
		}
		out = append(out, SourcePriority{Prefix: prefix, Priority: p.Priority})
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i].Prefix) != len(out[j].Prefix) {
			return len(out[i].Prefix) > len(out[j].Prefix)
		}
		return out[i].Prefix < out[j].Prefix
	})
	return out
}

// PriorityForPath returns the configured priority for sourcePath, or 0 if none matches.
// Assumes priorities are normalized (longest prefix first).
func PriorityForPath(priorities []SourcePriority, sourcePath string) int {
	for _, p := range priorities {
		if sourcePath == p.Prefix || strings.HasPrefix(sourcePath, p.Prefix+"/") {
			return p.Priority
		}
	}
	return 0
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// BuildPriorityOrderBy builds a SQL ORDER BY clause that orders higher-priority
// sources first and falls back to source_path ASC.
func BuildPriorityOrderBy(priorities []SourcePriority, nextParam func() string) (string, []any) {
	if len(priorities) == 0 {
		return "source_path", nil
	}
	var b strings.Builder
	args := make([]any, 0, len(priorities)*2)
	b.WriteString("CASE")
	for _, p := range priorities {
		eqParam := nextParam()
		likeParam := nextParam()
		fmt.Fprintf(&b, ` WHEN (source_path = %s OR source_path LIKE %s ESCAPE '\') THEN %d`, eqParam, likeParam, p.Priority)
		args = append(args, p.Prefix, likeEscaper.Replace(p.Prefix)+"/%")
	}
	b.WriteString(" ELSE 0 END DESC, source_path ASC")
	return b.String(), args
}
