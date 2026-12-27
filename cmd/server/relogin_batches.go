package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/login"
	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

type batchAttemptKey struct{}

type reloginBatchService struct {
	available atomic.Bool
	store     *store.Store
	login     historyLoginFunc
	check     historyProxyCheck
	observe   func(context.Context, string) (string, error)
	ctx       context.Context
	stop      context.CancelFunc
	done      chan struct{}
	mu        sync.Mutex
	activeID  int64
	cancel    context.CancelFunc
}

func newReloginBatchService(service *login.Service) *reloginBatchService {
	ctx, stop := context.WithCancel(context.Background())
	return &reloginBatchService{store: loginHistory, login: service.LoginWithProxiesContext, check: service.CheckProxy, observe: login.ObservePublicIPv4, ctx: ctx, stop: stop, done: make(chan struct{})}
}
func (s *reloginBatchService) Start() {
	go func() {
		defer close(s.done)
		// Candidate releases must never dispatch work from a copied database.
		if os.Getenv("OPENAI_LOGIN_BATCH_DISABLED") == "1" || sub2Importer == nil || !sub2Importer.configured() {
			<-s.ctx.Done()
			return
		}
		s.available.Store(true)
		defer s.available.Store(false)
		timer := time.NewTicker(2 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			default:
			}
			if err := s.step(); err != nil {
				log.Printf("批量恢复状态保存/读取失败，停止派发，请检查存储")
				return
			}
			select {
			case <-s.ctx.Done():
				return
			case <-timer.C:
			}
		}
	}()
}
func (s *reloginBatchService) Stop() { s.stop(); <-s.done }
func (s *reloginBatchService) save(i *store.ReloginBatchItem) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return s.store.SaveReloginBatchItem(ctx, *i)
}
func (s *reloginBatchService) finish(i *store.ReloginBatchItem, state, message string) error {
	i.State = state
	if state == "review" {
		i.ReviewAfter = time.Now().Add(time.Minute).UnixMilli()
	}
	i.Event(state, message)
	return s.save(i)
}
func batchDestination() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(sub2Importer.destinationKey)))
}
func (s *reloginBatchService) step() error {
	if err := s.reviewDue(); err != nil {
		return err
	}
	if err := s.store.AdvanceWaitingReloginItems(s.ctx); err != nil {
		return err
	}
	if err := s.store.SettleReloginBatches(s.ctx); err != nil {
		return err
	}
	i, ok, err := s.store.NextReloginBatchItem(s.ctx)
	if err != nil || !ok {
		return err
	}
	b, err := s.store.GetReloginBatch(s.ctx, i.BatchID)
	if err != nil {
		return err
	}
	if i.DestinationFingerprint != batchDestination() {
		return s.finish(&i, "review", "Sub2 目标配置已变化，停止自动执行")
	}
	if i.State == "queued" {
		return s.execute(b, &i)
	}
	return s.reconcile(b, &i)
}
func (s *reloginBatchService) execute(b store.ReloginBatch, i *store.ReloginBatchItem) error {
	ctx, cancel := context.WithTimeout(s.ctx, *loginTimeout+90*time.Second)
	s.mu.Lock()
	s.activeID, s.cancel = b.ID, cancel
	s.mu.Unlock()
	defer func() { cancel(); s.mu.Lock(); s.activeID, s.cancel = 0, nil; s.mu.Unlock() }()
	current, err := s.store.GetReloginBatch(ctx, b.ID)
	if err != nil {
		return err
	}
	if current.State == "canceling" {
		return s.finish(i, "canceled", "已取消，未开始登录")
	}
	i.State = "running"
	i.Event("binding", "核对原 Sub2 绑定和当前出口")
	if err = s.save(i); err != nil {
		return err
	}
	select {
	case loginSlots <- struct{}{}:
		defer func() { <-loginSlots }()
	case <-ctx.Done():
		return s.finish(i, "canceled", "等待登录名额时取消")
	}
	a, err := s.store.GetAccountByID(ctx, i.AccountID)
	if err != nil {
		return s.finish(i, "blocked", "账号不存在或无法读取，请核对")
	}
	binding, err := s.store.GetSub2Import(ctx, sub2Importer.destinationKey, i.AccountID)
	if err != nil || binding.State != "imported" || !binding.CreateAcknowledged || binding.OperationID != i.Binding.OperationID || binding.Sub2AccountID != i.Binding.RemoteID || a.CredentialVersion != i.Binding.CredentialVersion {
		return s.finish(i, "blocked", "原绑定或凭据版本已变化，请核对后新建批次")
	}
	status := sub2Importer.readSub2AccountStatus(withSub2StatusFresh(ctx), binding.Sub2AccountID, time.Now(), &binding, a)
	if status.Unknown || status.Stale || !status.Exists {
		return s.finish(i, "blocked", "无法确认原 Sub2 身份，未开始登录")
	}
	req := historyLoginRequest{AccountID: i.AccountID, AutoDeliver: true, ManualAttempt: true, SkipEmailVerification: true, HistoryBindingExpectation: &i.Binding, reloginBatchItemID: i.ID, expectedLoginRevision: i.LoginRevision}
	i.Name = status.Name
	i.GroupIDs = status.GroupIDs
	i.BoundRouteID = status.PrimaryRouteID
	if b.RouteID > 0 {
		req.BindEgressRouteID = &b.RouteID
		req.ExpectedEgressRevision = status.EgressRevision
	}
	if b.GroupID > 0 {
		req.BindGroupID = &b.GroupID
	}
	target := b.RouteID
	if target == 0 {
		target = status.PrimaryRouteID
	}
	routes, err := sub2Importer.egressRoutes(ctx)
	if err != nil {
		return s.finish(i, "blocked", "读取出口列表失败，请稍后重试")
	}
	for _, route := range routes {
		if route.ID == target || target == 0 && status.LegacyProxyID > 0 && route.ProxyID != nil && *route.ProxyID == status.LegacyProxyID {
			i.RouteID = route.ID
			i.ExpectedIP = route.PublicIP
			break
		}
	}
	if i.RouteID == 0 || i.ExpectedIP == "" {
		return s.finish(i, "blocked", "绑定出口缺少可核验的公网 IP，未开始登录")
	}
	// Capture evidence on the exact proxy passed to OAuth, after binding readback.
	run, prepErr := prepareHistoryLogin(ctx, req, func(loginCtx context.Context, email, password, totp, proxy, upstream string) (*login.LoginResult, error) {
		observed, e := s.observe(loginCtx, proxy)
		i.ObservedIP = observed
		if e != nil || observed != i.ExpectedIP {
			return nil, &recoveryOperationError{Code: "egress_unavailable", RequiresAction: true}
		}
		i.BoundRouteID = i.RouteID
		i.Event("login", "已核验登录公网 IP，开始重登；遇邮箱验证码跳过")
		if e = s.save(i); e != nil {
			return nil, e
		}
		return s.login(loginCtx, email, password, totp, proxy, upstream)
	}, s.check)
	if prepErr != nil {
		return s.loginFailure(b, i, prepErr.Response.Code, prepErr.Response.Message)
	}
	ctx = context.WithValue(ctx, batchAttemptKey{}, func(id int64) error { i.AttemptID = id; return s.save(i) })
	// Progress carries only stage names and safe messages; never raw auth responses.
	var progressErr error
	ctx = login.WithProgress(ctx, func(p login.Progress) {
		if progressErr != nil {
			return
		}
		i.Event(p.Stage, p.Message)
		progressErr = s.save(i)
		if progressErr != nil {
			cancel()
		}
	})
	result, loginErr := run(ctx)
	if progressErr != nil {
		return progressErr
	}
	if loginErr != nil {
		if s.ctx.Err() != nil {
			return nil
		} // Restart reconciliation uses the persisted attempt.
		info := describeLoginError(loginErr)
		return s.loginFailure(b, i, info.Code, info.Message)
	}
	if result == nil {
		return s.finish(i, "review", "登录没有返回结果，需要核对")
	}
	d, ok := result.Delivery.(store.AccountDelivery)
	if !ok || d.ID <= 0 || d.AllowCreate || d.OriginalRemoteID != i.Binding.RemoteID || d.CredentialVersion != i.AttemptID {
		return s.finish(i, "review", "登录已结束，但原账号交付回执待核对；不会重复登录")
	}
	i.DeliveryID = d.ID
	i.State = "delivering"
	i.Event("delivering", "AUTH 授权成功，等待更新并核验原 Sub2 账号")
	return s.save(i)
}
func (s *reloginBatchService) loginFailure(b store.ReloginBatch, i *store.ReloginBatchItem, code, message string) error {
	i.Code = code
	_, preflight := historyEgressPreflightReasons[code]
	if preflight {
		message = (&historyEgressPreflightError{Code: code}).Error()
	}
	state := "failed"
	if code == "email_verification_required" {
		state = "email_skipped"
		message = "本次登录遇到邮箱验证码，已跳过；可在账号表单独登录填写"
	}
	if code == "egress_change_unconfirmed" {
		state = "review"
	}
	current, err := s.store.GetReloginBatch(s.ctx, b.ID)
	if err != nil {
		return err
	}
	if current.State == "canceling" && state != "email_skipped" && !preflight {
		state = "review"
		message = "已停止本次登录；已改绑的 IP 保留，请核对账号状态"
	}
	if (code == "egress_unavailable" || code == "egress_proxy_unavailable") && b.RouteID > 0 && current.State == "running" {
		if err = s.store.ControlReloginBatch(s.ctx, b.ID, "pause", "所选出口连接或公网 IP 核验失败，已暂停后续账号；修复后继续"); err != nil {
			return err
		}
	}
	return s.finish(i, state, message)
}
func (s *reloginBatchService) reconcile(b store.ReloginBatch, i *store.ReloginBatchItem) error {
	if i.State == "running" {
		if i.AttemptID == 0 {
			return s.finish(i, "failed", "服务在登录前中断，未开始登录；可新建批次重试")
		}
		i.Binding.Destination = sub2Importer.destinationKey
		state, code, did, err := s.store.ReloginAttemptEvidence(s.ctx, *i)
		if errors.Is(err, store.ErrReloginReceiptMismatch) {
			return s.finish(i, "review", "交付回执属于其他目标，后台稍后自动重查")
		}
		if err != nil {
			return err
		}
		if state == "success" && did > 0 {
			i.DeliveryID = did
			i.State = "delivering"
			i.Event("delivering", "服务恢复，沿原交付回执继续核对")
			if err = s.save(i); err != nil {
				return err
			}
		} else if state == "failed" {
			return s.loginFailure(b, i, code, "登录未完成（"+code+"），可核对后重试")
		} else {
			return s.finish(i, "review", "服务中断，登录结果待核对；未自动重复登录")
		}
	}
	task, err := s.store.GetAccountDelivery(s.ctx, i.DeliveryID)
	if err != nil {
		return err
	}
	if task.AccountID != i.AccountID || task.AllowCreate || task.OriginalRemoteID != i.Binding.RemoteID || task.CredentialVersion != i.AttemptID {
		return s.finish(i, "review", "交付身份或凭据版本不匹配，停止自动核对")
	}
	task, err = deliveryStatus(s.ctx, s.store, task)
	if err != nil {
		return err
	}
	switch task.State {
	case "completed":
		return s.verify(i, b)
	case "canceled":
		return s.finish(i, "failed", "原账号交付已取消，请查看交付任务")
	case "requires_action":
		return s.finish(i, "failed", "原账号交付需要处理："+task.ManualAction)
	}
	if b.State == "canceling" {
		// A submitted remote update cannot be rolled back by canceling the browser.
		return s.finish(i, "review", "后续账号已取消；此项已有交付回执，仍需核对原交付结果（不会重新登录）")
	}
	if time.Now().UnixMilli()-i.UpdatedAt > 15*60*1000 {
		return s.finish(i, "review", "原交付仍未完成，保留回执供核对；不重复登录")
	}
	return nil
}
func (s *reloginBatchService) verify(i *store.ReloginBatchItem, b store.ReloginBatch) error {
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	a, err := s.store.GetAccountByID(ctx, i.AccountID)
	if err != nil {
		return err
	}
	binding, err := s.store.GetSub2Import(ctx, sub2Importer.destinationKey, i.AccountID)
	if err != nil {
		return err
	}
	if binding.OperationID != i.Binding.OperationID || binding.Sub2AccountID != i.Binding.RemoteID || a.CredentialVersion != i.AttemptID {
		return s.finish(i, "failed", "原交付已完成，但绑定或授权版本已变化，本批未确认恢复")
	}
	status := sub2Importer.readSub2AccountStatus(withSub2StatusFresh(ctx), binding.Sub2AccountID, time.Now(), &binding, a)
	i.BoundRouteID = status.PrimaryRouteID
	i.GroupIDs = status.GroupIDs
	if status.Unknown || status.Stale || !status.Exists {
		return s.finish(i, "review", "已交付，原 Sub2 状态暂时无法核验")
	}
	routes, err := sub2Importer.egressRoutes(ctx)
	if err != nil {
		return s.finish(i, "review", "出口目录暂不可用，后台稍后自动重查")
	}
	routeMatches := false
	for _, r := range routes {
		if r.ID == i.RouteID && (status.PrimaryRouteID == r.ID || status.PrimaryRouteID == 0 && r.ProxyID != nil && *r.ProxyID == status.LegacyProxyID) {
			routeMatches = r.PublicIP == i.ExpectedIP && i.ObservedIP == i.ExpectedIP
			i.BoundRouteID = r.ID
		}
	}
	if !routeMatches {
		return s.finish(i, "failed", "原交付已完成，但当前出口与本次登录 IP 不一致，本批未恢复")
	}
	if b.GroupID > 0 && (len(status.GroupIDs) != 1 || status.GroupIDs[0] != b.GroupID) {
		return s.finish(i, "failed", "原交付已完成，但当前分组与本批选择不一致，本批未恢复")
	}
	if !status.SchedulingVerified || status.EffectiveSchedulable == nil || !*status.EffectiveSchedulable {
		return s.finish(i, "failed", "原 Sub2 已更新，但仍不可调度，请查看账号状态")
	}
	return s.finish(i, "success", "原 Sub2 账号恢复可用；出口及分组核验通过")
}

type createReloginBatchRequest struct {
	RequestKey string  `json:"request_key"`
	AccountIDs []int64 `json:"account_ids"`
	RouteID    int64   `json:"route_id"`
	GroupID    int64   `json:"group_id"`
	ParentID   int64   `json:"parent_id"`
}

func (s *reloginBatchService) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(status int, message string) { respondJSONStatus(w, status, LoginResponse{Message: message}) }
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	suffix := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/relogin-batches"), "/")
	if suffix == "" {
		if r.Method == http.MethodGet {
			b, err := s.store.ListReloginBatches(ctx)
			if err != nil {
				fail(503, "批次记录读取失败")
				return
			}
			respondJSON(w, map[string]any{"success": true, "batches": b, "worker_running": s.available.Load()})
			return
		}
		if r.Method != http.MethodPost {
			fail(405, "Method not allowed")
			return
		}
		var req createReloginBatchRequest
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10))
		d.DisallowUnknownFields()
		if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || !store.ValidReloginBatchKey(req.RequestKey) || len(req.AccountIDs) == 0 || len(req.AccountIDs) > 500 || req.RouteID < 0 || req.GroupID < 0 || req.ParentID < 0 {
			fail(400, "批次参数无效（每批 1–500 个账号）")
			return
		}
		payload, _ := json.Marshal(req)
		if b, found, err := s.store.FindReloginBatch(ctx, req.RequestKey, payload); err != nil {
			if errors.Is(err, store.ErrBatchConflict) {
				fail(409, "请求标识已用于其他内容，请核对原批次")
			} else {
				fail(503, "暂时无法读取原请求，请沿用本次请求重试")
			}
			return
		} else if found {
			respondJSON(w, map[string]any{"success": true, "batch": b})
			return
		}
		if sub2Importer == nil || !sub2Importer.configured() || os.Getenv("OPENAI_LOGIN_BATCH_DISABLED") == "1" || !s.available.Load() {
			fail(503, "后台批量服务未启用")
			return
		}
		if req.RouteID > 0 {
			if _, err := sub2Importer.selectedHistoryProxy(ctx, req.RouteID, s.check); err != nil {
				fail(400, "所选 IP 当前无法连接，未创建批次；请修复该出口后重试")
				return
			}
		}
		if req.GroupID > 0 {
			if err := sub2Importer.validateHistoryGroup(ctx, req.GroupID); err != nil {
				fail(400, "所选 Sub2 分组不可用")
				return
			}
		}
		b := store.ReloginBatch{RequestKey: req.RequestKey, RouteID: req.RouteID, GroupID: req.GroupID, ParentID: req.ParentID}
		seen := map[int64]bool{}
		for _, id := range req.AccountIDs {
			if id <= 0 || seen[id] {
				fail(400, "账号 ID 无效或重复")
				return
			}
			seen[id] = true
			a, err := s.store.GetAccountByID(ctx, id)
			if err != nil {
				fail(400, "所选账号不存在，请刷新")
				return
			}
			i := store.ReloginBatchItem{AccountID: id, Email: a.Email, State: "blocked", DestinationFingerprint: batchDestination()}
			revision, err := s.store.LoginCredentialsRevision(ctx, id)
			if err != nil {
				fail(503, "读取登录资料版本失败")
				return
			}
			i.LoginRevision = revision
			binding, err := s.store.GetSub2Import(ctx, sub2Importer.destinationKey, id)
			if err != nil && !errors.Is(err, store.ErrSub2ImportNotFound) {
				fail(503, "读取原绑定失败")
				return
			}
			if err == nil && binding.State == "imported" && binding.CreateAcknowledged && binding.Sub2AccountID > 0 && !a.IsTerminalUnavailable() && a.CredentialVersion > 0 {
				i.State = "queued"
				i.Binding = store.HistoryBindingExpectation{Destination: sub2Importer.destinationKey, OperationID: binding.OperationID, RemoteID: binding.Sub2AccountID, CredentialVersion: a.CredentialVersion}
			}
			b.Items = append(b.Items, i)
		}
		b, err := s.store.CreateReloginBatch(ctx, b, payload)
		if err != nil {
			if !errors.Is(err, store.ErrBatchConflict) {
				fail(503, "批次保存结果待核对，请沿用本次请求重试")
				return
			}
			respondJSONStatus(w, http.StatusConflict, LoginResponse{
				Code:    "batch_account_conflict",
				Message: "批次未创建。所选账号中有正在处理或结果未确认的记录。系统不会自动重新提交。",
			})
			return
		}
		respondJSONStatus(w, 201, map[string]any{"success": true, "batch": b})
		return
	}
	parts := strings.Split(suffix, "/")
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 || len(parts) > 2 {
		fail(404, "批次不存在")
		return
	}
	b, err := s.store.GetReloginBatch(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		fail(404, "批次不存在")
		return
	}
	if err != nil {
		fail(503, "读取批次失败")
		return
	}
	if len(parts) == 1 && r.Method == http.MethodGet {
		respondJSON(w, map[string]any{"success": true, "batch": b, "automatic_review": true})
		return
	}
	if len(parts) != 2 || r.Method != http.MethodPost {
		fail(405, "Method not allowed")
		return
	}
	action := parts[1]
	if (action == "resume" || action == "reconcile") && !s.available.Load() {
		fail(503, "后台执行当前不可用，请先恢复服务")
		return
	}
	if action == "reconcile" {
		if err = s.store.ReconcileReloginBatch(ctx, id); err != nil {
			fail(503, "核对请求失败，请重试")
			return
		}
		b, err = s.store.GetReloginBatch(ctx, id)
		if err != nil {
			fail(503, "读取批次失败")
			return
		}
		respondJSON(w, map[string]any{"success": true, "batch": b})
		return
	}

	if err = s.store.ControlReloginBatch(ctx, id, action, ""); err != nil {
		fail(409, "批次状态已变化，请刷新")
		return
	}
	if action == "cancel" {
		s.mu.Lock()
		if s.activeID == id && s.cancel != nil {
			s.cancel()
		}
		s.mu.Unlock()
	}
	b, err = s.store.GetReloginBatch(ctx, id)
	if err != nil {
		fail(503, "操作已提交，请刷新核对")
		return
	}
	respondJSON(w, map[string]any{"success": true, "batch": b})
}
