// Copyright 2026 Matrix Origin
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package fileservice

import (
	"context"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/matrixorigin/matrixone/pkg/defines"
	"github.com/stretchr/testify/require"
)

func TestReadStartupAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		raw := openerStorage{open: func(context.Context, int64, int64) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("x")), nil
		}}
		g := newObjectStorageServer(raw, 2*minRequestRoom)
		g.setName(defines.SharedFileServiceName)
		defer g.close()
		s := new(ReadStartup)
		ctx := WithReadStartup(t.Context(), s)
		s.Add()
		s.Add()
		var last *requestRoom
		for range minRequestRoom {
			r, err := g.acquire(ctx)
			require.NoError(t, err)
			defer r.end()
			last = r
		}
		read := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() {
				_, err := g.Do(ctx, rangeRead{key: "object", end: 1})
				done <- err
			}()
			synctest.Wait()
			return done
		}
		bg := read(withBackgroundRequests(ctx))
		require.Empty(t, bg)
		require.Equal(t, minRequestRoom, heldRoom(g))
		require.NoError(t, <-read(t.Context()), "another query must still run")
		canceled, cancel := context.WithCancel(ctx)
		defer cancel()
		blocked := read(canceled)
		require.Empty(t, blocked)
		cancel()
		require.ErrorIs(t, <-blocked, context.Canceled)

		// Pausing a request returns both permits; resuming takes both.
		last.end()
		require.NoError(t, <-bg)
		require.NoError(t, last.resume(ctx))
		fg := read(ctx)
		s.Done()
		synctest.Wait()
		require.Empty(t, fg, "one registration is still outstanding")
		s.Done()
		synctest.Wait()
		require.Len(t, fg, 1, "release must not depend on a completed read")
		require.NoError(t, <-fg)
	})
}

func TestReadStartupDeadlineAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := newObjectStorageServer(nil, 2*minRequestRoom)
		g.setName(defines.SharedFileServiceName)
		defer g.close()
		s := new(ReadStartup)
		ctx := WithReadStartup(t.Context(), s)
		s.Add()
		// Virtual time only: a new wave must not renew the initial deadline.
		<-time.After(4 * time.Second)
		s.Done()
		s.Add()
		defer s.Done()
		for range minRequestRoom {
			r, err := g.acquire(ctx)
			require.NoError(t, err)
			defer r.end()
		}
		wait := func(server *objectStorageServer) <-chan error {
			done := make(chan error, 1)
			go func() {
				r, err := server.acquire(ctx)
				r.end()
				done <- err
			}()
			synctest.Wait()
			require.Empty(t, done)
			return done
		}
		done := wait(g)
		other := newObjectStorageServer(nil, 2*minRequestRoom)
		other.setName(defines.SharedFileServiceName)
		closed := wait(other)
		other.close()
		require.ErrorIs(t, <-closed, errServerClosed)
		start := time.Now()
		require.NoError(t, <-done)
		require.Equal(t, time.Second, time.Since(start))
	})
}

func TestReadStartupDetachedPrefetch(t *testing.T) {
	// Initialize the process-wide page advice worker outside the bubble.
	stagedFile(t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		fs, storage, data := newPrefetchRangeFS(t, 0, 4096)
		fs.server.setName(defines.SharedFileServiceName)
		s := new(ReadStartup)
		ctx, cancel := context.WithCancel(WithReadStartup(t.Context(), s))
		defer cancel()
		s.Add()
		for range minRequestRoom {
			r, err := fs.server.acquire(ctx)
			require.NoError(t, err)
			defer r.end()
		}
		before := storage.reads.Load()
		req := ObjectPrefetch{FilePath: "object", Size: int64(len(data)), Ranges: []PrefetchRange{{Offset: 0, Size: 4}}}
		require.NoError(t, fs.PrefetchObject(ctx, req))
		cancel()
		synctest.Wait()
		require.True(t, fs.diskCache.fillsUnderWay("object"))
		require.Equal(t, before, storage.reads.Load())
		s.Done()
		synctest.Wait()
		require.Equal(t, before+1, storage.reads.Load())
		require.True(t, fs.haveObject(req))
	})
}
