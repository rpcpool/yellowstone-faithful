package indexes_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/ipfs/go-cid"
	"github.com/multiformats/go-multihash"
	"github.com/rpcpool/yellowstone-faithful/indexes"
	splitcarfetcher "github.com/rpcpool/yellowstone-faithful/split-car-fetcher"
	"github.com/stretchr/testify/require"
)

// A remote sig-to-cid lookup must find every key when the server throttles some reads.
func TestSigToCidRemoteLookupSurvivesThrottling(t *testing.T) {
	prevAttempts, prevInitial, prevMax := splitcarfetcher.RemoteReadMaxAttempts, splitcarfetcher.RemoteReadInitialBackoff, splitcarfetcher.RemoteReadMaxBackoff
	splitcarfetcher.RemoteReadMaxAttempts, splitcarfetcher.RemoteReadInitialBackoff, splitcarfetcher.RemoteReadMaxBackoff = 20, time.Microsecond, time.Microsecond
	t.Cleanup(func() {
		splitcarfetcher.RemoteReadMaxAttempts, splitcarfetcher.RemoteReadInitialBackoff, splitcarfetcher.RemoteReadMaxBackoff = prevAttempts, prevInitial, prevMax
	})

	rootCid, err := cid.Parse("bafyreids2hw6eynl4vag3cdp535sxz6zp6tedhuv6xu3k3rze3fskqy4yy")
	require.NoError(t, err)
	const numItems = 50_000
	writer, err := indexes.NewWriter_SigToCid(1, rootCid, indexes.NetworkMainnet, t.TempDir(), numItems)
	require.NoError(t, err)
	sigs := make([]solana.Signature, numItems)
	cids := make([]cid.Cid, numItems)
	for i := range sigs {
		sigs[i] = newRandomSignature()
		h, err := multihash.Sum(fmt.Appendf(nil, "tx-%d", i), multihash.SHA2_256, -1)
		require.NoError(t, err)
		cids[i] = cid.NewCidV1(cid.DagCBOR, h)
		require.NoError(t, writer.Put(sigs[i], cids[i]))
	}
	require.NoError(t, writer.SealAndClose(context.Background(), t.TempDir()))
	file, err := os.Open(writer.GetFilepath())
	require.NoError(t, err)
	t.Cleanup(func() { file.Close() })

	// Every third GET gets a throttle response with a body longer than an index entry.
	var gets, throttled atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && gets.Add(1)%3 == 0 {
			throttled.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code": "too_many_requests", "message": "Your account has made too many requests", "status": 429}`))
			return
		}
		http.ServeContent(w, r, "sig-to-cid.index", time.Time{}, file)
	}))
	t.Cleanup(srv.Close)

	rac, _, err := splitcarfetcher.NewRemoteHTTPFileAsIoReaderAt(context.Background(), srv.URL)
	require.NoError(t, err)
	reader, err := indexes.OpenWithReader_SigToCid(rac)
	require.NoError(t, err)

	for i := 0; i < 200; i++ {
		k := i * 241 % numItems
		got, err := reader.Get(sigs[k])
		require.NoError(t, err, "lookup %d", i)
		require.Equal(t, cids[k], got, "lookup %d", i)
	}
	require.NotZero(t, throttled.Load())
}
