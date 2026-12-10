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
	"fmt"
	"github.com/stretchr/testify/assert"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type fileContentRecorder struct {
	mu      sync.Mutex
	content string
}

func (f *fileContentRecorder) record(content []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.content = string(content)
	return nil
}

func (f *fileContentRecorder) getContent() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.content
}

const defaultTimeout = 10 * time.Second
const defaultPollInterval = 1 * time.Second

func TestFileWatcher(t *testing.T) {
	noopFileFunc := func(t *testing.T, fileName string) {}

	testcases := []struct {
		name              string
		preWatchFileFunc  func(t *testing.T, filePath string)
		postWatchFileFunc func(t *testing.T, filePath string)
		expectedContent   string
	}{
		{
			name:              "Missing file",
			preWatchFileFunc:  noopFileFunc,
			postWatchFileFunc: noopFileFunc,
			expectedContent:   "",
		},
		{
			name: "Empty file",
			preWatchFileFunc: func(t *testing.T, filePath string) {
				_, err := os.Create(filePath)
				assert.NoError(t, err)
			},
			postWatchFileFunc: noopFileFunc,
			expectedContent:   "",
		},
		{
			name: "File exists before watch is started",
			preWatchFileFunc: func(t *testing.T, filePath string) {
				writeFile(t, filePath, "foo")
			},
			postWatchFileFunc: noopFileFunc,
			expectedContent:   "foo",
		},
		{
			name:             "File is created after watch",
			preWatchFileFunc: noopFileFunc,
			postWatchFileFunc: func(t *testing.T, filePath string) {
				writeFile(t, filePath, "bar")
			},
			expectedContent: "bar",
		},
		{
			name: "File is removed after watch",
			preWatchFileFunc: func(t *testing.T, filePath string) {
				writeFile(t, filePath, "bar")
			},
			postWatchFileFunc: func(t *testing.T, filePath string) {
				err := os.Remove(filePath)
				assert.NoError(t, err)
			},
			expectedContent: "",
		},
		{
			name: "Basic test",
			preWatchFileFunc: func(t *testing.T, filePath string) {
				writeFile(t, filePath, "foo")
			},
			postWatchFileFunc: func(t *testing.T, filePath string) {
				appendToFile(t, filePath, "-bar")
				appendToFile(t, filePath, "-end")
			},
			expectedContent: "foo-bar-end",
		},
	}

	for _, tc := range testcases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			dirPath, err := os.MkdirTemp("", "test")
			assert.NoError(t, err)
			defer os.RemoveAll(dirPath)

			filePath := filepath.Join(dirPath, "file")
			tc.preWatchFileFunc(t, filePath)

			recorder := fileContentRecorder{}
			fileWatcher := NewFileWatcher("testing", filePath, recorder.record)
			err = fileWatcher.Watch(ctx)
			assert.NoError(t, err)
			assert.NotEmpty(t, fileWatcher.watcher.WatchList())

			tc.postWatchFileFunc(t, filePath)
			assert.Eventually(t, func() bool {
				return tc.expectedContent == recorder.getContent()
			}, defaultTimeout, defaultPollInterval)
		})
	}
}

func TestFileWatch_RetryOnHandlerError(t *testing.T) {
	var mu sync.Mutex
	errCount := 0
	processedContent := ""
	validContent := "Valid content"
	invalidContent := "Invalid content"
	handler := func(content []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if string(content) == invalidContent {
			errCount += 1
			return fmt.Errorf("content is malformed")
		}
		processedContent = string(content)
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dirPath, err := os.MkdirTemp("", "")
	assert.NoError(t, err)
	defer os.RemoveAll(dirPath)

	filePath := filepath.Join(dirPath, "file")
	writeFile(t, filePath, invalidContent)

	fileWatcher := NewFileWatcher("testing", filePath, handler)
	err = fileWatcher.Watch(ctx)
	assert.NoError(t, err)

	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return errCount > 1 && processedContent == ""
	}, defaultTimeout, defaultPollInterval)

	writeFile(t, filePath, validContent)
	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return processedContent == validContent
	}, defaultTimeout, defaultPollInterval)
}

// TestFileWatch_WatchRegisteredBeforeInitialLoad verifies that the directory
// watch is in place before the initial load runs. The handler creates the file
// during the initial (missing file) load, simulating a file that is created
// right after the initial read. That file must still be picked up via an event.
func TestFileWatch_WatchRegisteredBeforeInitialLoad(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dirPath, err := os.MkdirTemp("", "")
	assert.NoError(t, err)
	defer os.RemoveAll(dirPath)

	filePath := filepath.Join(dirPath, "file")

	var (
		mu                   sync.Mutex
		fileWatcher          *FileWatcher
		calls                int
		watchedOnInitialLoad bool
		processedContent     string
	)
	handler := func(content []byte) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			watchedOnInitialLoad = len(fileWatcher.watcher.WatchList()) > 0
			writeFile(t, filePath, "created after initial load")
		}
		processedContent = string(content)
		return nil
	}

	fileWatcher = NewFileWatcher("testing", filePath, handler)
	err = fileWatcher.Watch(ctx)
	assert.NoError(t, err)

	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return processedContent == "created after initial load"
	}, defaultTimeout, defaultPollInterval)

	mu.Lock()
	defer mu.Unlock()
	assert.True(t, watchedOnInitialLoad, "directory watch must be registered before the initial load")
}

// newTestWatcher starts a FileWatcher on filePath with a short resync interval.
func newTestWatcher(t *testing.T, ctx context.Context, filePath string, handler FileContentHandler) *FileWatcher {
	fileWatcher := NewFileWatcher("testing", filePath, handler)
	fileWatcher.resyncInterval = 100 * time.Millisecond
	assert.NoError(t, fileWatcher.Watch(ctx))
	return fileWatcher
}

// TestFileWatch_ResyncRecoversMissedEvent simulates a dropped fsnotify event
// by removing the directory watch, then verifies the periodic resync still
// picks up the new file content.
func TestFileWatch_ResyncRecoversMissedEvent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dirPath := t.TempDir()
	filePath := filepath.Join(dirPath, "file")
	writeFile(t, filePath, "old")

	recorder := fileContentRecorder{}
	fileWatcher := newTestWatcher(t, ctx, filePath, recorder.record)
	assert.Eventually(t, func() bool { return recorder.getContent() == "old" }, defaultTimeout, 10*time.Millisecond)

	assert.NoError(t, fileWatcher.watcher.Remove(dirPath))
	writeFile(t, filePath, "new")

	assert.Eventually(t, func() bool { return recorder.getContent() == "new" }, defaultTimeout, 10*time.Millisecond)
}

// TestFileWatch_RewatchAfterDirectoryRecreated verifies the directory watch is
// re-established after the directory is removed and recreated.
func TestFileWatch_RewatchAfterDirectoryRecreated(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dirPath := filepath.Join(t.TempDir(), "watched")
	assert.NoError(t, os.Mkdir(dirPath, 0755))
	filePath := filepath.Join(dirPath, "file")
	writeFile(t, filePath, "before")

	recorder := fileContentRecorder{}
	fileWatcher := newTestWatcher(t, ctx, filePath, recorder.record)
	assert.Eventually(t, func() bool { return recorder.getContent() == "before" }, defaultTimeout, 10*time.Millisecond)

	assert.NoError(t, os.RemoveAll(dirPath))
	assert.Eventually(t, func() bool { return recorder.getContent() == "" }, defaultTimeout, 10*time.Millisecond)

	assert.NoError(t, os.Mkdir(dirPath, 0755))
	assert.Eventually(t, func() bool {
		return len(fileWatcher.watcher.WatchList()) > 0
	}, defaultTimeout, 10*time.Millisecond, "directory watch should be re-established")

	writeFile(t, filePath, "after")
	assert.Eventually(t, func() bool { return recorder.getContent() == "after" }, defaultTimeout, 10*time.Millisecond)
}

// TestFileWatch_ResyncSkipsUnchangedContent verifies periodic resyncs do not
// invoke the handler when the file content has not changed.
func TestFileWatch_ResyncSkipsUnchangedContent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	filePath := filepath.Join(t.TempDir(), "file")
	writeFile(t, filePath, "same")

	var (
		mu    sync.Mutex
		calls int
	)
	handler := func(content []byte) error {
		mu.Lock()
		defer mu.Unlock()
		calls++
		return nil
	}
	newTestWatcher(t, ctx, filePath, handler)

	// Wait for several resync intervals.
	time.Sleep(time.Second)

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, 1, calls)
}

func writeFile(t *testing.T, filePath string, content string) {
	err := os.WriteFile(filePath, []byte(content), 0666)
	assert.NoError(t, err)
}

func appendToFile(t *testing.T, filePath string, newContent string) {
	f, err := os.OpenFile(filePath, os.O_RDWR|os.O_APPEND, 0666)
	assert.NoError(t, err)
	_, err = f.WriteString(newContent)
	assert.NoError(t, err)
	err = f.Sync()
	assert.NoError(t, err)
	err = f.Close()
	assert.NoError(t, err)
}
