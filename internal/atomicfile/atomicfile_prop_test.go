//go:build !windows

package atomicfile

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pgregory.net/rapid"
)

type modelFile struct {
	data []byte
	perm os.FileMode
}

// atomicFileSM exercises Write, CreateExclusive, Read, Remove, dangling symlinks,
// and MkdirAllSync against an independent in-memory filesystem model, verifying
// exact contents, exact permissions, and zero leftover temporary files after
// every operation.
type atomicFileSM struct {
	root             string
	keys             []string
	files            map[string]modelFile
	danglingSymlinks map[string]bool
	dirs             map[string]bool
}

func newAtomicFileSM(root string) *atomicFileSM {
	return &atomicFileSM{
		root:             root,
		keys:             []string{"alpha", "beta", "gamma", "delta"},
		files:            make(map[string]modelFile),
		danglingSymlinks: make(map[string]bool),
		dirs:             make(map[string]bool),
	}
}

func genPerm() *rapid.Generator[os.FileMode] {
	return rapid.SampledFrom([]os.FileMode{0o600, 0o640, 0o644, 0o660})
}

func genPayload() *rapid.Generator[[]byte] {
	return rapid.SliceOfN(rapid.Byte(), 0, 512)
}

func (sm *atomicFileSM) Write(t *rapid.T) {
	key := rapid.SampledFrom(sm.keys).Draw(t, "key")
	// Skip writing directly over a directory (rename over dir fails on Unix).
	if sm.dirs[key] {
		t.Skip("target is a directory")
	}
	data := genPayload().Draw(t, "data")
	perm := genPerm().Draw(t, "perm")

	path := filepath.Join(sm.root, key)
	if err := Write(path, data, perm); err != nil {
		t.Fatalf("Write(%q, len=%d, %#o) failed: %v", key, len(data), perm, err)
	}
	delete(sm.danglingSymlinks, key)
	sm.files[key] = modelFile{
		data: append([]byte(nil), data...),
		perm: perm,
	}
}

func (sm *atomicFileSM) CreateExclusive(t *rapid.T) {
	key := rapid.SampledFrom(sm.keys).Draw(t, "key")
	data := genPayload().Draw(t, "data")
	perm := genPerm().Draw(t, "perm")

	path := filepath.Join(sm.root, key)
	err := CreateExclusive(path, data, perm)
	_, existsFile := sm.files[key]
	existsAny := existsFile || sm.danglingSymlinks[key] || sm.dirs[key]

	if existsAny {
		if !errors.Is(err, os.ErrExist) {
			t.Fatalf("CreateExclusive(%q) on existing entry err = %v, want os.ErrExist", key, err)
		}
		return
	}
	if err != nil {
		t.Fatalf("CreateExclusive(%q) on fresh path failed: %v", key, err)
	}
	sm.files[key] = modelFile{
		data: append([]byte(nil), data...),
		perm: perm,
	}
}

func (sm *atomicFileSM) Read(t *rapid.T) {
	key := rapid.SampledFrom(sm.keys).Draw(t, "key")
	path := filepath.Join(sm.root, key)

	got, err := os.ReadFile(path)
	want, ok := sm.files[key]
	if ok {
		if err != nil {
			t.Fatalf("ReadFile(%q) failed: %v", key, err)
		}
		if !bytes.Equal(got, want.data) {
			t.Fatalf("ReadFile(%q) content mismatch: got %d bytes, want %d bytes", key, len(got), len(want.data))
		}
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("Lstat(%q): %v", key, err)
		}
		if info.Mode().Perm() != want.perm {
			t.Fatalf("mode(%q) = %#o, want %#o", key, info.Mode().Perm(), want.perm)
		}
		return
	}
	if err == nil {
		t.Fatalf("ReadFile(%q) succeeded on non-file entry", key)
	}
}

func (sm *atomicFileSM) Remove(t *rapid.T) {
	key := rapid.SampledFrom(sm.keys).Draw(t, "key")
	if sm.dirs[key] {
		t.Skip("keep dirs simple; remove non-dir entries")
	}
	path := filepath.Join(sm.root, key)
	_, hasFile := sm.files[key]
	hasLink := sm.danglingSymlinks[key]

	err := os.Remove(path)
	if hasFile || hasLink {
		if err != nil {
			t.Fatalf("Remove(%q) failed: %v", key, err)
		}
		delete(sm.files, key)
		delete(sm.danglingSymlinks, key)
		return
	}
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Remove(%q) on missing path err = %v, want os.ErrNotExist", key, err)
	}
}

func (sm *atomicFileSM) CreateDanglingSymlink(t *rapid.T) {
	key := rapid.SampledFrom(sm.keys).Draw(t, "key")
	if _, ok := sm.files[key]; ok || sm.danglingSymlinks[key] || sm.dirs[key] {
		t.Skip("entry already exists")
	}
	path := filepath.Join(sm.root, key)
	if err := os.Symlink(filepath.Join(sm.root, "nonexistent-target"), path); err != nil {
		t.Fatalf("Symlink(%q): %v", key, err)
	}
	sm.danglingSymlinks[key] = true
}

func (sm *atomicFileSM) MkdirAllSync(t *rapid.T) {
	key := rapid.SampledFrom(sm.keys).Draw(t, "key")
	nested := rapid.Bool().Draw(t, "nested")
	target := filepath.Join(sm.root, key)
	if nested {
		target = filepath.Join(target, "sub1", "sub2")
	}

	err := MkdirAllSync(target, 0o750)
	_, isFile := sm.files[key]
	isLink := sm.danglingSymlinks[key]

	if isFile || isLink {
		if err == nil {
			t.Fatalf("MkdirAllSync(%q) unexpectedly succeeded over file/dangling-symlink (isFile=%v isLink=%v)", target, isFile, isLink)
		}
		return
	}
	if err != nil {
		t.Fatalf("MkdirAllSync(%q) failed: %v", target, err)
	}
	info, statErr := os.Stat(target)
	if statErr != nil || !info.IsDir() {
		t.Fatalf("MkdirAllSync(%q) did not produce a directory: info=%v err=%v", target, info, statErr)
	}
	sm.dirs[key] = true
}

func (sm *atomicFileSM) Check(t *rapid.T) {
	entries, err := os.ReadDir(sm.root)
	if err != nil {
		t.Fatalf("ReadDir(%q): %v", sm.root, err)
	}

	// Zero leftover temp files: every directory entry must belong strictly to the model.
	expectedCount := len(sm.files) + len(sm.danglingSymlinks) + len(sm.dirs)
	if len(entries) != expectedCount {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("directory entry count = %d (%v), want %d (possible leftover temp file)", len(entries), names, expectedCount)
	}

	for _, e := range entries {
		name := e.Name()
		if want, ok := sm.files[name]; ok {
			path := filepath.Join(sm.root, name)
			info, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("Lstat(%q): %v", name, err)
			}
			if !info.Mode().IsRegular() {
				t.Fatalf("%q is not a regular file: %v", name, info.Mode())
			}
			if info.Mode().Perm() != want.perm {
				t.Fatalf("perm(%q) = %#o, want %#o", name, info.Mode().Perm(), want.perm)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("ReadFile(%q): %v", name, err)
			}
			if !bytes.Equal(got, want.data) {
				t.Fatalf("bytes(%q) mismatch: len got=%d want=%d", name, len(got), len(want.data))
			}
			continue
		}
		if sm.danglingSymlinks[name] {
			info, err := os.Lstat(filepath.Join(sm.root, name))
			if err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%q expected dangling symlink, got info=%v err=%v", name, info, err)
			}
			continue
		}
		if sm.dirs[name] {
			if !e.IsDir() {
				t.Fatalf("%q expected directory", name)
			}
			continue
		}
		t.Fatalf("unexpected leftover file in directory: %q", name)
	}
}

func TestPropAtomicFile_StateMachine(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		root, err := os.MkdirTemp(baseDir, "sm-*")
		if err != nil {
			rt.Fatalf("MkdirTemp: %v", err)
		}
		defer func() { _ = os.RemoveAll(root) }()
		sm := newAtomicFileSM(root)
		rt.Repeat(rapid.StateMachineActions(sm))
	})
}

// --- Concurrent Linearizability & Exclusivity Properties ---

// makeTaggedPayload builds a self-verifying payload encoding (version, length)
// repeated across the entire body so any torn/partial write is detected immediately.
func makeTaggedPayload(version uint32, size int) []byte {
	if size < 8 {
		size = 8
	}
	buf := make([]byte, size)
	binary.LittleEndian.PutUint32(buf[0:4], version)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(size))
	fill := byte(version*31 + 7)
	for i := 8; i < size; i++ {
		buf[i] = fill ^ byte(i)
	}
	return buf
}

func verifyTaggedPayload(data []byte, valid map[uint32]int) error {
	if len(data) < 8 {
		return fmt.Errorf("short/partial payload: len=%d", len(data))
	}
	ver := binary.LittleEndian.Uint32(data[0:4])
	wantSize := int(binary.LittleEndian.Uint32(data[4:8]))
	expectedSize, ok := valid[ver]
	if !ok {
		return fmt.Errorf("unknown version %d in payload", ver)
	}
	if len(data) != wantSize || len(data) != expectedSize {
		return fmt.Errorf("torn length for version %d: got %d, header %d, expected %d", ver, len(data), wantSize, expectedSize)
	}
	fill := byte(ver*31 + 7)
	for i := 8; i < len(data); i++ {
		if data[i] != fill^byte(i) {
			return fmt.Errorf("corrupted/torn byte at offset %d for version %d", i, ver)
		}
	}
	return nil
}

func TestPropAtomicFile_ConcurrentWriterReaderLinearizability(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		numWriters := rapid.IntRange(2, 4).Draw(rt, "num_writers")
		numReaders := rapid.IntRange(2, 4).Draw(rt, "num_readers")
		writesPerWriter := rapid.IntRange(2, 4).Draw(rt, "writes_per_writer")

		dir, err := os.MkdirTemp(baseDir, "lin-*")
		if err != nil {
			rt.Fatalf("MkdirTemp: %v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		target := filepath.Join(dir, "state.bin")

		// Pre-generate all valid payloads and seed version 0.
		validSizes := make(map[uint32]int)
		initPayload := makeTaggedPayload(0, 64)
		validSizes[0] = len(initPayload)
		if err := Write(target, initPayload, 0o600); err != nil {
			rt.Fatalf("seed Write: %v", err)
		}

		writerPayloads := make([][][]byte, numWriters)
		var nextVer uint32 = 1
		for w := 0; w < numWriters; w++ {
			writerPayloads[w] = make([][]byte, writesPerWriter)
			for i := 0; i < writesPerWriter; i++ {
				sz := rapid.IntRange(16, 4096).Draw(rt, fmt.Sprintf("sz_%d_%d", w, i))
				v := nextVer
				nextVer++
				validSizes[v] = sz
				writerPayloads[w][i] = makeTaggedPayload(v, sz)
			}
		}

		var stopReaders atomic.Bool
		var observations atomic.Int64 // reads of a writer's payload during the write phase
		observed := make(chan struct{})
		var observedOnce sync.Once
		errCh := make(chan error, numWriters+numReaders)

		// Writers start only once every reader is reading.
		var readersReady, readerWG sync.WaitGroup
		for r := 0; r < numReaders; r++ {
			readersReady.Add(1)
			readerWG.Add(1)
			go func() {
				defer readerWG.Done()
				for first := true; first || !stopReaders.Load(); first = false {
					data, err := os.ReadFile(target)
					if first {
						readersReady.Done()
					}
					if err != nil {
						errCh <- fmt.Errorf("concurrent ReadFile failed (target vanished?): %w", err)
						return
					}
					if err := verifyTaggedPayload(data, validSizes); err != nil {
						errCh <- err
						return
					}
					if binary.LittleEndian.Uint32(data[0:4]) != 0 && !stopReaders.Load() {
						observations.Add(1)
						observedOnce.Do(func() { close(observed) })
					}
				}
			}()
		}
		readersReady.Wait()

		var writerWG sync.WaitGroup
		for w := 0; w < numWriters; w++ {
			writerWG.Add(1)
			go func(w int) {
				defer writerWG.Done()
				for i, payload := range writerPayloads[w] {
					if err := Write(target, payload, 0o640); err != nil {
						errCh <- fmt.Errorf("concurrent Write failed: %w", err)
						return
					}
					// Hold writer 0's remaining writes until a reader has
					// seen some write, so reads genuinely overlap writes.
					if w == 0 && i == 0 {
						select {
						case <-observed:
						case <-time.After(10 * time.Second):
							errCh <- errors.New("no reader observed a write")
							return
						}
					}
				}
			}(w)
		}

		writerWG.Wait()
		stopReaders.Store(true)
		readerWG.Wait()
		close(errCh)

		for err := range errCh {
			rt.Fatalf("linearizability violation: %v", err)
		}

		// Final state must be intact and directory must have zero leftover temp files.
		finalData, err := os.ReadFile(target)
		if err != nil {
			rt.Fatalf("final ReadFile: %v", err)
		}
		if err := verifyTaggedPayload(finalData, validSizes); err != nil {
			rt.Fatalf("final payload invalid: %v", err)
		}
		// The last rename overall is some writer's final write, never the seed.
		finalIsLastWrite := false
		for _, payloads := range writerPayloads {
			finalIsLastWrite = finalIsLastWrite || bytes.Equal(finalData, payloads[len(payloads)-1])
		}
		if !finalIsLastWrite {
			rt.Fatalf("final version %d is not any writer's last payload", binary.LittleEndian.Uint32(finalData[0:4]))
		}
		if observations.Load() == 0 {
			rt.Fatalf("readers never observed a write during the write phase")
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			rt.Fatalf("ReadDir: %v", err)
		}
		if len(entries) != 1 || entries[0].Name() != "state.bin" {
			rt.Fatalf("leftover files in dir after concurrent writes: %v", entries)
		}
	})
}

func TestPropAtomicFile_ConcurrentCreateExclusiveSingleWinner(t *testing.T) {
	t.Parallel()
	baseDir := t.TempDir()
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(2, 6).Draw(rt, "competitors")
		perm := genPerm().Draw(rt, "perm")
		dir, err := os.MkdirTemp(baseDir, "excl-*")
		if err != nil {
			rt.Fatalf("MkdirTemp: %v", err)
		}
		defer func() { _ = os.RemoveAll(dir) }()
		target := filepath.Join(dir, "exclusive.dat")

		payloads := make([][]byte, n)
		for i := 0; i < n; i++ {
			payloads[i] = []byte(fmt.Sprintf("winner-%d-%s", i, rapid.StringN(4, 32, -1).Draw(rt, fmt.Sprintf("p_%d", i))))
		}

		start := make(chan struct{})
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				errs[i] = CreateExclusive(target, payloads[i], perm)
			}(i)
		}
		close(start)
		wg.Wait()

		winners := 0
		winnerIdx := -1
		for i, err := range errs {
			if err == nil {
				winners++
				winnerIdx = i
			} else if !errors.Is(err, os.ErrExist) {
				rt.Fatalf("competitor %d got unexpected error %v (want nil or os.ErrExist)", i, err)
			}
		}
		if winners != 1 {
			rt.Fatalf("CreateExclusive had %d winners out of %d, want exactly 1", winners, n)
		}

		got, err := os.ReadFile(target)
		if err != nil {
			rt.Fatalf("ReadFile winner: %v", err)
		}
		if !bytes.Equal(got, payloads[winnerIdx]) {
			rt.Fatalf("file content %q != winner %d payload %q", got, winnerIdx, payloads[winnerIdx])
		}
		info, err := os.Lstat(target)
		if err != nil || info.Mode().Perm() != perm {
			rt.Fatalf("winner mode = %#o (err=%v), want %#o", info.Mode().Perm(), err, perm)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 || entries[0].Name() != "exclusive.dat" {
			rt.Fatalf("leftover temp files after CreateExclusive race: %v (err=%v)", entries, err)
		}
	})
}

func TestPropSyncDirError_UnwrapAndPredicate(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		dir := rapid.StringN(1, 32, -1).Draw(t, "dir")
		inner := errors.New(rapid.StringN(1, 32, -1).Draw(t, "msg"))
		sErr := &SyncDirError{Dir: dir, Err: inner}
		wrapped := fmt.Errorf("outer: %w", sErr)

		if !IsSyncDirError(sErr) || !IsSyncDirError(wrapped) {
			t.Fatalf("IsSyncDirError failed on SyncDirError / wrapped error")
		}
		if !errors.Is(wrapped, inner) {
			t.Fatalf("errors.Is failed to unwrap inner error")
		}
		if IsSyncDirError(inner) || IsSyncDirError(nil) {
			t.Fatalf("IsSyncDirError returned true for unrelated/nil error")
		}
	})
}

// A failed parent sync must be retried on the next call even though the
// directory itself now exists, for every ancestor on the path.
func TestMkdirAllSync_RetrySyncsParentsOfExistingDirs(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "a", "b")
	errSync := errors.New("injected sync failure")

	defer func(orig func(string) error) { syncDir = orig }(syncDir)
	syncDir = func(string) error { return errSync }
	if err := MkdirAllSync(target, 0o750); !errors.Is(err, errSync) || !IsSyncDirError(err) {
		t.Fatalf("MkdirAllSync with failing sync err = %v, want SyncDirError wrapping %v", err, errSync)
	}
	if info, err := os.Stat(target); err != nil || !info.IsDir() {
		t.Fatalf("directory not created before sync failure: %v, %v", info, err)
	}

	synced := map[string]bool{}
	syncDir = func(dir string) error {
		synced[dir] = true
		return SyncDir(dir)
	}
	if err := MkdirAllSync(target, 0o750); err != nil {
		t.Fatalf("retry MkdirAllSync failed: %v", err)
	}
	for _, dir := range []string{filepath.Join(root, "a"), root, filepath.Dir(root)} {
		if !synced[dir] {
			t.Fatalf("retry did not sync %q (synced %v)", dir, synced)
		}
	}
}

func TestRegressionMkdirAllSync_RejectsDanglingSymlink(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "does-not-exist"), link); err != nil {
		t.Fatal(err)
	}
	if err := MkdirAllSync(link, 0o750); !errors.Is(err, os.ErrExist) {
		t.Fatalf("MkdirAllSync on dangling symlink err = %v, want os.ErrExist", err)
	}
}
