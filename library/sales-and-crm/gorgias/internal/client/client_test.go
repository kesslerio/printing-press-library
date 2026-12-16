package client

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mvanhorn/printing-press-library/library/sales-and-crm/gorgias/internal/config"
)

// newTestClient builds a Client pointed at the given test server with
// Basic-auth credentials wired in.
func newTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	cfg := &config.Config{
		BaseURL:         srv.URL,
		GorgiasUsername: "account-email-placeholder",
		GorgiasApiKey:   "secret-key",
	}
	return New(cfg, 5*time.Second, 0)
}

func TestClient_GET_SendsBasicAuth(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	data, err := c.Get("/account", nil)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if string(data) != `{"ok":true}` {
		t.Errorf("body: want %q, got %q", `{"ok":true}`, data)
	}
	wantCreds := base64.StdEncoding.EncodeToString([]byte("account-email-placeholder:secret-key"))
	if gotAuth != "Basic "+wantCreds {
		t.Errorf("Authorization: want %q, got %q", "Basic "+wantCreds, gotAuth)
	}
}

func TestClient_GET_QueryParams(t *testing.T) {
	var gotURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURL = r.URL.String()
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.Get("/tickets", map[string]string{"limit": "5", "view_id": "123456789"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gotURL, "limit=5") || !strings.Contains(gotURL, "view_id=123456789") {
		t.Errorf("query params dropped: %s", gotURL)
	}
}

func TestClient_404_ReturnsAPIErrorWithStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.Get("/tickets/0", nil)
	if err == nil {
		t.Fatal("expected error on 404")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error must be *APIError; got %T: %v", err, err)
	}
	if apiErr.StatusCode != 404 {
		t.Errorf("APIError.StatusCode: want 404, got %d", apiErr.StatusCode)
	}
	if apiErr.Method != "GET" {
		t.Errorf("APIError.Method: want GET, got %q", apiErr.Method)
	}
	if !strings.Contains(apiErr.Body, "not found") {
		t.Errorf("APIError.Body should carry the response body: got %q", apiErr.Body)
	}
}

func TestClient_POST_SendsJSONBody(t *testing.T) {
	var gotBody []byte
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCT = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":1}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	body := map[string]any{"name": "test", "x": 42}
	data, status, err := c.Post("/tags", body)
	if err != nil {
		t.Fatal(err)
	}
	if status != http.StatusCreated {
		t.Errorf("status: want 201, got %d", status)
	}
	if !strings.Contains(string(gotBody), `"name":"test"`) {
		t.Errorf("server didn't receive expected JSON body: %s", gotBody)
	}
	if gotCT != "application/json" {
		t.Errorf("Content-Type: want application/json, got %q", gotCT)
	}
	if string(data) != `{"id":1}` {
		t.Errorf("response body: want %q, got %q", `{"id":1}`, data)
	}
}

func TestClient_DELETE_ReturnsStatusAndAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("method: want DELETE, got %s", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, status, err := c.Delete("/tags/1")
	if err != nil {
		t.Fatalf("DELETE: %v", err)
	}
	if status != http.StatusNoContent {
		t.Errorf("status: want 204, got %d", status)
	}
}

// When retries are explicitly disabled, 5xx and 429 must surface as a typed
// *APIError on the FIRST response. This preserves an escape hatch for callers
// that need exactly one request/response pair.
func TestClient_NoRetryOn5xxWhenDisabled(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	c.SetRetryOptions(RetryOptions{Disabled: true})
	_, err := c.Get("/", nil)
	if err == nil {
		t.Fatal("expected error on 500")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 500 {
		t.Fatalf("want *APIError{StatusCode:500}, got %T %v", err, err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("expected exactly 1 call (retries disabled); got %d", got)
	}
}

func TestClient_NoRetryOn429WhenDisabled(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	c.SetRetryOptions(RetryOptions{Disabled: true})
	_, err := c.Get("/", nil)
	if err == nil {
		t.Fatal("expected error on 429")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 429 {
		t.Fatalf("want *APIError{StatusCode:429}, got %T %v", err, err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("expected exactly 1 call (retries disabled); got %d", got)
	}
}

func TestClient_NoCredentials_NoBasicHeader(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	cfg := &config.Config{BaseURL: srv.URL}
	c := New(cfg, time.Second, 0)
	if _, err := c.Get("/account", nil); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "" {
		t.Errorf("no creds configured but Authorization header sent: %q", gotAuth)
	}
}

func TestClient_DryRun_DoesNotHitServer(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	c.DryRun = true
	data, _, err := c.Post("/tags", map[string]any{"name": "x"})
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Error("DryRun=true must NOT make a real HTTP request")
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["dry_run"] != true {
		t.Errorf("dry-run envelope should carry dry_run:true; got %v", got)
	}
	if got["method"] != "POST" {
		t.Errorf("dry-run envelope should carry method=POST; got %v", got["method"])
	}
	if got["path"] != "/tags" {
		t.Errorf("dry-run envelope should carry path=/tags; got %v", got["path"])
	}
	if got["body"] == nil {
		t.Errorf("dry-run envelope should carry the structured body for inspection; got %v", got)
	}
}

// fastTestRetry keeps retry behavior observable without making the test suite
// wait: sleeps are recorded, jitter is deterministic, and stderr is captured.
func fastTestRetry(c *Client) (*bytes.Buffer, *[]time.Duration) {
	sleeps := &[]time.Duration{}
	c.retrySleep = func(d time.Duration) {
		*sleeps = append(*sleeps, d)
	}
	c.retryRand = func() float64 { return 0.5 }
	c.retry.BaseDelay = 10 * time.Millisecond
	errOut := &bytes.Buffer{}
	c.errOut = errOut
	return errOut, sleeps
}

func TestClient_Retries429AndHonorsRetryAfter(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := atomic.AddInt32(&calls, 1)
		if call == 1 {
			w.Header().Set("Retry-After", "1")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, sleeps := fastTestRetry(c)
	data, err := c.Get("/account", nil)
	if err != nil {
		t.Fatalf("Get after retry: %v", err)
	}
	if string(data) != `{"ok":true}` {
		t.Fatalf("body = %q", data)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
	if len(*sleeps) != 1 || (*sleeps)[0] != time.Second {
		t.Fatalf("retry sleeps = %v, want exactly 1s from Retry-After", *sleeps)
	}
}

func TestRetryAfterFromResponseHTTPDateAndZero(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	resp.Header.Set("Retry-After", time.Now().Add(7*time.Second).UTC().Format(http.TimeFormat))
	got, ok := retryAfterFromResponse(resp)
	if !ok || got < 5*time.Second || got > 8*time.Second {
		t.Errorf("future HTTP-date retry-after = %v, %v; want present and roughly 7s", got, ok)
	}

	resp.Header.Set("Retry-After", time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat))
	got, ok = retryAfterFromResponse(resp)
	if !ok || got != 0 {
		t.Errorf("past HTTP-date retry-after = %v, %v; want immediate zero wait", got, ok)
	}

	resp.Header.Set("Retry-After", "0")
	got, ok = retryAfterFromResponse(resp)
	if !ok || got != 0 {
		t.Errorf("zero delta retry-after = %v, %v; want immediate zero wait", got, ok)
	}
}

func TestClient_Retries5xxGetWithDeterministicBackoff(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, sleeps := fastTestRetry(c)
	if _, err := c.Get("/tickets", nil); err != nil {
		t.Fatalf("Get after retry: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("calls = %d, want 2", got)
	}
	// Base delay 10ms with deterministic full-jitter value 0.5 => 5ms.
	if len(*sleeps) != 1 || (*sleeps)[0] != 5*time.Millisecond {
		t.Fatalf("retry sleeps = %v, want one 5ms jittered backoff", *sleeps)
	}
}

func TestClient_RetriesGetAfterNetworkError(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&calls, 1) == 1 {
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "hijack unavailable", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	fastTestRetry(c)
	if _, err := c.Get("/tickets", nil); err != nil {
		t.Fatalf("GET after network retry: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Errorf("calls = %d, want 2", got)
	}
}

func TestClient_429ExhaustionAlertsAndPreservesHeaders(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Retry-After", "1")
		w.Header().Set("X-Gorgias-Account-Api-Call-Limit", "40/40")
		http.Error(w, "slow down", http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	errOut, _ := fastTestRetry(c)
	c.retry.MaxRetries = 2
	_, err := c.Get("/account", nil)
	if err == nil {
		t.Fatal("expected 429 error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 429 {
		t.Fatalf("want *APIError status 429, got %T %v", err, err)
	}
	if apiErr.RetryAfter != time.Second {
		t.Errorf("RetryAfter = %v, want 1s", apiErr.RetryAfter)
	}
	if got := apiErr.Headers.Get("X-Gorgias-Account-Api-Call-Limit"); got != "40/40" {
		t.Errorf("rate-limit header = %q, want 40/40", got)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Errorf("calls = %d, want initial try plus 2 retries", got)
	}
	if out := errOut.String(); !strings.Contains(out, "gorgias-pp-cli ALERT: Gorgias rate limit persisted after 2 retries") || !strings.Contains(out, "request NOT completed") {
		t.Errorf("missing exhaustion alert on stderr: %q", out)
	}
}

func TestClient_WriteExhaustionPrintsAlert(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	errOut, _ := fastTestRetry(c)
	c.retry.MaxRetries = 1
	_, _, err := c.Put("/tickets/123", map[string]any{"status": "open"})
	if err == nil {
		t.Fatal("expected 503 error")
	}
	out := errOut.String()
	if !strings.Contains(out, "gorgias-pp-cli ALERT: Gorgias write failed after 1 retries") || !strings.Contains(out, "(HTTP 503) on PUT /tickets/123; request NOT completed") {
		t.Errorf("missing write exhaustion alert: %q", out)
	}
}

func TestDuplicateMessageMatchingWindowAndFingerprint(t *testing.T) {
	started := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	now := started.Add(30 * time.Second)
	message := func(bodyText, bodyHTML string, fromAgent bool, created time.Time) json.RawMessage {
		b, err := json.Marshal(map[string]any{
			"id":               1,
			"body_text":        bodyText,
			"body_html":        bodyHTML,
			"from_agent":       fromAgent,
			"created_datetime": created.Format(time.RFC3339Nano),
		})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	if !duplicateMessageMatches(message("  hello customer\n", "", true, started.Add(time.Second)), "hello customer", started, now) {
		t.Error("surrounding whitespace should normalize for body_text duplicates")
	}
	if !duplicateMessageMatches(message("", " <p>hello</p> ", true, started.Add(time.Second)), "<p>hello</p>", started, now) {
		t.Error("body_html should be used when body_text is absent")
	}
	if duplicateMessageMatches(message("hello customer", "", false, started.Add(time.Second)), "hello customer", started, now) {
		t.Error("customer messages must not count as agent-message duplicates")
	}
	if duplicateMessageMatches(message("hello customer", "", true, started.Add(-time.Minute)), "hello customer", started, now) {
		t.Error("a message created before the first attempt must not count as its duplicate")
	}
	if duplicateMessageMatches(message("hello customer", "", true, started.Add(-16*time.Minute)), "hello customer", started, now) {
		t.Error("messages outside the 15-minute duplicate window must not match")
	}
}

func TestClient_MessageCreateDuplicateAfter5xxIsNotPostedTwice(t *testing.T) {
	var postCalls, getCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tickets/123/messages":
			atomic.AddInt32(&postCalls, 1)
			// The failure is ambiguous: model the server as having created the
			// message even though it returned 500 to the client.
			http.Error(w, "upstream failed after insert", http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/tickets/123/messages":
			atomic.AddInt32(&getCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":               42,
					"body_text":        "hello customer",
					"from_agent":       true,
					"created_datetime": time.Now().UTC().Format(time.RFC3339Nano),
				}},
				"meta": map[string]any{"next_cursor": nil},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	errOut, _ := fastTestRetry(c)
	data, status, err := c.Post("/tickets/123/messages", map[string]any{
		"body_text":  "hello customer",
		"from_agent": true,
	})
	if err != nil {
		t.Fatalf("duplicate should be returned as success, got %v", err)
	}
	if status != http.StatusOK {
		t.Errorf("status = %d, want 200 for recovered duplicate", status)
	}
	if !strings.Contains(string(data), `"id":42`) {
		t.Errorf("returned data should be the existing message, got %s", data)
	}
	if got := atomic.LoadInt32(&postCalls); got != 1 {
		t.Errorf("POST calls = %d, want exactly 1 (never double-send)", got)
	}
	if got := atomic.LoadInt32(&getCalls); got == 0 {
		t.Error("duplicate-check GET did not run")
	}
	if out := errOut.String(); !strings.Contains(out, "message already posted by earlier attempt (id 42); not re-sending") {
		t.Errorf("missing duplicate notice: %q", out)
	}
}

func TestClient_MessageCreateDuplicateAfterNetworkErrorIsNotPostedTwice(t *testing.T) {
	var postCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tickets/123/messages":
			if atomic.AddInt32(&postCalls, 1) == 1 {
				// Close the accepted connection without a response after the server
				// has logically processed the write: the client cannot know whether
				// the POST landed, so it must prove absence before retrying.
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
				http.Error(w, "hijack unavailable", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 99})
		case r.Method == http.MethodGet && r.URL.Path == "/tickets/123/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":               77,
					"body_text":        "network ambiguous",
					"from_agent":       true,
					"created_datetime": time.Now().UTC().Format(time.RFC3339Nano),
				}},
				"meta": map[string]any{"next_cursor": nil},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	fastTestRetry(c)
	data, _, err := c.Post("/tickets/123/messages", map[string]any{
		"body_text":  "network ambiguous",
		"from_agent": true,
	})
	if err != nil {
		t.Fatalf("duplicate after network error should recover as success, got %v", err)
	}
	if !strings.Contains(string(data), `"id":77`) {
		t.Errorf("returned data should be the existing message, got %s", data)
	}
	if got := atomic.LoadInt32(&postCalls); got != 1 {
		t.Errorf("POST calls = %d, want exactly 1 (never double-send)", got)
	}
}

func TestClient_MessageCreateDuplicateScanFollowsCursorPages(t *testing.T) {
	var postCalls int32
	var sawSecondPage int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tickets/123/messages":
			atomic.AddInt32(&postCalls, 1)
			http.Error(w, "upstream failed after insert", http.StatusInternalServerError)
		case r.Method == http.MethodGet && r.URL.Path == "/tickets/123/messages":
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("cursor") != "page-2" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{},
					"meta": map[string]any{"next_cursor": "page-2"},
				})
				return
			}
			atomic.StoreInt32(&sawSecondPage, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":               88,
					"body_text":        "paged duplicate",
					"from_agent":       true,
					"created_datetime": time.Now().UTC().Format(time.RFC3339Nano),
				}},
				"meta": map[string]any{"next_cursor": nil},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	fastTestRetry(c)
	_, _, err := c.Post("/tickets/123/messages", map[string]any{
		"body_text":  "paged duplicate",
		"from_agent": true,
	})
	if err != nil {
		t.Fatalf("paged duplicate should recover as success, got %v", err)
	}
	if atomic.LoadInt32(&sawSecondPage) == 0 {
		t.Error("duplicate scan did not follow meta.next_cursor")
	}
	if got := atomic.LoadInt32(&postCalls); got != 1 {
		t.Errorf("POST calls = %d, want exactly 1", got)
	}
}

func TestClient_MessageCreate429RetriesAndPostsOnce(t *testing.T) {
	var postAttempts, successfulPosts, getCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/tickets/123/messages":
			attempt := atomic.AddInt32(&postAttempts, 1)
			if attempt == 1 {
				http.Error(w, "slow down", http.StatusTooManyRequests)
				return
			}
			atomic.AddInt32(&successfulPosts, 1)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 43})
		case r.Method == http.MethodGet && r.URL.Path == "/tickets/123/messages":
			atomic.AddInt32(&getCalls, 1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{},
				"meta": map[string]any{"next_cursor": nil},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	fastTestRetry(c)
	_, status, err := c.Post("/tickets/123/messages", map[string]any{
		"body_text":  "hello customer",
		"from_agent": true,
	})
	if err != nil {
		t.Fatalf("message create after 429 retry: %v", err)
	}
	if status != http.StatusCreated {
		t.Errorf("status = %d, want 201", status)
	}
	if got := atomic.LoadInt32(&postAttempts); got != 2 {
		t.Errorf("POST attempts = %d, want 2 (429 then retry)", got)
	}
	if got := atomic.LoadInt32(&successfulPosts); got != 1 {
		t.Errorf("successful posts = %d, want exactly 1", got)
	}
	if got := atomic.LoadInt32(&getCalls); got == 0 {
		t.Error("duplicate-check GET did not run before the retried POST")
	}
}

func TestClient_NonMessagePostIsNotRetriedOn5xx(t *testing.T) {
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	fastTestRetry(c)
	_, _, err := c.Post("/tags", map[string]any{"name": "x"})
	if err == nil {
		t.Fatal("expected 500 error")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Errorf("POST calls = %d, want exactly 1 (non-message POSTs are not retried on 5xx)", got)
	}
}

func TestClient_MessageCreateDoesNotRepostWhenDuplicateCheckFails(t *testing.T) {
	var postCalls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			atomic.AddInt32(&postCalls, 1)
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	fastTestRetry(c)
	_, _, err := c.Post("/tickets/123/messages", map[string]any{
		"body_text":  "hello customer",
		"from_agent": true,
	})
	if err == nil || !strings.Contains(err.Error(), "duplicate check for message-create failed; not re-sending") {
		t.Fatalf("want clear duplicate-check failure, got %v", err)
	}
	if got := atomic.LoadInt32(&postCalls); got != 1 {
		t.Errorf("POST calls = %d, want exactly 1 when duplicate check fails", got)
	}
}
