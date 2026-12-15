package splitcarfetcher

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// throttleBody is longer than most index reads, so a reader that ignores the status would accept it as data.
const throttleBody = `{"code": "too_many_requests", "message": "Your account has made too many requests", "status": 429}`

func fastRetries(t *testing.T) {
	t.Helper()
	prevAttempts, prevInitial, prevMax := RemoteReadMaxAttempts, RemoteReadInitialBackoff, RemoteReadMaxBackoff
	RemoteReadMaxAttempts, RemoteReadInitialBackoff, RemoteReadMaxBackoff = 4, time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() {
		RemoteReadMaxAttempts, RemoteReadInitialBackoff, RemoteReadMaxBackoff = prevAttempts, prevInitial, prevMax
	})
}

// newTestServer serves content; for each GET, respond may answer first and return true to skip serving.
func newTestServer(t *testing.T, content []byte, respond func(w http.ResponseWriter, r *http.Request, get int64) bool) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			get := gets.Add(1)
			if respond != nil && respond(w, r, get) {
				return
			}
		}
		http.ServeContent(w, r, "file.index", time.Time{}, bytes.NewReader(content))
	}))
	t.Cleanup(srv.Close)
	return srv, &gets
}

func openTestReader(t *testing.T, url string) ReaderAtCloserSize {
	t.Helper()
	rac, _, err := NewRemoteHTTPFileAsIoReaderAt(context.Background(), url)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return rac
}

func writeThrottle(w http.ResponseWriter, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(throttleBody))
}

func TestRemoteReadAtRetriesThrottledResponses(t *testing.T) {
	fastRetries(t)
	content := []byte(strings.Repeat("0123456789", 20))
	srv, gets := newTestServer(t, content, func(w http.ResponseWriter, _ *http.Request, get int64) bool {
		switch get {
		case 1:
			writeThrottle(w, http.StatusTooManyRequests)
			return true
		case 2:
			writeThrottle(w, http.StatusServiceUnavailable)
			return true
		}
		return false
	})
	rac := openTestReader(t, srv.URL)

	buf := make([]byte, 39)
	n, err := rac.ReadAt(buf, 50)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if n != len(buf) || !bytes.Equal(buf, content[50:89]) {
		t.Fatalf("read %q, want %q", buf[:n], content[50:89])
	}
	if got := gets.Load(); got != 3 {
		t.Fatalf("GET requests = %d, want 3", got)
	}
}

func TestRemoteReadAtFailsWhenThrottlingPersists(t *testing.T) {
	fastRetries(t)
	content := []byte(strings.Repeat("0123456789", 20))
	srv, gets := newTestServer(t, content, func(w http.ResponseWriter, _ *http.Request, _ int64) bool {
		writeThrottle(w, http.StatusTooManyRequests)
		return true
	})
	rac := openTestReader(t, srv.URL)

	buf := make([]byte, 39)
	_, err := rac.ReadAt(buf, 50)
	if err == nil {
		t.Fatalf("read succeeded with %q, want an error", buf)
	}
	if !strings.Contains(err.Error(), "429") {
		t.Fatalf("error %q does not name the HTTP status", err)
	}
	if got := gets.Load(); got != int64(RemoteReadMaxAttempts) {
		t.Fatalf("GET requests = %d, want %d", got, RemoteReadMaxAttempts)
	}
}

func TestRemoteReadAtDoesNotRetryClientErrors(t *testing.T) {
	fastRetries(t)
	content := []byte(strings.Repeat("0123456789", 20))
	srv, gets := newTestServer(t, content, func(w http.ResponseWriter, _ *http.Request, _ int64) bool {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(strings.Repeat("forbidden ", 10)))
		return true
	})
	rac := openTestReader(t, srv.URL)

	if _, err := rac.ReadAt(make([]byte, 39), 50); err == nil {
		t.Fatal("read succeeded, want an error")
	}
	if got := gets.Load(); got != 1 {
		t.Fatalf("GET requests = %d, want 1", got)
	}
}

func TestRemoteReadAtRejectsWrongRange(t *testing.T) {
	fastRetries(t)
	content := []byte(strings.Repeat("0123456789", 20))
	srv, _ := newTestServer(t, content, func(w http.ResponseWriter, _ *http.Request, _ int64) bool {
		w.Header().Set("Content-Range", "bytes 0-38/200")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(content[:39])
		return true
	})
	rac := openTestReader(t, srv.URL)

	if _, err := rac.ReadAt(make([]byte, 39), 50); err == nil {
		t.Fatal("read succeeded, want an error")
	}
}

func TestRemoteReadAtRejectsFullBodyForNonZeroOffset(t *testing.T) {
	fastRetries(t)
	content := []byte(strings.Repeat("0123456789", 20))
	srv, _ := newTestServer(t, content, func(w http.ResponseWriter, _ *http.Request, _ int64) bool {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(content)
		return true
	})
	rac := openTestReader(t, srv.URL)

	if _, err := rac.ReadAt(make([]byte, 39), 50); err == nil {
		t.Fatal("read succeeded, want an error")
	}
	buf := make([]byte, 10)
	if _, err := rac.ReadAt(buf, 0); err != nil {
		t.Fatalf("read at offset 0: %v", err)
	}
	if !bytes.Equal(buf, content[:10]) {
		t.Fatalf("read %q, want %q", buf, content[:10])
	}
}

func TestRemoteReadAtStopsAtEndOfFile(t *testing.T) {
	fastRetries(t)
	content := []byte(strings.Repeat("0123456789", 20))
	srv, gets := newTestServer(t, content, nil)
	rac := openTestReader(t, srv.URL)

	buf := make([]byte, 30)
	n, err := rac.ReadAt(buf, 190)
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err = %v, want io.EOF", err)
	}
	if n != 10 || !bytes.Equal(buf[:n], content[190:]) {
		t.Fatalf("read %q, want %q", buf[:n], content[190:])
	}
	if got := gets.Load(); got != 1 {
		t.Fatalf("GET requests = %d, want 1", got)
	}
}

func TestParseContentRangeStart(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int64
		ok   bool
	}{
		{"bytes 50-88/200", 50, true},
		{"bytes 0-0/7081641462", 0, true},
		{"", 0, false},
		{"bytes */200", 0, false},
		{"items 1-2/3", 0, false},
	} {
		got, err := parseContentRangeStart(tc.in)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("parseContentRangeStart(%q) = %d, %v; want %d, ok=%v", tc.in, got, err, tc.want, tc.ok)
		}
	}
}
