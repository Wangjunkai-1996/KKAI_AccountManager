package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const imageMaxInteger int64 = 9007199254740991

var imageInstanceName = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")
var imageInventoryRevision = regexp.MustCompile("^[0-9a-f]{32}:[1-9][0-9]{0,19}$")

type imageSupplyClient struct {
	base, key, source, target string
	http                      *http.Client
}
type imageManagementError struct {
	code             string
	writeRejection   bool
	retryAfter       time.Duration
	cursorInvalid    bool
	snapshotInvalid  bool
	inventoryInvalid bool
	timedOut         bool
}

func (e *imageManagementError) Error() string { return e.code }

func loadImageSupplyClient() (*imageSupplyClient, error) {
	base := strings.TrimSpace(os.Getenv("OPENAI_LOGIN_IMAGE_URL"))
	keyFile := strings.TrimSpace(os.Getenv("OPENAI_LOGIN_IMAGE_KEY_FILE"))
	source := strings.TrimSpace(os.Getenv("OPENAI_LOGIN_IMAGE_SOURCE_INSTANCE"))
	target := strings.TrimSpace(os.Getenv("OPENAI_LOGIN_IMAGE_TARGET_INSTANCE"))
	if base == "" && keyFile == "" && source == "" && target == "" {
		return nil, nil
	}
	if !validImageManagementURL(base) || !imageInstanceName.MatchString(source) || !imageInstanceName.MatchString(target) {
		return nil, errors.New("invalid image management configuration")
	}
	info, err := os.Stat(keyFile)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4096 {
		return nil, errors.New("image management key file unavailable or permissions invalid")
	}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, errors.New("image management key file unavailable")
	}
	key := strings.TrimSpace(string(data))
	if len(key) < 32 || strings.ContainsAny(key, " \t\r\n") {
		return nil, errors.New("image management key invalid")
	}
	return &imageSupplyClient{base: strings.TrimRight(base, "/"), key: key, source: source, target: target, http: &http.Client{
		Timeout:       15 * time.Second,
		Transport:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, MaxIdleConnsPerHost: 2, ResponseHeaderTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}
func validImageManagementURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.RawPath != "" || u.Path != "" && u.Path != "/" || u.Scheme != "http" || u.Port() == "" {
		return false
	}
	port, err := strconv.Atoi(u.Port())
	ip := net.ParseIP(u.Hostname())
	if err != nil || port <= 0 || port > 65535 || ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	// sys1's Docker daemon disables userland-proxy and route_localnet, so a
	// host process cannot reach a published 127.0.0.1 port. Permit one exact,
	// explicitly configured private bridge address for that deployment shape.
	allowed := net.ParseIP(strings.TrimSpace(os.Getenv("OPENAI_LOGIN_IMAGE_ALLOWED_HOST")))
	return allowed != nil && ip.IsPrivate() && ip.Equal(allowed)
}
func (c *imageSupplyClient) call(ctx context.Context, method, path string, payload any, response any) error {
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil || len(raw) > 64<<10 {
			return &imageManagementError{code: "invalid_payload"}
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return &imageManagementError{code: "configuration"}
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return &imageManagementError{code: "transport", timedOut: os.IsTimeout(err)}
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && !(method == http.MethodPut && res.StatusCode == http.StatusAccepted) {
		code := "invalid_response"
		switch {
		case res.StatusCode == 401 || res.StatusCode == 403:
			code = "integration_auth"
		case res.StatusCode == 409:
			code = "operation_conflict"
			var failure struct {
				Code string `json:"code"`
			}
			if json.NewDecoder(io.LimitReader(res.Body, 1024)).Decode(&failure) == nil {
				switch failure.Code {
				case "target_instance_mismatch", "stale_revision", "binding_conflict", "terminal_binding", "inventory_epoch_changed":
					code = failure.Code
				}
			}
		case res.StatusCode == 429:
			code = "rate_limit"
		case res.StatusCode >= 500:
			code = "target_unavailable"
		case res.StatusCode >= 400:
			code = "invalid_payload"
		}
		return &imageManagementError{code: code, writeRejection: method == http.MethodPut, retryAfter: imageRetryAfter(res.Header.Get("Retry-After"))}
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, response) != nil {
		return &imageManagementError{code: "invalid_response", timedOut: os.IsTimeout(err)}
	}
	return nil
}
func imageRetryAfter(raw string) time.Duration {
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds > 0 {
		if seconds > 3600 {
			seconds = 3600
		}
		return time.Duration(seconds) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		delay := time.Until(t)
		if delay > time.Hour {
			return time.Hour
		}
		if delay > 0 {
			return delay
		}
	}
	return 0
}

type imageResponseVersion struct {
	inventory string
	snapshot  string
	epoch     string
	asOf      *time.Time
}

func imageReadVersion(fields map[string]json.RawMessage, list bool) (imageResponseVersion, error) {
	var version imageResponseVersion
	if snapshot, ok := fields["snapshot_revision"]; list && ok {
		if json.Unmarshal(snapshot, &version.snapshot) != nil || version.snapshot == "" || strings.IndexFunc(version.snapshot, unicode.IsSpace) >= 0 {
			return version, &imageManagementError{code: "invalid_response", snapshotInvalid: true}
		}
	}
	inventory, ok := fields["inventory_revision"]
	if !ok {
		// Old list servers also publish as_of. A row revision, however,
		// always requires a versioned envelope.
		return version, nil
	}
	if json.Unmarshal(inventory, &version.inventory) != nil || !imageInventoryRevision.MatchString(version.inventory) {
		return version, &imageManagementError{code: "invalid_response", inventoryInvalid: true}
	}
	if _, err := strconv.ParseUint(version.inventory[33:], 10, 64); err != nil {
		return version, &imageManagementError{code: "invalid_response", inventoryInvalid: true}
	}
	if list && version.snapshot == "" {
		return version, &imageManagementError{code: "invalid_response", snapshotInvalid: true, inventoryInvalid: true}
	}
	var at time.Time
	if json.Unmarshal(fields["as_of"], &at) != nil || at.IsZero() {
		return version, &imageManagementError{code: "invalid_response", inventoryInvalid: true}
	}
	if _, offset := at.Zone(); offset != 0 {
		return version, &imageManagementError{code: "invalid_response", inventoryInvalid: true}
	}
	utc := at.UTC()
	version.epoch, version.asOf = version.inventory[:32], &utc
	return version, nil
}

func (c *imageSupplyClient) responseTarget(fields map[string]json.RawMessage) error {
	var target string
	if json.Unmarshal(fields["target_instance"], &target) != nil || target == "" {
		return &imageManagementError{code: "invalid_response"}
	}
	if target != c.target {
		return &imageManagementError{code: "target_instance_mismatch"}
	}
	return nil
}

func imageReadRow(raw json.RawMessage, version imageResponseVersion, row *store.ImageRemoteAccount) error {
	fields, err := imageListFields(raw)
	if err != nil {
		return err
	}
	for key := range fields {
		if strings.HasPrefix(key, "_") {
			return &imageManagementError{code: "invalid_response"}
		}
	}
	if json.Unmarshal(raw, row) != nil {
		return &imageManagementError{code: "invalid_response"}
	}
	if version.epoch == "" {
		if _, exists := fields["row_revision"]; exists {
			return &imageManagementError{code: "invalid_response", inventoryInvalid: true}
		}
		return nil
	}
	if row.RowRevision == nil || *row.RowRevision <= 0 || *row.RowRevision > imageMaxInteger ||
		row.UsageRevision == nil || *row.UsageRevision < 0 || *row.UsageRevision > imageMaxInteger {
		return &imageManagementError{code: "invalid_response", inventoryInvalid: true}
	}
	row.InventoryEpoch, row.ProjectionAt = version.epoch, version.asOf
	return nil
}

func (c *imageSupplyClient) readPoint(raw json.RawMessage, id int64, allowEmpty bool) (*store.ImageRemoteAccount, string, error) {
	fields, err := imageListFields(raw)
	if err != nil {
		return nil, "", err
	}
	if err = c.responseTarget(fields); err != nil {
		return nil, "", err
	}
	version, err := imageReadVersion(fields, false)
	if err != nil {
		return nil, "", err
	}
	if allowEmpty && bytes.Equal(fields["row"], []byte("null")) {
		return nil, version.epoch, nil
	}
	var row store.ImageRemoteAccount
	if err = imageReadRow(fields["row"], version, &row); err != nil {
		return nil, "", err
	}
	if row.SourceInstance != c.source || row.AccountID != id || id <= 0 || id > imageMaxInteger {
		return nil, "", &imageManagementError{code: "invalid_response"}
	}
	return &row, version.epoch, nil
}

func (c *imageSupplyClient) point(ctx context.Context, id int64) (*store.ImageRemoteAccount, error) {
	row, _, err := c.pointReceipt(ctx, id)
	return row, err
}

func (c *imageSupplyClient) pointReceipt(ctx context.Context, id int64) (*store.ImageRemoteAccount, string, error) {
	query := url.Values{"source_instance": {c.source}, "account_id": {strconv.FormatInt(id, 10)}}
	var raw json.RawMessage
	if err := c.call(ctx, http.MethodGet, "/internal/accounts?"+query.Encode(), nil, &raw); err != nil {
		return nil, "", err
	}
	return c.readPoint(raw, id, true)
}

// Inspect the original object before decoding into a struct. A missing cursor
// and an explicit null both decode to a nil pointer, and duplicate keys merge.
func imageListFields(raw json.RawMessage) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') {
		return nil, &imageManagementError{code: "invalid_response"}
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok {
			return nil, &imageManagementError{code: "invalid_response"}
		}
		if _, duplicate := fields[key]; duplicate || key != strings.ToLower(key) {
			return nil, &imageManagementError{code: "invalid_response", cursorInvalid: strings.EqualFold(key, "next_after_account_id"),
				snapshotInvalid: strings.EqualFold(key, "snapshot_revision"), inventoryInvalid: strings.EqualFold(key, "inventory_revision")}
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, &imageManagementError{code: "invalid_response"}
		}
		fields[key] = value
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, &imageManagementError{code: "invalid_response"}
	}
	return fields, nil
}

func (c *imageSupplyClient) list(ctx context.Context, after int64) ([]store.ImageRemoteAccount, *int64, error) {
	rows, next, _, err := c.listPage(ctx, after)
	return rows, next, err
}

func (c *imageSupplyClient) listPage(ctx context.Context, after int64) ([]store.ImageRemoteAccount, *int64, string, error) {
	rows, next, version, err := c.inventoryPage(ctx, after)
	return rows, next, version.snapshot, err
}

func (c *imageSupplyClient) inventoryPage(ctx context.Context, after int64) ([]store.ImageRemoteAccount, *int64, imageResponseVersion, error) {
	var version imageResponseVersion
	if after < 0 || after > imageMaxInteger {
		return nil, nil, version, &imageManagementError{code: "invalid_response", cursorInvalid: true}
	}
	// A row may carry 64 attempts and the compressed slot history. Keep the
	// largest valid response below call's 1 MiB limit.
	const pageSize = 25
	query := url.Values{"source_instance": {c.source}, "after_account_id": {strconv.FormatInt(after, 10)}, "limit": {strconv.Itoa(pageSize)}}
	var raw json.RawMessage
	if err := c.call(ctx, http.MethodGet, "/internal/accounts?"+query.Encode(), nil, &raw); err != nil {
		return nil, nil, version, err
	}
	fields, err := imageListFields(raw)
	if err != nil {
		return nil, nil, version, err
	}
	if err = c.responseTarget(fields); err != nil {
		return nil, nil, version, err
	}
	version, err = imageReadVersion(fields, true)
	if err != nil {
		return nil, nil, version, err
	}
	var items []json.RawMessage
	if json.Unmarshal(fields["rows"], &items) != nil || items == nil || len(items) > pageSize {
		return nil, nil, version, &imageManagementError{code: "invalid_response"}
	}
	var next *int64
	if json.Unmarshal(fields["next_after_account_id"], &next) != nil || len(items) == 0 && (after != 0 || next != nil) {
		return nil, nil, version, &imageManagementError{code: "invalid_response", cursorInvalid: true}
	}
	rows := make([]store.ImageRemoteAccount, len(items))
	last := after
	for i, item := range items {
		row := &rows[i]
		if err = imageReadRow(item, version, row); err != nil {
			return nil, nil, version, err
		}
		if row.SourceInstance != c.source || row.AccountID <= last || row.AccountID > imageMaxInteger {
			return nil, nil, version, &imageManagementError{code: "invalid_response"}
		}
		last = row.AccountID
	}
	if next != nil && (*next != last || *next <= after) {
		return nil, nil, version, &imageManagementError{code: "invalid_response", cursorInvalid: true}
	}
	return rows, next, version, nil
}
func (c *imageSupplyClient) put(ctx context.Context, task store.ImageTask) (*store.ImageRemoteAccount, error) {
	if task.SourceInstance != c.source || task.TargetInstance != c.target {
		return nil, &imageManagementError{code: "target_instance_mismatch"}
	}
	payload := struct {
		ExpectedTarget string                  `json:"expected_target_instance"`
		ExpectedEpoch  string                  `json:"expected_inventory_epoch,omitempty"`
		OperationID    string                  `json:"operation_id"`
		Revision       int64                   `json:"managed_revision"`
		DesiredState   string                  `json:"desired_state"`
		Reason         string                  `json:"reason"`
		Permanent      bool                    `json:"permanent"`
		Credentials    *store.ImageCredentials `json:"credentials,omitempty"`
	}{c.target, task.InventoryEpoch, task.OperationID, task.ManagedRevision, task.DesiredState, task.Reason, task.Permanent, task.Credentials}
	var raw json.RawMessage
	err := c.call(ctx, http.MethodPut, "/internal/accounts/"+c.source+"/"+strconv.FormatInt(task.AccountID, 10), payload, &raw)
	if err != nil {
		return nil, err
	}
	row, _, err := c.readPoint(raw, task.AccountID, false)
	return row, err
}
