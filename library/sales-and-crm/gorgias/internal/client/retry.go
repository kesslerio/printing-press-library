// Copyright 2026 chrisyoungcooks. Licensed under Apache-2.0. See LICENSE.

package client

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mvanhorn/printing-press-library/library/sales-and-crm/gorgias/internal/cliutil"
)

const (
	defaultMaxRetries     = 5
	defaultRetryBudget    = 120 * time.Second
	defaultRetryBaseDelay = 500 * time.Millisecond
	maxRetryBackoff       = 8 * time.Second
	duplicateWindow       = 15 * time.Minute
	// Gorgias timestamps can be second-precision while the local clock is not;
	// a very small skew allowance prevents truncation from hiding the first
	// attempt without accepting a genuinely pre-existing identical message.
	duplicateClockSkew    = 2 * time.Second
	duplicateScanMaxPages = 25
)

// RetryOptions controls transient-failure retry behavior. MaxRetries is the
// number of retries after the initial request, not the total number of tries.
type RetryOptions struct {
	MaxRetries int
	Budget     time.Duration
	BaseDelay  time.Duration
	Disabled   bool
}

// DefaultRetryOptions returns the production retry policy.
func DefaultRetryOptions() RetryOptions {
	return RetryOptions{
		MaxRetries: defaultMaxRetries,
		Budget:     defaultRetryBudget,
		BaseDelay:  defaultRetryBaseDelay,
	}
}

// RetryOptionsFromEnv returns the environment-derived retry policy used to
// seed both the client and the CLI flag defaults.
func RetryOptionsFromEnv() RetryOptions {
	return retryOptionsFromEnv()
}

func retryOptionsFromEnv() RetryOptions {
	opts := DefaultRetryOptions()
	if v := strings.TrimSpace(os.Getenv("GORGIAS_PP_MAX_RETRIES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			opts.MaxRetries = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("GORGIAS_PP_RETRY_BUDGET_SECONDS")); v != "" {
		if seconds, err := strconv.ParseFloat(v, 64); err == nil {
			opts.Budget = time.Duration(seconds * float64(time.Second))
		}
	}
	if v := strings.TrimSpace(os.Getenv("GORGIAS_PP_RETRY_BASE_DELAY_MS")); v != "" {
		if ms, err := strconv.ParseFloat(v, 64); err == nil {
			opts.BaseDelay = time.Duration(ms * float64(time.Millisecond))
		}
	}
	if truthyEnv(os.Getenv("GORGIAS_PP_NO_RETRY")) {
		opts.Disabled = true
	}
	return normalizeRetryOptions(opts)
}

func truthyEnv(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func normalizeRetryOptions(opts RetryOptions) RetryOptions {
	if opts.MaxRetries < 0 {
		opts.MaxRetries = 0
	}
	if opts.Budget < 0 {
		opts.Budget = 0
	}
	if opts.BaseDelay < 0 {
		opts.BaseDelay = 0
	}
	return opts
}

// RetryOptions returns the client's current retry policy.
func (c *Client) RetryOptions() RetryOptions {
	return c.retry
}

// SetRetryOptions replaces the client's retry policy.
func (c *Client) SetRetryOptions(opts RetryOptions) {
	c.retry = normalizeRetryOptions(opts)
}

func (c *Client) stderr() io.Writer {
	if c.errOut != nil {
		return c.errOut
	}
	return os.Stderr
}

func (c *Client) sleepForRetry(delay time.Duration) {
	if delay <= 0 {
		return
	}
	if c.retrySleep != nil {
		c.retrySleep(delay)
		return
	}
	time.Sleep(delay)
}

func (c *Client) retryDelay(opts RetryOptions, retryNumber int, retryAfter time.Duration, hasRetryAfter bool) time.Duration {
	if hasRetryAfter {
		return retryAfter
	}
	ceiling := opts.BaseDelay
	for i := 0; i < retryNumber; i++ {
		ceiling *= 2
		if ceiling >= maxRetryBackoff {
			ceiling = maxRetryBackoff
			break
		}
	}
	if ceiling > maxRetryBackoff {
		ceiling = maxRetryBackoff
	}
	if ceiling <= 0 {
		return 0
	}
	random := c.retryRand
	if random == nil {
		random = rand.Float64
	}
	jittered := time.Duration(random() * float64(ceiling))
	if jittered < 0 {
		return 0
	}
	return jittered
}

func retryAfterFromResponse(resp *http.Response) (time.Duration, bool) {
	if resp == nil {
		return 0, false
	}
	header := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if header == "" {
		return 0, false
	}
	if header == "0" {
		// Zero is a valid delta-seconds value: retry immediately rather than
		// falling back to cliutil.RetryAfter's missing/garbage default.
		return 0, true
	}
	if when, err := http.ParseTime(header); err == nil {
		// A syntactically valid HTTP-date in the past means "no additional
		// wait", not the malformed-header fallback.
		wait := time.Until(when)
		if wait < 0 {
			wait = 0
		}
		if wait > cliutil.MaxRetryWait {
			wait = cliutil.MaxRetryWait
		}
		return wait, true
	}
	return cliutil.RetryAfter(resp), true
}

func isIdempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
		return true
	default:
		return false
	}
}

func isWriteMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

func isRetryable5xx(status int) bool {
	switch status {
	case http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func isMessageCreatePost(method, path string) bool {
	if method != http.MethodPost {
		return false
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	return len(parts) == 3 && parts[0] == "tickets" && parts[1] != "" && parts[2] == "messages"
}

func shouldRetryRequest(method, path string, status int, networkFailure bool) bool {
	if status == http.StatusTooManyRequests {
		// A 429 is a rejection before processing, independent of method.
		return true
	}
	ambiguous := networkFailure || isRetryable5xx(status)
	if !ambiguous {
		return false
	}
	return isIdempotentMethod(method) || isMessageCreatePost(method, path)
}

func (c *Client) printRetryAlert(method, path string, status int, err error, retries int, elapsed time.Duration) {
	if err == nil {
		return
	}
	if status == http.StatusTooManyRequests && shouldRetryRequest(method, path, status, false) {
		fmt.Fprintf(c.stderr(), "gorgias-pp-cli ALERT: Gorgias rate limit persisted after %d retries over %.0fs (HTTP 429) on %s %s; request NOT completed\n", retries, elapsed.Seconds(), method, path)
		return
	}
	if !isWriteMethod(method) || retries == 0 {
		return
	}
	reason := "network error"
	if status > 0 {
		reason = fmt.Sprintf("HTTP %d", status)
	}
	fmt.Fprintf(c.stderr(), "gorgias-pp-cli ALERT: Gorgias write failed after %d retries over %.0fs (%s) on %s %s; request NOT completed\n", retries, elapsed.Seconds(), reason, method, path)
}

func hasMessageFingerprint(bodyBytes []byte) bool {
	return messageFingerprint(bodyBytes) != ""
}

func messageFingerprint(bodyBytes []byte) string {
	var body map[string]any
	if len(bodyBytes) == 0 || json.Unmarshal(bodyBytes, &body) != nil {
		return ""
	}
	return fingerprintMessageObject(body)
}

func fingerprintMessageObject(obj map[string]any) string {
	if value, ok := obj["body_text"].(string); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	if value, ok := obj["body_html"].(string); ok && strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return ""
}

// findDuplicateMessage scans recent ticket messages for a message created by
// the first ambiguous POST attempt. It deliberately uses c.do rather than
// c.Get: the duplicate check must never read the five-minute GET cache.
func (c *Client) findDuplicateMessage(path string, bodyBytes []byte, firstAttemptStarted time.Time) (json.RawMessage, error) {
	fingerprint := messageFingerprint(bodyBytes)
	if fingerprint == "" {
		return nil, nil
	}

	cursor := ""
	for page := 0; page < duplicateScanMaxPages; page++ {
		params := map[string]string{
			"limit":    "100",
			"order_by": "created_datetime:desc",
		}
		if cursor != "" {
			params["cursor"] = cursor
		}
		data, _, err := c.doWithRetryStart(http.MethodGet, path, params, nil, nil, firstAttemptStarted)
		if err != nil {
			return nil, err
		}
		items, nextCursor, hasMore, ok := extractMessagePage(data)
		if !ok {
			return nil, fmt.Errorf("message list response had an unrecognized shape")
		}
		for _, item := range items {
			if duplicateMessageMatches(item, fingerprint, firstAttemptStarted, time.Now()) {
				return item, nil
			}
		}
		if !hasMore || nextCursor == "" || nextCursor == cursor {
			return nil, nil
		}
		cursor = nextCursor
	}
	return nil, fmt.Errorf("duplicate scan exceeded %d pages; not safe to retry", duplicateScanMaxPages)
}

func extractMessagePage(data json.RawMessage) (items []json.RawMessage, nextCursor string, hasMore bool, ok bool) {
	if strings.TrimSpace(string(data)) == "null" {
		return nil, "", false, false
	}
	if err := json.Unmarshal(data, &items); err == nil {
		return items, "", false, true
	}
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil, "", false, false
	}
	for _, key := range []string{"data", "results", "items", "records"} {
		raw, ok := envelope[key]
		if !ok {
			continue
		}
		if strings.TrimSpace(string(raw)) == "null" {
			continue
		}
		if err := json.Unmarshal(raw, &items); err == nil {
			nextCursor = envelopeNextCursor(envelope)
			return items, nextCursor, nextCursor != "", true
		}
	}
	return nil, "", false, false
}

func envelopeNextCursor(envelope map[string]json.RawMessage) string {
	if raw, ok := envelope["meta"]; ok {
		var meta map[string]json.RawMessage
		if json.Unmarshal(raw, &meta) == nil {
			if cursor := jsonScalarString(meta["next_cursor"]); cursor != "" {
				return cursor
			}
		}
	}
	for _, key := range []string{"next_cursor", "cursor"} {
		if cursor := jsonScalarString(envelope[key]); cursor != "" {
			return cursor
		}
	}
	return ""
}

func jsonScalarString(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

func duplicateMessageMatches(raw json.RawMessage, fingerprint string, firstAttemptStarted, now time.Time) bool {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	fromAgent, _ := obj["from_agent"].(bool)
	if !fromAgent || fingerprintMessageObject(obj) != fingerprint {
		return false
	}
	created, ok := messageCreatedAt(obj["created_datetime"])
	if !ok {
		return false
	}
	if now.Sub(created) > duplicateWindow || created.After(now.Add(duplicateClockSkew)) {
		return false
	}
	return !created.Before(firstAttemptStarted.Add(-duplicateClockSkew))
}

func messageCreatedAt(value any) (time.Time, bool) {
	switch v := value.(type) {
	case string:
		for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05Z0700", "2006-01-02 15:04:05"} {
			if ts, err := time.Parse(layout, v); err == nil {
				return ts, true
			}
		}
	case float64:
		return time.Unix(int64(v), 0), true
	case json.Number:
		if seconds, err := v.Int64(); err == nil {
			return time.Unix(seconds, 0), true
		}
	}
	return time.Time{}, false
}

func duplicateMessageID(raw json.RawMessage) string {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		return "unknown"
	}
	if id, ok := obj["id"]; ok {
		return fmt.Sprintf("%v", id)
	}
	return "unknown"
}
