-- Read-only inventory after the additive delivery migration. No secret fields.
-- Run against a consistent copy or a connection opened with mode=ro.
WITH latest AS (
  SELECT account_id,destination_key,MAX(id) AS id
  FROM account_deliveries GROUP BY account_id,destination_key
)
SELECT d.id AS delivery_id,d.account_id,d.destination_key,
       d.credential_version,d.intent_revision,d.state,d.error_code,
       d.allow_create,d.reconcile_only,d.import_credential_version,
       i.id AS import_id,i.operation_id,i.state AS import_state,i.sub2_account_id,
       COALESCE(NULLIF(d.recovery_task_id,0),r.id,0) AS recovery_id,
       r.state AS recovery_state,
       d.first_claimed_at,d.checking_started_at,d.account_busy_count,
       CASE
         WHEN d.recovery_task_id>0 OR r.id IS NOT NULL OR i.state='imported'
           THEN 'existing_binding_or_recovery'
         WHEN d.reconcile_only=1 OR i.state IN ('sending','confirming','unknown')
           THEN 'confirm_original_operation'
         WHEN d.state NOT IN ('completed','canceled') AND i.id IS NULL
           AND (d.error_code='first_import_authorization_required'
                OR d.import_operation_id LIKE 'delivery-%')
           THEN 'explicit_first_import_review'
         WHEN d.state='requires_action' OR d.manual_action<>'' OR d.state='canceled'
           THEN 'review_hold'
         ELSE 'queued_or_retry'
       END AS next_action
FROM latest l JOIN account_deliveries d ON d.id=l.id
LEFT JOIN sub2_imports i ON i.account_id=d.account_id AND i.destination_key=d.destination_key
LEFT JOIN account_recovery_tasks r ON r.delivery_id=d.id AND r.delivery_id>0
 AND r.account_id=d.account_id AND r.destination_key=d.destination_key AND r.purpose='delivery'
WHERE d.state<>'completed'
ORDER BY d.destination_key,d.id;
