package splitcarfetcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/goware/urlx"
)

// NewRemoteHTTPFileAsIoReaderAt returns a ReaderAtCloser for a remote file.
// The returned ReaderAtCloser is backed by a http.Client.
func NewRemoteHTTPFileAsIoReaderAt(ctx context.Context, url string) (ReaderAtCloserSize, int64, error) {
	// send a request to the server to get the file size:
	contentLength, err := GetContentSizeWithHeadOrZeroRange(url)
	if err != nil {
		return nil, 0, err
	}
	if contentLength == 0 {
		return nil, 0, fmt.Errorf("missing Content-Length/Content-Range header, or file is empty")
	}

	// Create a cache with a default expiration time of 5 minutes, and which
	// purges expired items every 10 minutes
	rr := &HTTPSingleFileRemoteReaderAt{
		url:           url,
		contentLength: contentLength,
		client:        globalHTTPClient,
	}
	_, err = urlx.Parse(url)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to parse URL %q: %w", url, err)
	}

	return rr, contentLength, nil
}

var globalHTTPClient *http.Client

func init() {
	globalHTTPClient = NewHTTPClient()
}

type HTTPSingleFileRemoteReaderAt struct {
	url           string
	contentLength int64
	client        *http.Client
}

// Close implements io.Closer.
func (r *HTTPSingleFileRemoteReaderAt) Close() error {
	r.client.CloseIdleConnections()
	return nil
}

// Size returns the size of the file.
func (r *HTTPSingleFileRemoteReaderAt) Size() int64 {
	return r.contentLength
}

func (r *HTTPSingleFileRemoteReaderAt) ReadAt(p []byte, off int64) (n int, err error) {
	if off >= r.contentLength {
		return 0, io.EOF
	}
	want := p
	if remaining := r.contentLength - off; int64(len(want)) > remaining {
		want = want[:remaining]
	}
	n, err = remoteReadAt(r.client, r.url, want, off)
	if err != nil {
		return n, fmt.Errorf("failed to read remote file at offset %d: %w", off, err)
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

var (
	// RemoteReadMaxAttempts is how many times a range read is tried before it fails.
	RemoteReadMaxAttempts = 6
	// RemoteReadInitialBackoff is the wait before the first retry; it doubles on each retry.
	RemoteReadInitialBackoff = 200 * time.Millisecond
	// RemoteReadMaxBackoff caps the wait between retries, including a Retry-After value.
	RemoteReadMaxBackoff = 10 * time.Second
)

// errRetryable marks a failed attempt that remoteReadAt may try again.
type errRetryable struct {
	err        error
	retryAfter time.Duration
}

func (e *errRetryable) Error() string { return e.err.Error() }
func (e *errRetryable) Unwrap() error { return e.err }

// remoteReadAt fills p with the bytes at off. It fails unless the server returns exactly that range.
func remoteReadAt(client *http.Client, url string, p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	backoff := RemoteReadInitialBackoff
	var lastErr error
	for attempt := 1; attempt <= RemoteReadMaxAttempts; attempt++ {
		n, err := remoteReadAtOnce(client, url, p, off)
		if err == nil {
			return n, nil
		}
		var retryable *errRetryable
		if !errors.As(err, &retryable) {
			return 0, err
		}
		lastErr = err
		if attempt == RemoteReadMaxAttempts {
			break
		}
		wait := backoff
		if retryable.retryAfter > wait {
			wait = retryable.retryAfter
		}
		if wait > RemoteReadMaxBackoff {
			wait = RemoteReadMaxBackoff
		}
		time.Sleep(wait + time.Duration(rand.Int63n(int64(wait)/4+1)))
		backoff *= 2
	}
	return 0, fmt.Errorf("range read of %d bytes at offset %d failed after %d attempts: %w", len(p), off, RemoteReadMaxAttempts, lastErr)
}

func remoteReadAtOnce(client *http.Client, url string, p []byte, off int64) (int, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Connection", "keep-alive")
	req.Header.Set("Keep-Alive", "timeout=600")
	end := off + int64(len(p)) - 1
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end))

	resp, err := client.Do(req)
	if err != nil {
		return 0, &errRetryable{err: err}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusPartialContent:
		start, err := parseContentRangeStart(resp.Header.Get("Content-Range"))
		if err != nil {
			return 0, err
		}
		if start != off {
			return 0, fmt.Errorf("server returned range starting at %d, requested %d", start, off)
		}
	case resp.StatusCode == http.StatusOK && off == 0:
		// The server ignored Range and sent the whole file; its first bytes are the ones requested.
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		drainBody(resp.Body)
		return 0, &errRetryable{
			err:        fmt.Errorf("unexpected HTTP status %s", resp.Status),
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	default:
		drainBody(resp.Body)
		return 0, fmt.Errorf("unexpected HTTP status %s", resp.Status)
	}

	n, err := io.ReadFull(resp.Body, p)
	if err != nil {
		return 0, &errRetryable{err: fmt.Errorf("short read: expected %d bytes, got %d: %w", len(p), n, err)}
	}
	return n, nil
}

// parseContentRangeStart returns the first byte offset of a "bytes start-end/size" header.
func parseContentRangeStart(v string) (int64, error) {
	rest, ok := strings.CutPrefix(v, "bytes ")
	if !ok {
		return 0, fmt.Errorf("invalid Content-Range header %q", v)
	}
	startStr, _, ok := strings.Cut(rest, "-")
	if !ok {
		return 0, fmt.Errorf("invalid Content-Range header %q", v)
	}
	start, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid Content-Range header %q: %w", v, err)
	}
	return start, nil
}

// parseRetryAfter reads a Retry-After header in seconds; it returns 0 for other forms.
func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// drainBody reads a little of an error body so the connection can be reused.
func drainBody(body io.Reader) {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 64<<10))
}
