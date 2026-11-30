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

	"github.com/Wei-Shaw/sub2api/tools/openai-login/internal/store"
)

const imageMaxInteger int64 = 9007199254740991

var imageInstanceName = regexp.MustCompile("^[A-Za-z0-9_-]{1,64}$")

type imageSupplyClient struct {
	base, key, source, target string
	http                      *http.Client
}
type imageManagementError struct {
	code       string
	retryAfter time.Duration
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
		return &imageManagementError{code: "transport"}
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
				case "target_instance_mismatch", "stale_revision", "binding_conflict", "terminal_binding":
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
		return &imageManagementError{code: code, retryAfter: imageRetryAfter(res.Header.Get("Retry-After"))}
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 || json.Unmarshal(raw, response) != nil {
		return &imageManagementError{code: "invalid_response"}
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

type imageRemotePoint struct {
	Target string                    `json:"target_instance"`
	Row    *store.ImageRemoteAccount `json:"row"`
}

func (c *imageSupplyClient) point(ctx context.Context, id int64) (*store.ImageRemoteAccount, error) {
	query := url.Values{"source_instance": {c.source}, "account_id": {strconv.FormatInt(id, 10)}}
	var result struct {
		Target string          `json:"target_instance"`
		Row    json.RawMessage `json:"row"`
	}
	if err := c.call(ctx, http.MethodGet, "/internal/accounts?"+query.Encode(), nil, &result); err != nil {
		return nil, err
	}
	if result.Target != c.target {
		return nil, &imageManagementError{code: "target_instance_mismatch"}
	}
	var row *store.ImageRemoteAccount
	if len(result.Row) == 0 || json.Unmarshal(result.Row, &row) != nil || row != nil && (row.SourceInstance != c.source || row.AccountID != id) {
		return nil, &imageManagementError{code: "invalid_response"}
	}
	return row, nil
}
func (c *imageSupplyClient) list(ctx context.Context, after int64) ([]store.ImageRemoteAccount, *int64, error) {
	// A row may carry 64 attempts and the compressed slot history. Keep the
	// largest valid response below call's 1 MiB limit.
	const pageSize = 25
	query := url.Values{"source_instance": {c.source}, "after_account_id": {strconv.FormatInt(after, 10)}, "limit": {strconv.Itoa(pageSize)}}
	var result struct {
		Target string                     `json:"target_instance"`
		Rows   []store.ImageRemoteAccount `json:"rows"`
		Next   *int64                     `json:"next_after_account_id"`
	}
	if err := c.call(ctx, http.MethodGet, "/internal/accounts?"+query.Encode(), nil, &result); err != nil {
		return nil, nil, err
	}
	if result.Target != c.target {
		return nil, nil, &imageManagementError{code: "target_instance_mismatch"}
	}
	last := after
	for _, row := range result.Rows {
		if row.SourceInstance != c.source || row.AccountID <= last || row.AccountID > imageMaxInteger {
			return nil, nil, &imageManagementError{code: "invalid_response"}
		}
		last = row.AccountID
	}
	if result.Rows == nil || len(result.Rows) > pageSize || result.Next != nil && (*result.Next != last || *result.Next <= after) {
		return nil, nil, &imageManagementError{code: "invalid_response"}
	}
	return result.Rows, result.Next, nil
}
func (c *imageSupplyClient) put(ctx context.Context, task store.ImageTask) (*store.ImageRemoteAccount, error) {
	if task.SourceInstance != c.source || task.TargetInstance != c.target {
		return nil, &imageManagementError{code: "target_instance_mismatch"}
	}
	payload := struct {
		ExpectedTarget string                  `json:"expected_target_instance"`
		OperationID    string                  `json:"operation_id"`
		Revision       int64                   `json:"managed_revision"`
		DesiredState   string                  `json:"desired_state"`
		Reason         string                  `json:"reason"`
		Permanent      bool                    `json:"permanent"`
		Credentials    *store.ImageCredentials `json:"credentials,omitempty"`
	}{c.target, task.OperationID, task.ManagedRevision, task.DesiredState, task.Reason, task.Permanent, task.Credentials}
	var result imageRemotePoint
	err := c.call(ctx, http.MethodPut, "/internal/accounts/"+c.source+"/"+strconv.FormatInt(task.AccountID, 10), payload, &result)
	if err != nil {
		return nil, err
	}
	if result.Target != c.target || result.Row == nil || result.Row.SourceInstance != c.source || result.Row.AccountID != task.AccountID {
		return nil, &imageManagementError{code: "target_instance_mismatch"}
	}
	return result.Row, nil
}
