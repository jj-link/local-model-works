package agent

import (
	"context"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"time"

	"github.com/jj-link/local-model-works/internal/runtime"
)

// dropPageCacheBeforeStart frees the memory the host's page cache holds
// before a model starts. On GB10 CUDA allocates only free pages, so files
// cached by downloads, verification, other models or file serving would
// shrink what the starting model can allocate (its KV and session store).
// The container runtime's privileged helper drops the whole cache; without
// it, the files under this agent's cache roots are dropped one by one.
func (a *Agent) dropPageCacheBeforeStart(ctx context.Context) {
	started := time.Now()
	if dropper, ok := a.rt.(runtime.PageCacheDropper); ok {
		err := dropper.DropPageCache(ctx)
		if err == nil {
			log.Printf("agent: dropped the page cache before start in %s", time.Since(started).Round(time.Millisecond))
			return
		}
		log.Printf("agent: page cache drop: %v; dropping the cache roots' files instead", err)
	}
	files := dropCacheRootFiles(ctx, a.cfg.CacheRoots)
	log.Printf("agent: dropped the page cache of %d files under the cache roots in %s", files, time.Since(started).Round(time.Millisecond))
}

// dropCacheRootFiles drops the cached pages of every regular file under
// roots, following no symlinks, and returns how many files it dropped.
func dropCacheRootFiles(ctx context.Context, roots []string) int {
	files := 0
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil || !entry.Type().IsRegular() {
				return nil
			}
			file, openErr := os.Open(path)
			if openErr != nil {
				return nil
			}
			dropFileCache(file)
			file.Close()
			files++
			return nil
		})
	}
	return files
}
