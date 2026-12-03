package messages

import (
	"sync"
)

// NewStateCacheForTest exposes newCache to the external test package.
var NewStateCacheForTest = newCache

// NewCountCacheForTest exposes newCountCache to the external test package.
var NewCountCacheForTest = newCountCache

// NewHashingWorkerForTest exposes newHashingWorker to the external test package.
var NewHashingWorkerForTest = newHashingWorker

// StateCacheKeyForTest exposes the state cache key layout to the external test package.
var StateCacheKeyForTest = stateCacheKey

// CountCacheKeyVersionForTest exposes the list-total cache key namespace to the external test package.
const CountCacheKeyVersionForTest = countCacheKeyVersion

// CountCacheKeyForTest exposes the storage key Count uses for this filter to the external test package.
func (f *SelectFilter) CountCacheKeyForTest() string {
	return countCacheKey(f.hash())
}

var (
	sharedTestMetricsOnce sync.Once
	sharedTestMetrics     *metrics
)

// SharedTestMetrics returns the process-wide metrics instance used by tests.
// newMetrics registers collectors with the default Prometheus registry, so a
// single instance must be shared by every test environment in the binary.
func SharedTestMetrics() *metrics {
	sharedTestMetricsOnce.Do(func() {
		sharedTestMetrics = newMetrics()
	})

	return sharedTestMetrics
}
