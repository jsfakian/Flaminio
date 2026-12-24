package domain

import "slices"

// Forget takes every store of node out of the chunk's releases: the node is gone for good, and
// nobody will confirm them (docs/issues/13, S19). It reports whether it took any.
func Forget(ch *IdentityChunk, node string) bool {
	if ch == nil {
		return false
	}
	kept := slices.DeleteFunc(slices.Clone(ch.ReleasedRefs), func(r ReplicaRef) bool { return r.Node == node })
	if len(kept) == len(ch.ReleasedRefs) {
		return false
	}
	if len(kept) == 0 {
		kept = nil
	}
	ch.ReleasedRefs = kept
	return true
}
