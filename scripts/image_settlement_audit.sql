-- Read-only audit of managed attempts overdue and unfinished at :cutoff
-- (Unix seconds). Report their current settlement, independent of delivery.
SELECT g.id AS attempt_id,
       CASE
         WHEN e.conflicted OR (e.kind IS NOT NULL AND
              (g.submit_intent_at IS NULL OR (g.outcome IS NOT NULL AND g.outcome <> e.kind)))
           THEN '证据冲突'
         WHEN g.outcome = 'not_sent' THEN '已结算·未提交'
         WHEN g.outcome = 'rejected' THEN '已结算·已拒绝'
         WHEN g.outcome = 'used' THEN '已结算·已扣额'
         WHEN e.kind = 'used' THEN '待入账·已确认扣额'
         WHEN e.kind = 'rejected' THEN '待入账·已确认拒绝'
         WHEN g.submit_intent_at IS NULL THEN '待核对·无提交记录'
         ELSE '待核对·扣额未知'
       END AS settlement
FROM generation_attempts AS g
LEFT JOIN managed_generation_evidence AS e ON e.attempt_id = g.id
WHERE g.managed = 1 AND g.expires_at < :cutoff
  AND (g.finished_at IS NULL OR g.finished_at > :cutoff)
ORDER BY g.expires_at, g.id;
