package types

import "github.com/ethereum/go-ethereum/common"

type Chain string

const (
	ETHEREUM Chain = "ethereum"
	AVAX     Chain = "avax"
	ARBITRUM Chain = "arbitrum"
	OPTIMISM Chain = "optimism"
	POLYGON  Chain = "polygon"
	FANTOM   Chain = "fantom"
)

// Main program options, provided as cli arguments
type ApolloOpts struct {
	Realtime   bool
	Hybrid     bool
	Db         bool
	Csv        bool
	Stdout     bool
	Interval   int64
	StartBlock int64
	EndBlock   int64
	RateLimit  int
	Chain      string
	LogLevel   int
	LogParts   int

	// Hybrid tuning. Zero values are replaced with sane defaults by the
	// hybrid runner constructor.
	// ShardBlocks is the maximum inclusive block span of one backfill shard.
	ShardBlocks int64
	// ShardRetries is the number of extra attempts for a failed shard.
	ShardRetries int
	// MaxReconnects is the number of reconnect/catch-up rounds allowed for
	// a live subscription before the process exits non-zero.
	MaxReconnects int
	// ReconnectBackoffSeconds is the base delay (seconds) between reconnect
	// attempts; the delay grows exponentially per attempt.
	ReconnectBackoffSeconds int
	// ShardBackoffMillis is the base delay (milliseconds) between shard
	// retries; the delay grows exponentially per attempt.
	ShardBackoffMillis int
	// PollIntervalSeconds is the polling interval used when the RPC endpoint
	// does not support log subscriptions (HTTP-only). Zero disables polling
	// fallback tuning and uses the default.
	PollIntervalSeconds int
	// StateDir is the directory used for per-query shard checkpoints. A
	// non-empty directory enables resume after a process restart.
	StateDir string
}

type ResultType int

const (
	Event ResultType = iota
	GlobalEvent
	Method
)

type CallResult struct {
	Err        error
	Chain      Chain
	Type       ResultType
	QueryName  string
	Identifier string
	// EventName can be used to differentiate between events
	// in the final output when recording multiple events
	EventName       string
	ContractAddress common.Address
	BlockNumber     uint64
	BlockHash       common.Hash

	Timestamp uint64
	TxSender  common.Address
	TxIndex   uint
	TxHash    common.Hash
	Inputs    map[string]any
	Outputs   map[string]any
}
