package review

import "go.kenn.io/agentsview/internal/config"

// Supported reports whether the store can build Friction Log digests.
func Supported(store interface{ ReadOnly() bool }) bool {
	if store == nil {
		return false
	}
	if local, ok := store.(interface{ ArchiveContent() config.ArchiveContent }); ok && local.ArchiveContent().UsageOnly() {
		return false
	}
	if capable, ok := store.(interface{ FrictionAvailable() bool }); ok {
		return capable.FrictionAvailable()
	}
	return !store.ReadOnly()
}
