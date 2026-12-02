package chainservice

import (
	"fmt"
	"math/big"
	"os"
	"testing"

	"github.com/chainbound/apollo/dsl"
	"github.com/chainbound/apollo/types"
)

// const (
// 	rpcUrl = "wss://arb-mainnet.g.alchemy.com/v2/5_JWUuiS1cewWFpLzRxdjgZM0yLA4Uqp"
// )

func newChainService() *ChainService {
	// ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	// defer cancel()

	// c, err := NewChainService(time.Second*20, 5).Connect(ctx, rpcUrl)
	// if err != nil {
	// 	log.Fatal(err)
	// }

	// return c
	return nil
}

func skipIfNoTestSchema(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("../test/schema.hcl"); os.IsNotExist(err) {
		t.Skip("test fixture ../test/schema.hcl is not present in the snapshot")
	}
}

func TestConnect(t *testing.T) {
}

func TestExecCallContracts(t *testing.T) {
	skipIfNoTestSchema(t)

	schema, err := dsl.NewSchema("../test")
	if err != nil {
		t.Fatal(err)
	}

	service := newChainService()
	if service == nil {
		t.Skip("live chain service not configured in this snapshot")
	}

	blocks := make(chan *big.Int)

	res := make(chan types.CallResult)
	service.RunMethodCaller(schema.QuerySchemas[0], true, blocks, res)

	// Latest block, then close
	blocks <- nil
	close(blocks)

	for res := range res {
		fmt.Println(res)
	}
}

// func TestFilterEvents(t *testing.T) {
// 	schema, err := generate.ParseV2("./test")
// 	if err != nil {
// 		t.Fatal(err)
// 	}

// 	service := newChainService()
// 	res := make(chan CallResult)
// 	maxWorkers := 32

// 	service.FilterEvents(schema, big.NewInt(10000000), big.NewInt(10000500), res, maxWorkers)

// 	count := 0
// 	for r := range res {
// 		if r.Err != nil {
// 			fmt.Println(r.Err)
// 			continue
// 		}

// 		fmt.Println(r)
// 		count++
// 		fmt.Println(count)
// 	}
// }

func TestListenForEvents(t *testing.T) {
	skipIfNoTestSchema(t)

	schema, err := dsl.NewSchema("../test")
	if err != nil {
		t.Fatal(err)
	}

	service := newChainService()
	if service == nil {
		t.Skip("live chain service not configured in this snapshot")
	}

	res := make(chan types.CallResult)

	service.ListenForEvents(schema.QuerySchemas[0], res)

	for r := range res {
		if r.Err != nil {
			fmt.Println(r.Err)
			continue
		}

		fmt.Println(r)
	}

}
