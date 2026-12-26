package app

import (
	"slices"
	"strings"

	knowl "github.com/baldaworks/knowl/pkg/knowl/types"
)

// NormalizeSupersedes validates one scope and canonicalizes each predecessor list.
func NormalizeSupersedes(desired []DesiredSourceOwner) error {
	edges := make(map[knowl.SourceOwner]knowl.SourceOwner)
	for i, item := range desired {
		predecessors := slices.Clone(item.Supersedes)
		for _, old := range predecessors {
			if ValidateSourceOwner(old) != nil {
				return ErrSourceLifecycleInvalid
			}
			if next, exists := edges[old]; exists && next != item.Owner {
				return ErrSourceLifecycleInvalid
			}
			edges[old] = item.Owner
		}
		slices.SortFunc(predecessors, func(a, b knowl.SourceOwner) int {
			if a.Adapter != b.Adapter {
				return strings.Compare(string(a.Adapter), string(b.Adapter))
			}
			return strings.Compare(string(a.SourceID), string(b.SourceID))
		})
		desired[i].Supersedes = slices.Compact(predecessors)
		if len(item.DocumentRenames) > 0 && len(desired[i].Supersedes) != 1 {
			return ErrSourceLifecycleInvalid
		}
		seen := map[knowl.DocumentID]bool{}
		for _, pair := range item.DocumentRenames {
			if seen[pair.From] || pair.From == pair.To || strings.TrimSpace(string(pair.From)) == "" || strings.TrimSpace(string(pair.To)) == "" {
				return ErrSourceLifecycleInvalid
			}
			seen[pair.From] = true
		}
	}
	// Only desired owners can continue a chain. More hops imply a cycle.
	for _, item := range desired {
		current := item.Owner
		for hops := 0; ; hops++ {
			next, ok := edges[current]
			if !ok {
				break
			}
			if hops >= len(desired) {
				return ErrSourceLifecycleInvalid
			}
			current = next
		}
	}
	return nil
}
