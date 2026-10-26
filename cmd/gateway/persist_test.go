package main

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"testing"

	"llm-api-gateway/internal/auth"
	"llm-api-gateway/internal/pool"
	"llm-api-gateway/internal/probe"
	"llm-api-gateway/internal/state"
)

// failingPoolStore fails every write, which is what an unwritable state directory
// or a full disk looks like to the persist job.
type failingPoolStore struct{ err error }

func (f failingPoolStore) LoadPool() (pool.StateData, error)  { return pool.StateData{}, f.err }
func (f failingPoolStore) SavePool(pool.StateData) error      { return f.err }
func (f failingPoolStore) SavePoolStats(pool.StateData) error { return f.err }

// okPoolStore accepts writes and forgets them. It exists so a test can tell "the
// skip logic decided not to write" apart from "the write succeeded".
type okPoolStore struct{ saved int }

func (o *okPoolStore) LoadPool() (pool.StateData, error)  { return pool.StateData{}, nil }
func (o *okPoolStore) SavePool(pool.StateData) error      { o.saved++; return nil }
func (o *okPoolStore) SavePoolStats(pool.StateData) error { o.saved++; return nil }

type failingBudgetStore struct{ err error }

func (f failingBudgetStore) LoadBudget() (probe.BudgetData, error) { return probe.BudgetData{}, f.err }
func (f failingBudgetStore) SaveBudget(probe.BudgetData) error     { return f.err }

func quietLogger() logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

var errDiskFull = errors.New("no space left on device")

func poolWithOneEntry() *pool.Pool {
	p := pool.New()
	p.Upsert(pool.Entry{
		ID: "src::m1", Source: pool.Source{ID: "src"}, ModelID: "m1",
		IsFree: true, Created: 1, State: pool.StateAvailable,
	})
	return p
}

// TestPersistStateReturnsWriteErrors is the gap that made the run history hollow.
//
// persistState used to log a failed write and return normally, so the scheduled job
// reported success and nothing reached the history — while the one job whose entire
// purpose is writing state was the one an operator most needs to hear from after a
// weekend away (FR-7.6).
func TestPersistStateReturnsWriteErrors(t *testing.T) {
	p := poolWithOneEntry()
	budget := probe.NewBudget()

	t.Run("pool write fails", func(t *testing.T) {
		st := stateStore{Pool: failingPoolStore{err: errDiskFull}, Budget: failingBudgetStore{}}
		rev, err := persistState(st, p, budget, &persistedRevs{}, quietLogger(), true)
		if err == nil {
			t.Fatal("persistState returned nil after a failed pool write")
		}
		if !errors.Is(err, errDiskFull) {
			t.Errorf("err = %v, want it to wrap the cause", err)
		}
		if rev != p.Revision() {
			t.Errorf("rev = %d, want the current revision reported even on failure", rev)
		}
	})

	t.Run("budget write fails", func(t *testing.T) {
		st := stateStore{Pool: &okPoolStore{}, Budget: failingBudgetStore{err: errDiskFull}}
		if _, err := persistState(st, p, budget, &persistedRevs{}, quietLogger(), true); !errors.Is(err, errDiskFull) {
			t.Fatalf("err = %v, want the budget failure reported", err)
		}
	})

	t.Run("a retry after the failure still writes", func(t *testing.T) {
		// The revision must not advance on failure, or the next tick would treat an
		// unwritten state as saved and never retry it.
		var last persistedRevs
		broken := stateStore{Pool: failingPoolStore{err: errDiskFull}, Budget: failingBudgetStore{}}
		persistState(broken, p, budget, &last, quietLogger(), false)
		if last.all != 0 {
			t.Errorf("last.all = %d after a failure, want 0 so the next tick retries", last.all)
		}

		ok := &okPoolStore{}
		rev, err := persistState(stateStore{Pool: ok, Budget: failingBudgetStore{}}, p, budget, &last, quietLogger(), false)
		if err != nil {
			t.Fatalf("retry: %v", err)
		}
		if ok.saved == 0 {
			t.Error("the retry wrote nothing; an unchanged revision was mistaken for saved state")
		}
		if last.all != rev {
			t.Errorf("last.all = %d, want the revision recorded after a successful write", last.all)
		}
	})

	t.Run("no error when everything works", func(t *testing.T) {
		st := stateStore{Pool: &okPoolStore{}, Budget: failingBudgetStore{}}
		if _, err := persistState(st, p, budget, &persistedRevs{}, quietLogger(), true); err != nil {
			t.Errorf("err = %v, want nil", err)
		}
	})
}

// TestPersistStateSkipsUnchangedWithoutWriting keeps the quiet path cheap *and*
// honest: an unchanged pool must not touch the stores, so a failing store proves no
// write was attempted.
func TestPersistStateSkipsUnchangedWithoutWriting(t *testing.T) {
	p := poolWithOneEntry()
	budget := probe.NewBudget()
	var last persistedRevs

	ok := &okPoolStore{}
	if _, err := persistState(stateStore{Pool: ok, Budget: failingBudgetStore{}},
		p, budget, &last, quietLogger(), true); err != nil {
		t.Fatalf("first write: %v", err)
	}
	writesAfterFirst := ok.saved

	_, err := persistState(stateStore{
		Pool:   failingPoolStore{err: errDiskFull},
		Budget: failingBudgetStore{err: errDiskFull},
	}, p, budget, &last, quietLogger(), false)
	if err != nil {
		t.Errorf("err = %v on an unchanged pool, want nil (no write should be attempted)", err)
	}
	if ok.saved != writesAfterFirst {
		t.Errorf("writes = %d, want %d: an unchanged pool was written again", ok.saved, writesAfterFirst)
	}
}

// TestPersistKeysReturnsErrors is the same reasoning for the key file: a key
// revoked here but not persisted still authenticates after a restart, and that has
// to reach the run history rather than only the log.
func TestPersistKeysReturnsErrors(t *testing.T) {
	dir := t.TempDir()
	good := auth.NewStore(dir + "/keys.json")
	if err := good.Save(); err != nil {
		t.Fatalf("save to a good path: %v", err)
	}

	// A regular file where a directory should be: every write now fails with ENOTDIR.
	blocker := dir + "/not-a-dir"
	if err := writeRegularFile(blocker); err != nil {
		t.Fatalf("create blocker: %v", err)
	}
	broken := auth.NewStore(blocker + "/keys.json")
	// The key exists in memory; only the write cannot land. That is exactly the
	// dangerous case — a key revoked here would still authenticate after a
	// restart, because the file never learned about it.
	if _, _, err := broken.Create(auth.CreateOptions{Label: "unwritable", RPM: 5}); err != nil {
		t.Fatalf("create in an unwritable store: %v", err)
	}
	if err := broken.Save(); err == nil {
		t.Error("Save under a file-as-directory returned nil; a failure must be reported")
	}
	if err := persistKeys(broken); err == nil {
		t.Error("persistKeys returned nil for a store that cannot be written")
	}
}

// TestPersistKeysWithNoKeysDoesNothing keeps the "unchanged means no work" rule for
// the key file too: an empty store is not an error and must not be written.
func TestPersistKeysWithNoKeysDoesNothing(t *testing.T) {
	if err := persistKeys(auth.NewStore(t.TempDir() + "/keys.json")); err != nil {
		t.Errorf("err = %v, want nil for an empty store", err)
	}
}

func writeRegularFile(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	return f.Close()
}

// The pool and budget stores above satisfy these interfaces; asserting it here keeps
// a signature change from quietly breaking the test doubles.
var (
	_ state.PoolStore   = failingPoolStore{}
	_ state.PoolStore   = (*okPoolStore)(nil)
	_ state.BudgetStore = failingBudgetStore{}
)
