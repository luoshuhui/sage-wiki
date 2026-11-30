package llm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDoWithRetry_RetriesTransportEOFAndRecovers(t *testing.T) {
	restore := SetBackoffDelayForTest(func(int) time.Duration { return time.Millisecond })
	defer restore()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijack unsupported")
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			// Drop connection before sending any HTTP headers -> client.Do gets io.EOF.
			conn.Close()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"choices":[{"message":{"content":"recovered"}}],"model":"m","usage":{"total_tokens":5}}`))
	}))
	defer srv.Close()

	c, err := NewClient("openai-compatible", "sk-test", srv.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.ChatCompletionCtx(context.Background(), []Message{{Role: "user", Content: "hi"}}, CallOpts{Model: "m"})
	if err != nil {
		t.Fatalf("expected recovery after transient EOF, got: %v", err)
	}
	if resp.Content != "recovered" {
		t.Fatalf("content = %q, want recovered", resp.Content)
	}
	if got := attempts.Load(); got != 3 {
		t.Fatalf("attempts = %d, want 3", got)
	}
}

func TestDoWithRetry_PreservesEOFWhenAllAttemptsDrop(t *testing.T) {
	restore := SetBackoffDelayForTest(func(int) time.Duration { return time.Millisecond })
	defer restore()

	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err != nil {
			return
		}
		conn.Close()
	}))
	defer srv.Close()

	c, err := NewClient("openai-compatible", "sk-test", srv.URL, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.ChatCompletionCtx(context.Background(), []Message{{Role: "user", Content: "hi"}}, CallOpts{Model: "m"})
	if err == nil {
		t.Fatal("expected error after all EOF attempts")
	}
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected io.EOF wrapped in error, got: %v", err)
	}
	if got := attempts.Load(); got != 4 {
		t.Fatalf("attempts = %d, want 4", got)
	}
}
