package main

import (
	"context"
	"database/sql"
	"errors"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
	"time"
)

// The serial worker reconciles one due item before dispatching ordinary work.
// Persisted retry deadlines survive restarts and prevent an unavailable account
// from blocking the rest of the queue.
func (s *reloginBatchService) reviewDue() error {
	i, ok, err := s.store.NextReloginReview(s.ctx)
	if err != nil || !ok {
		return err
	}
	i.ReviewedAt = time.Now().UnixMilli()
	if i.DestinationFingerprint != batchDestination() {
		return s.finish(&i, "review", "目标配置已变化，后台等待原目标恢复后自动核对")
	}
	b, err := s.store.GetReloginBatch(s.ctx, i.BatchID)
	if err != nil {
		return err
	}
	if i.AttemptID == 0 {
		return s.finish(&i, "failed", "自动核对完成，未创建登录尝试，本次未执行")
	}
	i.Binding.Destination = sub2Importer.destinationKey
	state, code, did, err := s.store.ReloginAttemptEvidence(s.ctx, i)
	if errors.Is(err, store.ErrReloginReceiptMismatch) {
		return s.finish(&i, "review", "交付回执属于其他目标，后台稍后自动重查")
	}
	if errors.Is(err, sql.ErrNoRows) {
		return s.finish(&i, "review", "登录记录缺失，后台稍后自动重查")
	}
	if err != nil {
		return err
	}
	if i.DeliveryID > 0 && did != i.DeliveryID {
		return s.finish(&i, "review", "交付回执与原操作不一致，后台稍后自动重查")
	}
	if did > 0 {
		task, err := s.store.GetAccountDelivery(s.ctx, did)
		if err != nil {
			return err
		}
		if task.DestinationKey != sub2Importer.destinationKey || task.AccountID != i.AccountID ||
			task.AllowCreate || task.OriginalRemoteID != i.Binding.RemoteID ||
			task.CredentialVersion != i.AttemptID || task.ImportOperationID != i.Binding.OperationID {
			return s.finish(&i, "review", "交付身份与原操作不一致，后台稍后自动重查")
		}
		i.DeliveryID = did
		// Read the existing durable task only. The delivery worker owns dispatch.
		task, err = deliveryStatus(s.ctx, s.store, task)
		if errors.Is(err, store.ErrRecoveryBindingChanged) {
			return s.finish(&i, "review", "交付记录关联已变化，后台稍后自动重查")
		}
		if err != nil {
			return err
		}
		switch task.State {
		case "completed":
			return s.verify(&i, b)
		case "canceled", "requires_action":
			return s.finish(&i, "failed", "自动核对完成，原交付已停止，本次未恢复")
		default:
			return s.finish(&i, "review", "原交付仍在处理，后台稍后自动核对")
		}
	}
	// Credential persistence and delivery enqueue are one transaction. Terminal
	// success without a receipt means the policy did not enqueue a delivery.
	if state == "success" {
		return s.finish(&i, "failed", "自动核对完成，授权已保存，但未生成原账号交付任务，本次未恢复")
	}
	if state != "failed" && state != "interrupted" {
		return s.finish(&i, "review", "登录结果尚未确定，后台稍后自动重查")
	}
	ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
	defer cancel()
	a, err := s.store.GetAccountByID(ctx, i.AccountID)
	if err != nil {
		return err
	}
	binding, err := s.store.GetSub2Import(ctx, sub2Importer.destinationKey, i.AccountID)
	if err != nil {
		return s.finish(&i, "review", "暂时无法读取原绑定，后台稍后自动重查")
	}
	if binding.OperationID != i.Binding.OperationID || binding.Sub2AccountID != i.Binding.RemoteID {
		// The login is terminal and has no delivery. No operation remains to replay.
		return s.finish(&i, "failed", "自动核对完成，原绑定已变化，本次操作已结束")
	}
	status := sub2Importer.readSub2AccountStatus(withSub2StatusFresh(ctx), binding.Sub2AccountID, time.Now(), &binding, a)
	if status.Unknown || status.Stale {
		return s.finish(&i, "review", "远端状态暂时无法确认，后台稍后自动重查")
	}
	if !status.Exists {
		return s.finish(&i, "failed", "自动核对完成，原 Sub2 账号已不存在")
	}
	i.BoundRouteID = status.PrimaryRouteID
	i.GroupIDs = status.GroupIDs
	if state == "failed" || state == "interrupted" {
		if state == "interrupted" || code == "egress_change_unconfirmed" || i.Code == "egress_change_unconfirmed" {
			if status.PrimaryRouteID == 0 && status.LegacyProxyID == 0 {
				return s.finish(&i, "review", "出口信息暂时不完整，后台稍后自动重查")
			}
			message := "自动核对完成，当前绑定为其他出口；上次登录失败，等待项可继续"
			if status.PrimaryRouteID == i.RouteID {
				message = "自动核对完成，所选出口绑定已生效；上次登录失败，等待项可继续"
			}
			return s.finish(&i, "failed", message)
		}
		return s.finish(&i, "failed", "自动核对完成，上次登录失败，等待项可继续")
	}
	return s.finish(&i, "review", "登录结果尚未确定，后台稍后自动重查")
}
