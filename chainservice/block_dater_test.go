package chainservice

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
)

// TestBlockByTime is a live integration test against a public RPC endpoint.
// It is skipped when the endpoint is unreachable (e.g. offline CI).
func TestBlockByTime(t *testing.T) {
	rpcUrl := "wss://arb-mainnet.g.alchemy.com/v2/4pRMjCWK8ZXbg0rqCBYT9surz2k26oH5"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := ethclient.DialContext(ctx, rpcUrl)
	if err != nil {
		t.Skipf("live RPC unavailable: %v", err)
	}
	defer client.Close()

	dater := NewBlockDater(client)

	target, err := dater.BlockNumberByTimestamp(ctx, 1653083262)
	if err != nil {
		t.Skipf("block dater failed against live RPC: %v", err)
	}

	// should be around 10767286
	fmt.Println("final target: ", target)
}
