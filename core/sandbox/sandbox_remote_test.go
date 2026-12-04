package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// --- Test helpers ---

// newTestServer creates an httptest.Server with custom handler logic.
// Returns the server and its base URL.
func newTestServer(handler http.HandlerFunc) *httptest.Server {
	return httptest.NewServer(handler)
}

// --- Execute tests ---

func TestRemoteProvider_Execute_Success(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/execute" {
			t.Errorf("path = %q, want /execute", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("auth header = %q, want Bearer test-token", r.Header.Get("Authorization"))
		}
		var req remoteExecuteRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.Script != "print('hello')" {
			t.Errorf("script = %q, want print('hello')", req.Script)
		}
		resp := remoteExecuteResponse{
			SessionID: "sess-1",
			Stdout:    "hello\n",
			ExitCode:  0,
		}
		json.NewEncoder(w).Encode(resp)
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "test-token")
	result, err := p.Execute(context.Background(), ExecRequest{
		Script:   "print('hello')",
		Language: "python",
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if result.Stdout != "hello\n" {
		t.Errorf("stdout = %q, want hello\\n", result.Stdout)
	}
	if result.ExitCode != 0 {
		t.Errorf("exit code = %d, want 0", result.ExitCode)
	}
	if result.SessionID != "sess-1" {
		t.Errorf("sessionID = %q, want sess-1", result.SessionID)
	}
}

func TestRemoteProvider_Execute_ServerError(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "internal error")
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	_, err := p.Execute(context.Background(), ExecRequest{
		Script: "test",
	})
	if err == nil {
		t.Fatal("expected error on 500 response")
	}
}

func TestRemoteProvider_Execute_ConnectionRefused(t *testing.T) {
	p := NewRemoteProvider("http://127.0.0.1:1", "")
	_, err := p.Execute(context.Background(), ExecRequest{
		Script: "test",
	})
	if err == nil {
		t.Fatal("expected error on connection refused")
	}
}

func TestRemoteProvider_Execute_CancelledContext(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Second)
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := p.Execute(ctx, ExecRequest{
		Script: "test",
	})
	if err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

func TestRemoteProvider_Execute_NoToken(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("auth header should be empty, got %q", r.Header.Get("Authorization"))
		}
		resp := remoteExecuteResponse{ExitCode: 0}
		json.NewEncoder(w).Encode(resp)
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	_, err := p.Execute(context.Background(), ExecRequest{Script: "test"})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
}

// --- CloseSession tests ---

func TestRemoteProvider_CloseSession_Success(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/session/sess-1/close" {
			t.Errorf("path = %q, want /session/sess-1/close", r.URL.Path)
		}
		if r.Method != http.MethodPost {
			t.Errorf("method = %q, want POST", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "token")
	if err := p.CloseSession("sess-1"); err != nil {
		t.Fatalf("CloseSession failed: %v", err)
	}
}

func TestRemoteProvider_CloseSession_ServerError(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	if err := p.CloseSession("nonexistent"); err == nil {
		t.Fatal("expected error on 404 response")
	}
}

func TestRemoteProvider_CloseSession_ConnectionRefused(t *testing.T) {
	p := NewRemoteProvider("http://127.0.0.1:1", "")
	if err := p.CloseSession("sess-1"); err == nil {
		t.Fatal("expected error on connection refused")
	}
}

// --- HealthCheck tests ---

func TestRemoteProvider_HealthCheck_Success(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" {
			t.Errorf("path = %q, want /health", r.URL.Path)
		}
		if r.Method != http.MethodGet {
			t.Errorf("method = %q, want GET", r.Method)
		}
		w.WriteHeader(http.StatusOK)
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "token")
	if err := p.HealthCheck(context.Background()); err != nil {
		t.Fatalf("HealthCheck failed: %v", err)
	}
}

func TestRemoteProvider_HealthCheck_Unhealthy(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	if err := p.HealthCheck(context.Background()); err == nil {
		t.Fatal("expected error on 503 response")
	}
}

func TestRemoteProvider_HealthCheck_CancelledContext(t *testing.T) {
	srv := newTestServer(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(5 * time.Second)
	})
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := p.HealthCheck(ctx); err == nil {
		t.Fatal("expected error on cancelled context")
	}
}

// --- ApplyExistingSandbox tests ---

func TestRemoteProvider_ApplyExistingSandbox_NoOp(t *testing.T) {
	p := NewRemoteProvider("http://localhost", "")
	cleanup, err := p.ApplyExistingSandbox(123, 256, 10)
	if err != nil {
		t.Fatalf("ApplyExistingSandbox failed: %v", err)
	}
	if cleanup == nil {
		t.Fatal("cleanup func should not be nil")
	}
	cleanup() // should not panic
}

// --- E4: Retry tests ---

// TestRemoteProvider_Execute_RetryOnNetworkError verifies that Execute retries
// on transient network errors (connection reset) and eventually succeeds.
// E4: weak-network resume plan — RemoteProvider zero-retry was the audit finding.
func TestRemoteProvider_Execute_RetryOnNetworkError(t *testing.T) {
	var attemptCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count := atomic.AddInt32(&attemptCount, 1)
		if count <= 2 {
			// Simulate network error by hijacking and closing the connection.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Fatal("server doesn't support hijacking")
			}
			conn, _, _ := hj.Hijack()
			conn.Close()
			return
		}
		// Third attempt: success
		json.NewEncoder(w).Encode(remoteExecuteResponse{ExitCode: 0, Stdout: "ok"})
	}))
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	p.retryDelay = 1 * time.Millisecond // speed up test
	result, err := p.Execute(context.Background(), ExecRequest{Script: "test"})
	if err != nil {
		t.Fatalf("Execute failed after retries: %v", err)
	}
	if result.ExitCode != 0 {
		t.Errorf("exit code = %d, want 0", result.ExitCode)
	}
	if atomic.LoadInt32(&attemptCount) != 3 {
		t.Errorf("attempt count = %d, want 3", atomic.LoadInt32(&attemptCount))
	}
}

// TestRemoteProvider_Execute_RetryExhausted verifies that Execute returns an
// error when all retry attempts fail.
func TestRemoteProvider_Execute_RetryExhausted(t *testing.T) {
	p := NewRemoteProvider("http://127.0.0.1:1", "") // unreachable
	p.retryDelay = 1 * time.Millisecond
	_, err := p.Execute(context.Background(), ExecRequest{Script: "test"})
	if err == nil {
		t.Fatal("expected error when all retries exhausted")
	}
}

// TestRemoteProvider_Execute_NoRetryOnHTTPError verifies that HTTP non-200
// responses do not trigger retries — only network errors do.
func TestRemoteProvider_Execute_NoRetryOnHTTPError(t *testing.T) {
	var attemptCount int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attemptCount, 1)
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "internal error")
	}))
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	p.retryDelay = 1 * time.Millisecond
	_, err := p.Execute(context.Background(), ExecRequest{Script: "test"})
	if err == nil {
		t.Fatal("expected error on 500 response")
	}
	if atomic.LoadInt32(&attemptCount) != 1 {
		t.Errorf("attempt count = %d, want 1 (no retry on HTTP error)", atomic.LoadInt32(&attemptCount))
	}
}

// TestRemoteProvider_Execute_RetryCancelledDuringBackoff verifies that context
// cancellation during retry backoff is respected.
func TestRemoteProvider_Execute_RetryCancelledDuringBackoff(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			t.Fatal("server doesn't support hijacking")
		}
		conn, _, _ := hj.Hijack()
		conn.Close()
	}))
	defer srv.Close()

	p := NewRemoteProvider(srv.URL, "")
	p.retryDelay = 5 * time.Second // long backoff so cancellation triggers
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := p.Execute(ctx, ExecRequest{Script: "test"})
	if err == nil {
		t.Fatal("expected error on cancelled context during backoff")
	}
}
