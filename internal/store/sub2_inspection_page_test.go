package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func TestInspectionInventorySequenceGuardsPage(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t)
	at := time.Now().UTC()
	snap := InspectionInventory{Destination: "page", Instance: "first", ObservedAt: at,
		RemoteIDs: []int64{10}, ErrorIDs: []int64{10}, FailureCode: "pagination_in_progress"}
	if seq, err := s.InspectionInventorySequence(ctx, "page"); err != nil || seq != 0 {
		t.Fatalf("missing sequence=%d err=%v", seq, err)
	}
	if seq, err := s.RecordInspectionPage(ctx, snap, []int64{10}, 0); err != nil || seq != 1 {
		t.Fatalf("first page sequence=%d err=%v", seq, err)
	}
	first, err := s.LastInspectionInventory(ctx, "page")
	if err != nil || first.CompleteSeq != 0 || first.Complete || len(first.Findings) != 1 {
		t.Fatalf("first publication: %+v %v", first, err)
	}
	assertUnchanged := func(before InspectionInventory) {
		t.Helper()
		after, err := s.LastInspectionInventory(ctx, "page")
		if err != nil || !reflect.DeepEqual(before, after) {
			t.Fatalf("rejected page mutated inventory:\nbefore=%+v\nafter=%+v\nerr=%v", before, after, err)
		}
	}
	snap.ObservedAt = at.Add(time.Second)
	snap.RemoteIDs, snap.ErrorIDs = []int64{10, 20}, []int64{10, 20}
	snap.Complete, snap.FailureCode = true, ""
	for _, expected := range []int64{0, 2} {
		if seq, err := s.RecordInspectionPage(ctx, snap, []int64{20}, expected); !errors.Is(err, ErrInspectionStale) || seq != 0 {
			t.Fatalf("conflict sequence=%d expected=%d err=%v", seq, expected, err)
		}
		assertUnchanged(first)
	}
	for _, pageIDs := range [][]int64{{20, 20}, {30}, {-1}} {
		if _, err := s.RecordInspectionPage(ctx, snap, pageIDs, 1); err == nil {
			t.Fatalf("accepted invalid page IDs %v", pageIDs)
		}
		assertUnchanged(first)
	}
	snap.Findings = []InspectionFinding{{RemoteID: 10, State: "unverified", Reason: "detail_unavailable"}}
	if _, err := s.RecordInspectionPage(ctx, snap, []int64{20}, 1); err == nil {
		t.Fatal("accepted finding from a previous page")
	}
	assertUnchanged(first)
	snap.Findings = nil
	if _, err := s.db.Exec(`CREATE TRIGGER reject_page_finding BEFORE INSERT ON sub2_inspection_findings
		WHEN NEW.remote_id=20 BEGIN SELECT RAISE(ABORT,'page failure'); END`); err != nil {
		t.Fatal(err)
	}
	if seq, err := s.RecordInspectionPage(ctx, snap, []int64{20}, 1); err == nil || seq != 0 {
		t.Fatalf("rolled-back sequence leaked: %d %v", seq, err)
	}
	assertUnchanged(first)
	if _, err := s.db.Exec("DROP TRIGGER reject_page_finding"); err != nil {
		t.Fatal(err)
	}
	if seq, err := s.RecordInspectionPage(ctx, snap, []int64{20}, 1); err != nil || seq != 2 {
		t.Fatalf("retry sequence=%d err=%v", seq, err)
	}
	complete, err := s.LastInspectionInventory(ctx, "page")
	if err != nil || !complete.Complete || complete.CompleteSeq != 2 || len(complete.Findings) != 2 ||
		!complete.Findings[0].LastSeen.Equal(first.Findings[0].LastSeen) || complete.Findings[0].ID != first.Findings[0].ID {
		t.Fatalf("completion refreshed earlier page: %+v %v", complete, err)
	}
	snap.ObservedAt = at.Add(2 * time.Second)
	snap.RemoteIDs, snap.ErrorIDs = []int64{}, []int64{}
	if _, err := s.RecordInspectionPage(ctx, snap, nil, 1); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("new timestamp bypassed old sequence: %v", err)
	}
	assertUnchanged(complete)
	snap.Destination = "missing"
	if _, err := s.RecordInspectionPage(ctx, snap, nil, 2); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("nonzero expected sequence inserted missing row: %v", err)
	}
	if seq, err := s.InspectionInventorySequence(ctx, "missing"); err != nil || seq != 0 {
		t.Fatalf("rejected missing row exists: %d %v", seq, err)
	}
	// A recheck's initial placeholder must also defeat an observer that read zero.
	if _, err := s.db.Exec(`INSERT INTO sub2_inspection_inventory(destination,instance,attempted_at,complete,failure_code,remote_ids,error_ids)
		VALUES('missing','',?,0,'recheck_observed_error','[]','[]')`, at.UnixNano()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordInspectionPage(ctx, snap, nil, 0); !errors.Is(err, ErrInspectionStale) {
		t.Fatalf("first page overwrote recheck placeholder: %v", err)
	}
}
