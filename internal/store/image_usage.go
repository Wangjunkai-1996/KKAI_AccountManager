package store

import (
	"encoding/json"
	"regexp"
	"time"
)

const maxImageUsageEvents = 64
const maxImageSafeInteger = 1<<53 - 1

var imageDiagnosticID = regexp.MustCompile("^[0-9a-f]{32}$")

// The standard decoder otherwise merges duplicate keys and treats an omitted
// pointer the same as an explicit null. Both distinctions affect quota evidence.
type imageQuotaField[T any] struct {
	present bool
	value   T
}

func (f *imageQuotaField[T]) UnmarshalJSON(data []byte) error {
	if f.present {
		return ErrImageInvalid
	}
	f.present = true
	return json.Unmarshal(data, &f.value)
}

func (row *ImageRemoteAccount) UnmarshalJSON(data []byte) error {
	type fields ImageRemoteAccount
	*row = ImageRemoteAccount{}
	decoded := struct {
		fields
		CooldownUntil  json.RawMessage             `json:"cooldown_until"`
		QuotaMode      imageQuotaField[string]     `json:"quota_mode"`
		QuotaRemaining imageQuotaField[*int]       `json:"quota_remaining"`
		QuotaResetAt   imageQuotaField[*time.Time] `json:"quota_reset_at"`
		QuotaCheckedAt imageQuotaField[*time.Time] `json:"quota_checked_at"`
		CheckedAt      imageQuotaField[*time.Time] `json:"checked_at"`
	}{}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	if decoded.QuotaMode.present && (decoded.QuotaMode.value != "unreported" ||
		!decoded.QuotaRemaining.present || decoded.QuotaRemaining.value != nil || !decoded.QuotaResetAt.present ||
		decoded.QuotaResetAt.value != nil && decoded.QuotaResetAt.value.IsZero()) {
		return ErrImageInvalid
	}
	*row = ImageRemoteAccount(decoded.fields)
	row.QuotaMode, row.QuotaRemaining = decoded.QuotaMode.value, decoded.QuotaRemaining.value
	row.QuotaResetAt, row.QuotaCheckedAt, row.CheckedAt = decoded.QuotaResetAt.value, decoded.QuotaCheckedAt.value, decoded.CheckedAt.value
	// Malformed optional timing cannot invalidate another row on the page.
	var until time.Time
	if json.Unmarshal(decoded.CooldownUntil, &until) == nil && !until.IsZero() {
		utc := until.UTC()
		row.CooldownUntil = &utc
	}
	return nil
}

// The managed image service owns this bounded snapshot. The revision covers
// both the attempt window and quota changes, including a new quota period.
type ImageUsageSnapshot struct {
	SuccessfulImagesTotal *int64            `json:"successful_images_total,omitempty"`
	QuotaTotal            *int              `json:"quota_total"`
	LastUsedAt            *time.Time        `json:"last_used_at"`
	UsageRevision         *int64            `json:"usage_revision"`
	RecentUsage           []ImageUsageEvent `json:"recent_usage"`
	CycleSuccessRanges    [][]int           `json:"cycle_success_ranges"`
}

func (s *ImageUsageSnapshot) observedSuccessesAfter(seq int64) int64 {
	var count int64
	for _, event := range s.RecentUsage {
		if event.Seq > seq && event.Outcome == "success" {
			count++
		}
	}
	return count
}

func (s *ImageUsageSnapshot) successfulImages() int64 {
	if s.SuccessfulImagesTotal != nil {
		return *s.SuccessfulImagesTotal
	}
	return s.observedSuccessesAfter(0)
}

type ImageUsageEvent struct {
	Seq          int64                 `json:"seq"`
	At           time.Time             `json:"at"`
	Outcome      string                `json:"outcome"`
	Charge       string                `json:"charge"`
	CycleResetAt *time.Time            `json:"cycle_reset_at,omitempty"`
	Slot         *int                  `json:"slot,omitempty"`
	Stage        string                `json:"stage,omitempty"`
	Code         string                `json:"code,omitempty"`
	HTTPStatus   *int                  `json:"http_status,omitempty"`
	Diagnostic   *ImageUsageDiagnostic `json:"diagnostic,omitempty"`
}

type ImageUsageDiagnostic struct {
	ID    string `json:"id"`
	Stage string `json:"stage"`
	Code  string `json:"code"`
}

// A malformed optional diagnostic must not hide the account's usage or quota.
func (d *ImageUsageDiagnostic) UnmarshalJSON(data []byte) error {
	type fields ImageUsageDiagnostic
	var decoded fields
	if err := json.Unmarshal(data, &decoded); err != nil {
		*d = ImageUsageDiagnostic{}
	} else {
		*d = ImageUsageDiagnostic(decoded)
	}
	return nil
}

func imageUsageStage(stage string) string {
	switch stage {
	case "identity", "plan", "quota", "refresh", "generate", "poll", "download":
		return stage
	}
	return ""
}

func (d *ImageUsageDiagnostic) normalize() *ImageUsageDiagnostic {
	if d == nil || !imageDiagnosticID.MatchString(d.ID) {
		return nil
	}
	switch d.Stage {
	case "unknown", "upload", "prepare", "stream", "process":
	default:
		if imageUsageStage(d.Stage) == "" {
			d.Stage = "unknown"
		}
	}
	switch d.Code {
	case "upstream_connection_error", "upstream_stream_error", "upstream_response_invalid", "upstream_http_error",
		"upstream_transport_error", "local_processing_error", "worker_start_failed", "worker_protocol_error",
		"image_local_file_required", "image_text_only", "image_result_missing", "image_upstream_quota_exhausted":
	default:
		d.Code = imageUsageCode(d.Code)
	}
	return d
}

func imageUsageCode(code string) string {
	switch code {
	case "upstream_401", "token_revoked", "invalid_grant", "account_deleted", "account_deactivated",
		"payment_required", "subscription_expired", "deactivated_workspace", "plan_missing", "plan_conflict",
		"paid_plan", "identity_mismatch", "quota_unknown", "quota_exhausted", "upstream_429", "upstream_403",
		"upstream_timeout", "upstream_5xx", "invalid_client", "worker_timeout", "worker_failed", "lease_revoked",
		"invalid_image", "no_image", "worker_interrupted", "upscale_failed":
		return code
	default:
		return "worker_failed"
	}
}

func (s *ImageUsageSnapshot) normalize() bool {
	if s.UsageRevision == nil || *s.UsageRevision < 0 || *s.UsageRevision > maxImageSafeInteger ||
		len(s.RecentUsage) > maxImageUsageEvents || len(s.CycleSuccessRanges) > 256 || s.QuotaTotal != nil && (*s.QuotaTotal < 0 || int64(*s.QuotaTotal) > maxImageSafeInteger) {
		return false
	}
	lastSlot := 0
	for _, r := range s.CycleSuccessRanges {
		if len(r) != 2 || s.QuotaTotal == nil || r[0] <= lastSlot || r[1] < r[0] || r[1] > *s.QuotaTotal {
			return false
		}
		lastSlot = r[1]
	}
	var previousSeq int64
	for i := range s.RecentUsage {
		e := &s.RecentUsage[i]
		if e.Seq <= previousSeq || e.Seq > *s.UsageRevision || e.At.IsZero() ||
			(e.Outcome != "success" && e.Outcome != "failure") ||
			(e.Charge != "used" && e.Charge != "unused" && e.Charge != "unknown") {
			return false
		}
		previousSeq = e.Seq
		e.At = e.At.UTC()
		if e.Slot != nil && (e.CycleResetAt == nil || e.Charge == "unknown" || *e.Slot < 1 || int64(*e.Slot) > maxImageSafeInteger) {
			e.Slot = nil
		}
		if e.Outcome == "failure" {
			e.Code = imageUsageCode(e.Code)
			e.Stage = imageUsageStage(e.Stage)
			e.Diagnostic = e.Diagnostic.normalize()
			if e.HTTPStatus != nil && (*e.HTTPStatus < 100 || *e.HTTPStatus > 599) {
				e.HTTPStatus = nil
			}
		} else {
			e.Stage, e.Code, e.HTTPStatus, e.Diagnostic = "", "", nil, nil
		}
		if s.LastUsedAt == nil || e.At.After(*s.LastUsedAt) {
			s.LastUsedAt = &e.At
		}
	}
	if s.LastUsedAt != nil {
		utc := s.LastUsedAt.UTC()
		s.LastUsedAt = &utc
	}
	return true
}

func (row *ImageRemoteAccount) mergeUsage(previous ImageRemoteAccount) {
	row.DispatchBlockReason = imageDispatchBlockReason(row.DispatchBlockReason)
	sameReceipt := previous.SourceInstance == row.SourceInstance && previous.AccountID == row.AccountID &&
		previous.OperationID == row.OperationID && previous.AcceptedRevision == row.AcceptedRevision &&
		previous.ActiveRevision == row.ActiveRevision && previous.CredentialRevision == row.CredentialRevision &&
		sameImageIdentity(previous.WebUserID, row.WebUserID) && sameImageIdentity(previous.WorkspaceID, row.WorkspaceID)
	samePeriod := row.QuotaResetAt == nil && previous.QuotaResetAt == nil ||
		row.QuotaResetAt != nil && previous.QuotaResetAt != nil && row.QuotaResetAt.Equal(*previous.QuotaResetAt)
	sameVersion := previous.UsageRevision != nil && row.UsageRevision != nil && *previous.UsageRevision == *row.UsageRevision
	legacy := row.UsageRevision == nil
	unverified := row.quotaUnverified()
	rejected := row.mergeUsageSnapshot(previous)
	if (legacy || rejected || sameVersion) && (!sameReceipt || !samePeriod) {
		row.QuotaTotal, row.CycleSuccessRanges = nil, nil
	}
	if rejected && previous.UsageRevision != nil && sameReceipt {
		row.CooldownUntil = previous.CooldownUntil
		if previous.DispatchBlockReason != "" {
			row.DispatchBlockReason = imageDispatchBlockReason(previous.DispatchBlockReason)
		}
	}
	// History revisions do not establish a current balance. Keep a new
	// observation together, including an explicit zero or a missing value.
	if row.QuotaMode != "" {
		row.QuotaTotal, row.CycleSuccessRanges = nil, nil
		if row.QuotaMode != "unreported" || row.QuotaRemaining != nil || rejected {
			row.QuotaMode, row.QuotaRemaining, row.QuotaCheckedAt = "", nil, nil
			row.DispatchBlockReason = "quota_unknown"
		}
		return
	}
	if unverified || row.QuotaRemaining == nil {
		row.QuotaRemaining = nil
		return
	}
	if *row.QuotaRemaining == 0 {
		return
	}
	if rejected {
		// An older positive report cannot replace a newer positive receipt.
		// Never infer a balance from a different cycle, identity or unknown quota.
		if sameReceipt && samePeriod && previous.UsageRevision != nil && previous.QuotaRemaining != nil &&
			*previous.QuotaRemaining > 0 && !previous.quotaUnverified() && previous.QuotaMode == "" {
			row.QuotaRemaining, row.QuotaResetAt = previous.QuotaRemaining, previous.QuotaResetAt
			row.CheckedAt, row.QuotaCheckedAt = previous.CheckedAt, previous.QuotaCheckedAt
			return
		}
		row.QuotaRemaining, row.QuotaCheckedAt = nil, nil
		row.DispatchBlockReason = "quota_unknown"
		return
	}
	if sameVersion && sameReceipt && previous.QuotaCheckedAt != nil &&
		(row.QuotaCheckedAt == nil || !row.QuotaCheckedAt.After(*previous.QuotaCheckedAt)) &&
		(!samePeriod || previous.QuotaRemaining == nil || *previous.QuotaRemaining != *row.QuotaRemaining) {
		row.QuotaRemaining = nil
	}
}

func sameImageIdentity(a, b *string) bool {
	return a == b || a != nil && b != nil && *a == *b
}

func (row ImageRemoteAccount) quotaUnverified() bool {
	if row.RowRevision != nil {
		return row.QuotaUncertain
	}
	return row.DispatchBlockReason == "quota_unknown" || row.DispatchBlockReason == "quota_stale"
}

func (row *ImageRemoteAccount) mergeUsageSnapshot(previous ImageRemoteAccount) (rejected bool) {
	if row.UsageRevision == nil {
		// Older producers still report quota and lifecycle changes. Retain the
		// recorded history, but never carry a total into an unconfirmed period.
		row.ImageUsageSnapshot = previous.ImageUsageSnapshot
		if previous.QuotaResetAt == nil || row.QuotaResetAt == nil || !previous.QuotaResetAt.Equal(*row.QuotaResetAt) {
			row.QuotaTotal = nil
			row.CycleSuccessRanges = nil
		}
		return false
	}
	if !row.ImageUsageSnapshot.normalize() || previous.UsageRevision != nil && *row.UsageRevision < *previous.UsageRevision {
		row.ImageUsageSnapshot = previous.ImageUsageSnapshot
		return true
	}
	// Older producers only expose recent events. Count each new sequence
	// once and keep this lower bound across window eviction and downgrades.
	var previousRevision int64
	if previous.UsageRevision != nil {
		previousRevision = *previous.UsageRevision
	}
	total := previous.successfulImages() + row.observedSuccessesAfter(previousRevision)
	if reported := row.SuccessfulImagesTotal; reported != nil && *reported <= maxImageSafeInteger {
		total = max(total, *reported)
	}
	if previous.UsageRevision != nil && *row.UsageRevision == previousRevision {
		// The producer can gain its cumulative field between two events.
		row.ImageUsageSnapshot = previous.ImageUsageSnapshot
	}
	row.SuccessfulImagesTotal = &total
	if previous.LastUsedAt != nil && (row.LastUsedAt == nil || previous.LastUsedAt.After(*row.LastUsedAt)) {
		row.LastUsedAt = previous.LastUsedAt
	}
	if row.QuotaResetAt == nil {
		row.CycleSuccessRanges = nil
	}
	return false
}
