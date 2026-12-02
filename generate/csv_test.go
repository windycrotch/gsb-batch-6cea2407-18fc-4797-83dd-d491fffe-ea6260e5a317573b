package generate

import (
	"os"
	"testing"

	"github.com/chainbound/apollo/dsl"
)

func TestGenerateCsvHeaders(t *testing.T) {
	if _, err := os.Stat("../test/schema.hcl"); os.IsNotExist(err) {
		t.Skip("test fixture ../test/schema.hcl is not present in the snapshot")
	}

	schema, err := dsl.NewSchema("../test")
	if err != nil {
		t.Fatal(err)
	}

	_ = schema

	// for _, s := range schema.Contracts {
	// 	c := GenerateCsvHeader(*s)

	// 	fmt.Println(c)
	// }

}
