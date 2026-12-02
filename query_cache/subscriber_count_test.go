package query_cache

import (
	"testing"
	"time"
)

// OtherSubscriberCount counts only readers that joined a scan, excluding the
// scan's own subscriber. The plugin uses it to decide whether a scan whose
// originating stream closed can be cancelled or must survive for a joiner.
func TestOtherSubscriberCount_ExcludesOwnSubscriber(t *testing.T) {
	c := newTestQueryCache(t, 64, time.Hour)

	own := newTestReader(0)
	scan := startTestScan(t, c, "scan", 3600, 100, own)
	if err := scan.write(3); err != nil {
		t.Fatal(err)
	}

	if got := c.OtherSubscriberCount("scan"); got != 0 {
		t.Fatalf("right after start OtherSubscriberCount = %d, want 0 (only the own subscriber)", got)
	}
	if got := c.OtherSubscriberCount("does-not-exist"); got != 0 {
		t.Fatalf("unknown callId OtherSubscriberCount = %d, want 0", got)
	}

	joined := newTestReader(0)
	joinedDone := startQuery(c, "joined", 3600, joined)
	waitUntil(t, "the joined query subscribed", func() bool { return scan.readers() == 2 })
	if got := c.OtherSubscriberCount("scan"); got != 1 {
		t.Fatalf("after join OtherSubscriberCount = %d, want 1", got)
	}

	ended := scan.end()
	if err := waitFor(t, "joined query", joinedDone); err != nil {
		t.Fatalf("joined query: %v", err)
	}
	if err := waitFor(t, "EndSet", ended); err != nil {
		t.Fatalf("EndSet: %v", err)
	}
	joined.checkRows(t, "joined query", "scan", scan.rows)
	own.checkRows(t, "scan's own query", "scan", scan.rows)
	checkNoPins(t, c)

	// the set request is removed once EndSet completes
	if got := c.OtherSubscriberCount("scan"); got != 0 {
		t.Fatalf("after EndSet OtherSubscriberCount = %d, want 0", got)
	}
}
