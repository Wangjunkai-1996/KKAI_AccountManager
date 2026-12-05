package main

import (
	"context"
	"errors"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const tempCleanupCapacity = 100

type tempCleanupKey struct {
	destination string
	accountID   int64
}

// Only identifiers and local binding evidence survive the scan. Never retain a
// remote DTO, credentials or upstream diagnostic in the queue.
type tempCleanupCandidate struct {
	binding    store.Sub2Import
	version    int64
	workspace  string
	generation uint64
	scanSeq    uint64
}

func (c tempCleanupCandidate) key() tempCleanupKey {
	return tempCleanupKey{c.binding.DestinationKey, c.binding.AccountID}
}

func newTempCleanupCandidate(b store.Sub2Import, a store.Account) tempCleanupCandidate {
	frozen := store.Sub2Import{
		ID: b.ID, DestinationKey: b.DestinationKey, AccountID: b.AccountID,
		Sub2AccountID: b.Sub2AccountID, OperationID: b.OperationID,
		CredentialVersion: b.CredentialVersion, State: b.State, CreateAcknowledged: b.CreateAcknowledged,
	}
	if b.LinkedRemoteOperation != nil {
		operation := *b.LinkedRemoteOperation
		frozen.LinkedRemoteOperation = &operation
	}
	return tempCleanupCandidate{binding: frozen, version: a.CredentialVersion, workspace: a.ChatGPTAccountID}
}

func sameTempCleanupBinding(a, b store.Sub2Import) bool {
	return sameCleanupBinding(a, b) && a.CreateAcknowledged == b.CreateAcknowledged &&
		(a.LinkedRemoteOperation == nil && b.LinkedRemoteOperation == nil ||
			a.LinkedRemoteOperation != nil && b.LinkedRemoteOperation != nil && *a.LinkedRemoteOperation == *b.LinkedRemoteOperation)
}

func sameTempCleanupIdentity(a, b tempCleanupCandidate) bool {
	return sameTempCleanupBinding(a.binding, b.binding) && a.version == b.version && a.workspace == b.workspace
}

type tempCleanupRetry struct {
	candidate      tempCleanupCandidate
	failures       int
	nextEligibleAt time.Time
	lastScanSeq    uint64
}

type tempCleanupQueue struct {
	mu      sync.Mutex // Never held across network or store operations.
	pending []tempCleanupCandidate
	active  map[tempCleanupKey]bool // queued and in-flight share the same key/capacity.
	retry   map[tempCleanupKey]tempCleanupRetry
	cursor  int64
}

func tempCleanupStatusCandidate(status sub2AccountStatus) bool {
	until, valid := remoteStatusTime(status.TempUnschedulableUntil)
	return status.Imported && status.Exists && !status.Unknown && !status.Stale &&
		strings.EqualFold(status.Status, "active") && status.ErrorMessage == "" &&
		status.Schedulable != nil && *status.Schedulable && valid && until.After(time.Now())
}

// Called only after both local inventories have been read completely. A partial
// remote scan or a scope switch must not erase Retry-After for a live identity.
func (s *sub2RecoveryService) pruneTempCleanupRetries(accounts map[int64]store.Account, bindings map[int64]store.Sub2Import) {
	q := &s.tempCleanup
	q.mu.Lock()
	defer q.mu.Unlock()
	for key, retry := range q.retry {
		a, accountOK := accounts[key.accountID]
		b, bindingOK := bindings[key.accountID]
		if !accountOK || !bindingOK || !sameTempCleanupIdentity(retry.candidate, newTempCleanupCandidate(b, a)) {
			delete(q.retry, key)
		}
	}
}

func (s *sub2RecoveryService) enqueueTempCleanups(statuses map[int64]sub2AccountStatus, generation, scanSeq uint64) (queued, deferred int) {
	if !s.scanGenerationCurrent(generation) {
		return
	}
	ids := make([]int64, 0)
	for id, status := range statuses {
		if status.tempCandidate != nil && tempCleanupStatusCandidate(status) {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	q := &s.tempCleanup
	q.mu.Lock()
	if q.active == nil {
		q.active = make(map[tempCleanupKey]bool)
		q.retry = make(map[tempCleanupKey]tempCleanupRetry)
	}
	start := sort.Search(len(ids), func(i int) bool { return ids[i] > q.cursor })
	now := time.Now()
	for i := range ids {
		id := ids[(start+i)%len(ids)]
		c := *statuses[id].tempCandidate
		c.generation, c.scanSeq = generation, scanSeq
		key := c.key()
		retry, exists := q.retry[key]
		if exists && !sameTempCleanupIdentity(c, retry.candidate) {
			delete(q.retry, key)
			retry, exists = tempCleanupRetry{}, false
		}
		if q.active[key] || exists && (now.Before(retry.nextEligibleAt) || retry.lastScanSeq == scanSeq) || len(q.active) >= tempCleanupCapacity {
			deferred++
			continue
		}
		q.pending = append(q.pending, c)
		q.active[key] = true
		retry.candidate, retry.lastScanSeq = c, scanSeq
		q.retry[key] = retry
		q.cursor = id
		queued++
	}
	q.mu.Unlock()
	if queued > 0 {
		s.notify()
	}
	return
}

func (s *sub2RecoveryService) processNextTempCleanup() bool {
	q := &s.tempCleanup
	q.mu.Lock()
	if len(q.pending) == 0 {
		q.mu.Unlock()
		return false
	}
	c := q.pending[0]
	q.pending[0] = tempCleanupCandidate{}
	q.pending = q.pending[1:]
	retry := q.retry[c.key()]
	q.mu.Unlock()
	var err error
	if time.Now().Before(retry.nextEligibleAt) {
		err = &recoveryOperationError{Code: "rate_limited"}
	} else {
		err = s.processTempCleanup(c)
	}
	var storageRead *recoveryStorageReadError
	if errors.As(err, &storageRead) {
		s.stopRecoveryRead(0, storageRead)
		err = &recoveryOperationError{Code: "storage_read_deferred"}
	}
	q.mu.Lock()
	delete(q.active, c.key())
	// A concurrent complete inventory may have removed or replaced this identity.
	if current, exists := q.retry[c.key()]; exists && sameTempCleanupIdentity(current.candidate, c) {
		if err == nil {
			current.failures, current.nextEligibleAt = 0, time.Time{}
		} else if !time.Now().Before(current.nextEligibleAt) {
			current.nextEligibleAt = time.Now().Add(recoveryRetryDelay(classifyRecoveryError(err), current.failures))
			current.failures = min(current.failures+1, 16)
		}
		q.retry[c.key()] = current
	}
	q.mu.Unlock()
	code := "confirmed"
	if err != nil {
		code = classifyRecoveryError(err).Code
	}
	log.Printf("sub2_temp_cleanup account_id=%d sub2_account_id=%d result=%s", c.binding.AccountID, c.binding.Sub2AccountID, code)
	return true // One candidate per turn; empty/deferred work yields to other classes.
}

func (s *sub2RecoveryService) validateTempCleanupLocal(ctx context.Context, c tempCleanupCandidate, scope store.InspectionScope) (store.Account, error) {
	if !s.configured() || c.binding.DestinationKey != s.sub2.destinationKey || !s.scanGenerationCurrent(c.generation) {
		return store.Account{}, &recoveryOperationError{Code: "inspection_scope_paused"}
	}
	a, err := s.store.GetAccountByID(ctx, c.binding.AccountID)
	if errors.Is(err, store.ErrAccountNotFound) {
		return a, store.ErrRecoveryBindingChanged
	}
	if err != nil {
		return a, &recoveryStorageReadError{err}
	}
	if a.CredentialVersion != c.version || a.ChatGPTAccountID == "" || a.ChatGPTAccountID != c.workspace ||
		a.Sub2EligibilityError() != nil || !store.IsSub2PaidPlan(a.PlanType) {
		return a, store.ErrRecoveryBindingChanged
	}
	bindings, err := s.sub2.bindingsForRemoteID(ctx, c.binding.Sub2AccountID)
	if err != nil {
		return a, &recoveryStorageReadError{err}
	}
	if len(bindings) != 1 || !sameTempCleanupBinding(bindings[0], c.binding) || c.binding.State != "imported" || !c.binding.CreateAcknowledged {
		return a, store.ErrRecoveryBindingChanged
	}
	currentScope, err := s.store.GetInspectionScope(ctx, c.binding.DestinationKey)
	if err != nil {
		return a, &recoveryStorageReadError{err}
	}
	if currentScope != scope {
		return a, &recoveryOperationError{Code: "inspection_scope_paused"}
	}
	allowed, err := s.automaticRecoveryAllowed(ctx, a.ID)
	if err != nil {
		return a, &recoveryStorageReadError{err}
	}
	if !allowed {
		return a, &recoveryOperationError{Code: "account_busy"}
	}
	return a, nil
}

func (s *sub2RecoveryService) readTempCleanupCandidate(ctx context.Context, c tempCleanupCandidate, scope store.InspectionScope) (map[string]any, error) {
	if _, err := s.validateTempCleanupLocal(ctx, c, scope); err != nil {
		return nil, err
	}
	detail, err := s.sub2Account(withSub2StatusFresh(ctx), c.binding.Sub2AccountID)
	if err != nil {
		return nil, err
	}
	a, err := s.validateTempCleanupLocal(ctx, c, scope)
	if err != nil {
		return nil, err
	}
	if verifyBoundRecoveryIdentity(detail, a, c.binding) != nil ||
		verifySub2AccountIdentity(detail, c.binding.Sub2AccountID, a.ID, a) != nil || !boundImportMarkerMatches(detail, c.binding) {
		return nil, store.ErrRecoveryBindingChanged
	}
	scheduled, known := boolField(detail, "schedulable")
	if !known || !scheduled || recoveryAccountDisabled(detail) {
		return nil, &recoveryOperationError{Code: "manual_pause", RequiresAction: true}
	}
	return detail, nil
}

func (s *sub2RecoveryService) processTempCleanup(c tempCleanupCandidate) error {
	if !s.configured() || !s.scanGenerationCurrent(c.generation) {
		return &recoveryOperationError{Code: "inspection_scope_paused"}
	}
	ctx, cancel := context.WithTimeout(s.ctx, recoveryProbeTimeout+30*time.Second)
	defer cancel()
	lease, err := s.store.AcquireAccountRecovery(ctx, c.binding.AccountID)
	if errors.Is(err, store.ErrAccountBusy) {
		return &recoveryOperationError{Code: "account_busy"}
	}
	if err != nil {
		return &recoveryStorageReadError{err}
	}
	defer lease.Release()
	scope, err := s.store.GetInspectionScope(ctx, c.binding.DestinationKey)
	if err != nil {
		return &recoveryStorageReadError{err}
	}
	read := func(ctx context.Context) (map[string]any, error) { return s.readTempCleanupCandidate(ctx, c, scope) }
	before, err := read(ctx)
	if err != nil {
		return err
	}
	active, err := activeTempUnschedulable(before)
	if err != nil || !active {
		return err
	}
	if err := verifySub2RecoveryRuntime(before); err != nil {
		return err
	}
	if err := s.verifySub2AccountProbe(ctx, c.binding.Sub2AccountID); err != nil {
		failure := classifyRecoveryError(err)
		if !failure.CredentialInvalid {
			return err
		}
		// Probe can set status=error itself. Revalidate the same identity and
		// current intent, without requiring active+temp, before normal AUTH checks.
		current, err := read(ctx)
		if err != nil {
			return err
		}
		if !sameProbeModelMapping(before, current) {
			return &recoveryOperationError{Code: "temp_state_changed"}
		}
		checks, err := s.store.ListAccountCheckSummaries(ctx, c.binding.DestinationKey)
		if err != nil {
			return &recoveryStorageReadError{err}
		}
		check := checks[c.binding.AccountID]
		if !check.Eligible || check.CooldownRemainingSeconds > 0 || check.LatestTask != nil && (check.LatestTask.State == "queued" || check.LatestTask.State == "running") {
			return &recoveryOperationError{Code: "account_busy"}
		}
		if _, err := s.validateTempCleanupLocal(ctx, c, scope); err != nil {
			return err
		}
		if _, err := s.queueRecoveryChecks(ctx, []int64{c.binding.AccountID}, false); err != nil {
			var checkErr *store.AccountCheckError
			if errors.As(err, &checkErr) {
				if checkErr.Code == "batch_active" {
					return &recoveryOperationError{Code: "account_busy"}
				}
				return &recoveryOperationError{Code: "configuration", RequiresAction: true}
			}
			if ctx.Err() != nil || temporaryStorageRead(err) {
				return &recoveryOperationError{Code: "storage_read_deferred"}
			}
			s.pauseRecovery(0, err)
			return &recoveryOperationError{Code: "check_queue_storage_failed", RequiresAction: true}
		}
		return failure
	}
	after, err := s.clearTempAfterProbe(ctx, c.binding.Sub2AccountID, before, read)
	if err != nil {
		return err
	}
	if summary := tempCleanupSummary(after); summary != "" {
		log.Printf("sub2_temp_cleanup_partial account_id=%d sub2_account_id=%d summary=%s", c.binding.AccountID, c.binding.Sub2AccountID, summary)
	}
	return verifySub2Scheduling(after, true)
}
