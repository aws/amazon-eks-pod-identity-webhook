/*
  Copyright 2023 Amazon.com, Inc. or its affiliates. All Rights Reserved.

  Licensed under the Apache License, Version 2.0 (the "License").
  You may not use this file except in compliance with the License.
  A copy of the License is located at

      http://www.apache.org/licenses/LICENSE-2.0

  or in the "license" file accompanying this file. This file is distributed
  on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
  express or implied. See the License for the specific language governing
  permissions and limitations under the License.
*/

package filesystem

import (
	"context"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsnotify"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

const (
	workItemKey        = "key"
	workerPollInterval = 1 * time.Second
	workqueueBaseDelay = 10 * time.Millisecond
	workqueueMaxDelay  = 5 * time.Minute

	// defaultResyncInterval is how often the file is re-read regardless of
	// fsnotify events. This bounds how long the handler's state can be stale if
	// an event is dropped (e.g. inotify queue overflow), the directory watch is
	// lost, or the filesystem does not deliver inotify events at all.
	defaultResyncInterval = 1 * time.Minute
)

// FileWatcher watches a single file and trigger the given handler function
type FileWatcher struct {
	path    string
	handler FileContentHandler

	watcher *fsnotify.Watcher

	// Instead of doing the work in processEvent, a queue is used primarily to
	// make testing easier and to keep the FileWatcher simple.  A single item
	// will be added to the queue to denote the file should be reloaded.
	// Additional events will be deduped until the item is removed with Done().
	// If there is an error reloading the file, we enqueue rate limited (with a
	// max wait of 10 seconds).  The workqueue was chosen because it allows us
	// to deduplicate reloads and retry with rate limit on failure.  This
	// pattern is borrowed from
	// https://github.com/kubernetes/kubernetes/blob/3d67e162a03d0d724dc5a15a0617c5e8572c7b4a/staging/src/k8s.io/apiserver/pkg/server/dynamiccertificates/dynamic_serving_content.go
	queue workqueue.RateLimitingInterface

	// resyncInterval is how often the file is reloaded and, if needed, the
	// directory watch is re-established.
	resyncInterval time.Duration

	// lastHash is the hash of the content most recently passed to handler
	// successfully. It lets periodic resyncs skip the handler when the content
	// has not changed. Only accessed by the single worker goroutine.
	lastHash *[sha256.Size]byte
}

type FileContentHandler func(content []byte) error

// NewFileWatcher creates a FileWatcher
func NewFileWatcher(purpose string, path string, handler FileContentHandler) *FileWatcher {
	return &FileWatcher{
		path:    path,
		handler: handler,
		queue:   workqueue.NewNamedRateLimitingQueue(workqueue.NewItemExponentialFailureRateLimiter(workqueueBaseDelay, workqueueMaxDelay), purpose),

		resyncInterval: defaultResyncInterval,
	}
}

// Watch sets up the fsnotify watcher and add the file that we are interested in.  The file watcher
// and worker run in goroutines.  The goroutines are stopped when the ctx is cancelled.
//
// In addition to reacting to fsnotify events, the file is reloaded every
// resyncInterval, and the directory watch is re-established if it was lost.
// fsnotify alone is not sufficient to guarantee the handler eventually sees the
// current file content: events can be dropped on queue overflow, and the watch
// is silently removed if the directory is deleted or replaced.
func (f *FileWatcher) Watch(ctx context.Context) error {
	var err error
	f.watcher, err = fsnotify.NewWatcher()
	if err != nil {
		return err
	}

	// Register the directory watch before the initial load so that a file
	// created after the initial read always produces an event.
	dir := filepath.Dir(f.path)
	err = f.watcher.Add(dir)
	if err != nil {
		klog.Fatal(err)
	}
	needRewatch := false

	// Start listening for events.
	go func() {
		ticker := time.NewTicker(f.resyncInterval)
		defer ticker.Stop()
		for {
			select {
			case err := <-f.watcher.Errors:
				// Errors include fsnotify.ErrEventOverflow, meaning events
				// were dropped. Reload now and re-establish the watch on the
				// next resync to avoid hot-looping on a persistent error.
				klog.ErrorS(err, "Error from watcher")
				needRewatch = true
				f.queue.Add(workItemKey)
			case e := <-f.watcher.Events:
				klog.V(3).InfoS("Event received", "event", e)
				if e.Name == dir && (e.Op&(fsnotify.Remove|fsnotify.Rename) != 0) {
					// The watched directory itself was removed or moved,
					// so the watch no longer observes f.path.
					needRewatch = true
					if f.rewatch(dir) {
						needRewatch = false
					}
					f.queue.Add(workItemKey)
					continue
				}
				f.processEvent(e)
			case <-ticker.C:
				if needRewatch && f.rewatch(dir) {
					needRewatch = false
				}
				f.queue.Add(workItemKey)
			case <-ctx.Done():
				klog.Info("context closed, stopping FileWatcher")
				f.watcher.Close()
				return
			}
		}
	}()

	go wait.UntilWithContext(ctx, f.runWorker, workerPollInterval)

	// Trigger initial file load
	f.queue.Add(workItemKey)

	return nil
}

// rewatch removes and re-adds the directory watch. It returns true if the
// watch is in place afterwards.
func (f *FileWatcher) rewatch(dir string) bool {
	_ = f.watcher.Remove(dir)
	if err := f.watcher.Add(dir); err != nil {
		klog.ErrorS(err, "Failed to re-establish directory watch, will retry on resync", "dir", dir)
		return false
	}
	klog.InfoS("Re-established directory watch", "dir", dir)
	return true
}

// processEvent adds an item to the workqueue.
func (f *FileWatcher) processEvent(event fsnotify.Event) {
	if event.Name == f.path {
		f.queue.Add(workItemKey)
	}
}

func (f *FileWatcher) runWorker(ctx context.Context) {
	for f.processNextWorkItem(ctx) {
	}
}

func (f *FileWatcher) processNextWorkItem(ctx context.Context) (continuePoll bool) {
	k, quit := f.queue.Get()
	if quit {
		return false
	}
	defer f.queue.Done(k)

	if err := f.loadFile(); err != nil {
		klog.ErrorS(err, "failed processing files")
		f.queue.AddRateLimited(k)
		return true
	}

	f.queue.Forget(k)
	return true
}

func (f *FileWatcher) loadFile() error {
	var content []byte
	if _, err := os.Stat(f.path); !errors.Is(err, os.ErrNotExist) {
		content, err = os.ReadFile(f.path)
		if err != nil {
			return err
		}
	}

	// Skip the handler if the content is unchanged since the last successful
	// load, so periodic resyncs are cheap and do not spam logs. A missing file
	// and an empty file hash the same; the handler treats them the same too.
	//
	// This is safe because the handler's state is derived only from content:
	// re-running it on identical bytes cannot produce a different result, and
	// lastHash is recorded only when the handler returns nil, so a failed load
	// is retried. It would not be safe if a handler:
	//   - depends on state other than content (other files, the clock, remote
	//     calls), since re-running it on unchanged bytes could then differ;
	//   - returns nil without applying the content, since the skip would stop
	//     resyncs from re-applying it until the file changes;
	//   - has its in-memory state (e.g. a cache built from the file) changed by
	//     code other than the handler, since resyncs would no longer restore it.
	//     Changes to the file itself are fine: new bytes produce a new hash.
	// Such handlers should not rely on this skip.
	hash := sha256.Sum256(content)
	if f.lastHash != nil && *f.lastHash == hash {
		klog.V(5).InfoS("File content unchanged, skipping reload", "path", f.path)
		return nil
	}

	// content is nil when the file is missing.
	if err := f.handler(content); err != nil {
		return err
	}
	f.lastHash = &hash
	return nil
}
