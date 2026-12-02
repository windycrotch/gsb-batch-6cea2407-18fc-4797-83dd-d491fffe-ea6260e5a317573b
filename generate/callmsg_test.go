package generate

import (
	"fmt"
	"os"
	"testing"

	"github.com/chainbound/apollo/dsl"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

func TestBuildInput(t *testing.T) {
	if _, err := os.Stat("../test/schema.hcl"); os.IsNotExist(err) {
		t.Skip("test fixture ../test/schema.hcl is not present in the snapshot")
	}

	schema, err := dsl.NewSchema("../test")
	if err != nil {
		t.Fatal(err)
	}

	if len(schema.QuerySchemas[0].ContractSchemas[0].Methods) == 0 {
		return
	}

	method := schema.QuerySchemas[0].ContractSchemas[0].Methods[0]
	file, err := os.Open("../test/erc20.abi.json")
	if err != nil {
		t.Fatal(err)
	}

	abi, err := abi.JSON(file)
	if err != nil {
		t.Fatal(err)
	}

	input, err := BuildCallInput(method, abi)
	if err != nil {
		t.Fatal(err)
	}

	fmt.Println("Input:", common.Bytes2Hex(input))
}
