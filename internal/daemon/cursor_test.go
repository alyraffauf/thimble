package daemon

import (
	"context"
	"testing"

	"github.com/alyraffauf/thimble/internal/store"
)

func TestCursorWatermarkHoldsOnAbortedBatch(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()

	d := &Daemon{
		store:           st,
		cursorStreamKey: "jetstream-v2-seq:test",
	}

	// Batch 1 completes cleanly -> cursor advances to 100.
	b1 := d.beginBatch(100, 1000)
	j1 := d.attachBatchJob()
	d.endBatchDispatch(b1)
	if _, err := st.GetCursor(ctx, d.cursorStreamKey); err == nil {
		t.Fatal("cursor advanced before batch 1 job completed")
	}
	d.finishBatchUnit(j1, false)
	got, err := st.GetCursor(ctx, d.cursorStreamKey)
	if err != nil || got.Seq != 100 {
		t.Fatalf("after batch 1: cursor = (%+v, %v), want 100", got, err)
	}

	// Batch 2 aborts on shutdown cancellation, while batch 3 finishes -> cursor MUST stay at 100.
	b2 := d.beginBatch(200, 2000)
	j2 := d.attachBatchJob()
	d.endBatchDispatch(b2)

	b3 := d.beginBatch(300, 3000)
	d.endBatchDispatch(b3)

	d.finishBatchUnit(j2, true)
	got, err = st.GetCursor(ctx, d.cursorStreamKey)
	if err != nil || got.Seq != 100 {
		t.Fatalf("after aborted batch 2: cursor = (%+v, %v), want 100", got, err)
	}
}
