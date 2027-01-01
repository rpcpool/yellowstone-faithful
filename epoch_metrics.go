package main

import (
	"fmt"

	"github.com/rpcpool/yellowstone-faithful/metrics"
)

// markEpochAvailable publishes the epoch as served, together with the set of
// indexes it was able to open. Tooling that ships indexes to this server reads
// the per-index gauge to tell "delivered and loaded" from "delivered only".
func markEpochAvailable(epoch *Epoch) {
	label := fmt.Sprintf("%d", epoch.Epoch())
	metrics.EpochsAvailable.WithLabelValues(label).Set(1)
	available := epoch.AvailableIndexes()
	for _, kind := range AllIndexKinds() {
		value := float64(0)
		if available[kind] {
			value = 1
		}
		metrics.EpochIndexAvailable.WithLabelValues(label, kind).Set(value)
	}
}

// markEpochUnavailable zeroes the epoch and every index of it. The series are
// kept rather than deleted so that an epoch disappearing stays visible.
func markEpochUnavailable(epochNumber uint64) {
	label := fmt.Sprintf("%d", epochNumber)
	metrics.EpochsAvailable.WithLabelValues(label).Set(0)
	for _, kind := range AllIndexKinds() {
		metrics.EpochIndexAvailable.WithLabelValues(label, kind).Set(0)
	}
}
