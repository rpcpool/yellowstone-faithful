package main

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/rpcpool/yellowstone-faithful/blocktimeindex"
	"github.com/rpcpool/yellowstone-faithful/gsfa"
	"github.com/rpcpool/yellowstone-faithful/metrics"
)

func TestAvailableIndexesSeparatesGsfaFromTheRest(t *testing.T) {
	epoch := &Epoch{epoch: 1102, blocktimeindex: &blocktimeindex.Index{}}

	available := epoch.AvailableIndexes()
	if available[IndexKindGsfa] {
		t.Error("an epoch without a gsfa reader must not report the index as available")
	}
	if !available[IndexKindSlotToBlocktime] {
		t.Error("an opened blocktime index must be reported as available")
	}

	epoch.gsfaReader = &gsfa.GsfaReader{}
	if !epoch.AvailableIndexes()[IndexKindGsfa] {
		t.Error("an opened gsfa reader must be reported as available")
	}
}

func TestMarkEpochMetrics(t *testing.T) {
	epoch := &Epoch{epoch: 991102, gsfaReader: &gsfa.GsfaReader{}}

	markEpochAvailable(epoch)
	if got := testutil.ToFloat64(metrics.EpochIndexAvailable.WithLabelValues("991102", IndexKindGsfa)); got != 1 {
		t.Errorf("gsfa gauge = %v, want 1 for a loaded epoch", got)
	}
	if got := testutil.ToFloat64(metrics.EpochIndexAvailable.WithLabelValues("991102", IndexKindSigToCid)); got != 0 {
		t.Errorf("sig_to_cid gauge = %v, want 0 for an index that was not opened", got)
	}

	markEpochUnavailable(epoch.Epoch())
	if got := testutil.ToFloat64(metrics.EpochIndexAvailable.WithLabelValues("991102", IndexKindGsfa)); got != 0 {
		t.Errorf("gsfa gauge = %v, want 0 after the epoch is dropped", got)
	}
}
