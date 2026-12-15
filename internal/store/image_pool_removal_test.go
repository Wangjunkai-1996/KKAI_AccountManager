package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestImageLoginPoolRemovalHistory(t *testing.T) {
	s, ctx, _ := directImageStore(t)
	req := directImageRequest(1)
	original := admitDirectImage(t, s, ctx, req)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE image_tasks SET state='canceled',claim_generation=1 WHERE operation_id=?`, original.OperationID)
	link := imageLoginRemoval{OperationID: "d53127fa-e905-424e-859e-49c4463153aa", Revision: original.ManagedRevision + 1}
	err := s.db.QueryRowContext(ctx, `INSERT INTO image_tasks(binding_id,operation_id,desired_state,reason,
 managed_revision,automatic,state,phase,enrollment_source,created_at,updated_at)
 SELECT binding_id,?,'removed','operator_remove',?,1,'queued','apply',enrollment_source,created_at,updated_at
 FROM image_tasks WHERE operation_id=? RETURNING id`, link.OperationID, link.Revision, original.OperationID).Scan(&link.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE image_bindings SET managed_revision=?,desired_state='removed',state='removing' WHERE auth_account_id=?`,
		link.Revision, original.AccountID)
	started := time.Now().UTC().Add(-2 * time.Second)
	failed, observed := started.Add(time.Second), started.Add(2*time.Second)
	evidence := imageLoginEvidence{Outcome: "failed", ClaimGeneration: 1, BrowserStartedAt: &started, FailureAt: &failed,
		Reason: strptr("email_verification_required"), ObservedAt: &failed, PoolRemoval: &link}
	if err = s.db.QueryRowContext(ctx, `SELECT source_auth_version,input_credential_revision FROM image_tasks WHERE operation_id=?`,
		original.OperationID).Scan(&evidence.SourceVersion, &evidence.InputRevision); err != nil {
		t.Fatal(err)
	}
	encode := func(value any) string {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	raw := encode(evidence)
	if strings.Contains(raw, "retired_at") {
		t.Fatal("nonpermanent link includes a retirement date")
	}
	exec(`UPDATE image_tasks SET login_progress_json=? WHERE operation_id=?`, raw, original.OperationID)
	check := func(want string) {
		t.Helper()
		q, err := s.QueryImageLoginRequests(ctx, []string{req.RequestKey}, ImageLoginQueryOptions{TimelineRequestKey: req.RequestKey})
		if err != nil {
			t.Fatal(err)
		}
		got := q.Items[0].Receipt
		if got == nil || got.LoginProgress == nil || got.Timeline == nil || got.Stopped() || got.RetryAllowed || got.Relation != "superseded" ||
			got.OperationID != original.OperationID || got.Timeline.Steps["login"].State != "failed" ||
			got.Timeline.Steps["apply"].State != "skipped" || got.Timeline.Steps["verify"].State != "skipped" {
			t.Fatalf("unexpected original operation %+v", got)
		}
		p := got.LoginProgress
		if p.Outcome != "failed" || p.ReasonCode == nil || *p.ReasonCode != *evidence.Reason || p.Retirement != nil ||
			p.Removal == nil || p.Removal.State != want || strings.Contains(encode(p), link.OperationID) {
			t.Fatalf("want %s with original failure, got %s", want, encode(p))
		}
		if want == "confirmed" {
			if p.Removal.RemovedAt == nil || *p.Removal.RemovedAt != observed {
				t.Fatalf("wrong confirmation date %s", encode(p))
			}
		} else if !strings.Contains(encode(p), `"removed_at":null`) {
			t.Fatalf("invented a removal date %s", encode(p))
		}
	}
	check("pending")
	exec(`UPDATE image_tasks SET state='superseded_pending',sent=1,phase='verify' WHERE id=?`, link.TaskID)
	exec(`UPDATE image_bindings SET managed_revision=managed_revision+1,desired_state='active',state='ready' WHERE auth_account_id=?`, original.AccountID)
	check("pending")
	result := imageOperationResult{Outcome: "removed", ObservedAt: &observed, AcceptedRevision: link.Revision, ActiveRevision: link.Revision}
	exec(`UPDATE image_tasks SET state='superseded',result_json=? WHERE id=?`, encode(result), link.TaskID)
	check("confirmed")
	replay, replayed, err := s.SubmitImageLoginRequest(ctx, req)
	if err != nil || !replayed || replay.LoginProgress == nil || replay.LoginProgress.Removal == nil ||
		replay.LoginProgress.Removal.State != "confirmed" || replay.LoginProgress.Removal.RemovedAt == nil || !replay.LoginProgress.Removal.RemovedAt.Equal(observed) {
		t.Fatalf("unexpected replay %+v %v", replay, err)
	}

	exec(`INSERT INTO image_bindings(source_instance,target_instance,auth_account_id,updated_at)
 VALUES('auth','different-target',?,0)`, original.AccountID)
	for _, change := range []string{
		"binding_id=(SELECT id FROM image_bindings WHERE target_instance='different-target')",
		"enrollment_source='auth_free'",
		"sent=0", "automatic=0", "permanent=1", "reason='paid_plan'", "state='review_required'", "phase='review'",
		"result_json='invalid'", "result_json='{}'", "result_json=json_set(result_json,'$.outcome','superseded_unconfirmed')",
		"result_json=json_set(result_json,'$.accepted_revision',managed_revision+1)",
		"result_json=json_set(result_json,'$.active_revision',managed_revision-1)",
		"result_json=json_remove(result_json,'$.observed_at')",
		"result_json=json_set(result_json,'$.observed_at','0001-01-01T00:00:00Z')",
	} {
		t.Log(change)
		exec("UPDATE image_tasks SET "+change+" WHERE id=?", link.TaskID)
		check("unconfirmed")
		exec(`UPDATE image_tasks SET state='superseded',phase='verify',reason='operator_remove',automatic=1,
 binding_id=(SELECT binding_id FROM image_tasks WHERE operation_id=?),enrollment_source='direct_image',
 permanent=0,sent=1,result_json=? WHERE id=?`, original.OperationID, encode(result), link.TaskID)
	}
	for _, change := range []string{
		"'$.pool_removal.task_id',0", "'$.pool_removal.operation_id',operation_id",
		"'$.pool_removal.managed_revision',managed_revision+2", "'$.pool_removal',null",
		"'$.pool_removal','invalid'", "'$.claim_generation',2", "'$.failure_at',null",
	} {
		t.Log(change)
		exec("UPDATE image_tasks SET login_progress_json=json_set(?,"+change+") WHERE operation_id=?", raw, original.OperationID)
		check("unconfirmed")
	}
	exec(`UPDATE image_tasks SET login_progress_json=json_remove(?,'$.pool_removal') WHERE operation_id=?`, raw, original.OperationID)
	old := directImageQuery(t, s, ctx, req.RequestKey)[0].Receipt
	if old.LoginProgress == nil || old.LoginProgress.Removal != nil || strings.Contains(encode(old.LoginProgress), `"removal"`) {
		t.Fatalf("legacy history gained a removal %+v", old)
	}
}

func TestImageLoginPoolRemovalBlocksRetry(t *testing.T) {
	for _, link := range []string{`null`, `{}`, `"broken"`, `{"task_id":17,"managed_revision":4}`} {
		op := imageLoginOperation{Phase: "login", Progress: sql.NullString{Valid: true, String: `{"outcome":"failed","pool_removal":` + link + `}`}}
		if stopped, blocked := op.stopStatus(); stopped || !blocked {
			t.Fatalf("wrong stop or retry for %s", link)
		}
	}
}
