package knowl

import (
	"context"
	"crypto/sha256"
	"io"
	"slices"
	"sync"

	"github.com/baldaworks/knowl/pkg/knowl/app"
)

// Hosts with the same configured database share a worker. Its current owner
// must hand off to a live connection before closing the underlying store.
var syncWorkers = struct {
	sync.Mutex
	groups map[[32]byte]*retentionGroup
}{groups: make(map[[32]byte]*retentionGroup)}

type retentionGroup struct {
	wake   chan struct{}
	owners []*retentionHandle
	cancel context.CancelFunc
	done   chan struct{}
}

type retentionHandle struct {
	key    [32]byte
	group  *retentionGroup
	store  app.SyncRetentionStore
	closer io.Closer
}

func joinRetention(config Config, store app.SyncRetentionStore, closer io.Closer) *retentionHandle {
	address := config.StorePath
	if config.StoreDriver == StorePostgres {
		address = config.PostgresDSN
	}
	key := sha256.Sum256([]byte(config.StoreDriver + "\x00" + address))
	syncWorkers.Lock()
	defer syncWorkers.Unlock()
	group := syncWorkers.groups[key]
	if group == nil {
		group = &retentionGroup{wake: make(chan struct{}, 1)}
		syncWorkers.groups[key] = group
	}
	h := &retentionHandle{key: key, group: group, store: store, closer: closer}
	group.owners = append(group.owners, h)
	if len(group.owners) == 1 {
		group.start()
	} else {
		h.signal()
	}
	return h
}

func (g *retentionGroup) start() {
	ctx, cancel := context.WithCancel(context.Background())
	g.cancel = cancel
	done := make(chan struct{})
	g.done = done
	store := g.owners[0].store
	go func() { defer close(done); app.RunSyncRetention(ctx, store, g.wake) }()
}

func (h *retentionHandle) signal() {
	select {
	case h.group.wake <- struct{}{}:
	default:
	}
}

func (h *retentionHandle) Close() error {
	syncWorkers.Lock()
	g := h.group
	for i, owner := range g.owners {
		if owner != h {
			continue
		}
		g.owners = slices.Delete(g.owners, i, i+1)
		if i == 0 {
			g.cancel()
			<-g.done
			if len(g.owners) == 0 {
				delete(syncWorkers.groups, h.key)
			} else {
				g.start()
			}
		}
		break
	}
	syncWorkers.Unlock()
	return h.closer.Close()
}
