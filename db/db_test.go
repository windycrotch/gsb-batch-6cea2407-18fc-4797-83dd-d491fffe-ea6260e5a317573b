package db

import (
	"context"
	"net"
	"testing"
	"time"
)

func newDB() *DB {
	return NewDB(DbSettings{
		Host:     "172.17.0.2",
		User:     "chainreader",
		Password: "chainreader",
		Name:     "postgres",
	})
}

// TestConnect is a live Postgres integration test. It skips when no database
// is reachable instead of calling log.Fatal (which would abort the whole test
// binary).
func TestConnect(t *testing.T) {
	// Fast pre-flight so an unreachable Docker-bridge address does not burn
	// the OS TCP retransmit timeout inside sql.Open/Ping.
	dialer := net.Dialer{Timeout: time.Second}
	conn, err := dialer.Dial("tcp", "172.17.0.2:5432")
	if err != nil {
		t.Skipf("postgres not reachable: %v", err)
	}
	_ = conn.Close()

	d := newDB()
	pdb, err := d.Connect()
	if err != nil {
		t.Skipf("postgres not available: %v", err)
	}
	defer pdb.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := pdb.Ping(ctx); err != nil {
		t.Skipf("postgres ping failed: %v", err)
	}
}

func TestCreateTable(t *testing.T) {
	// db := newDB()
	// schema, err := generate.ParseV2("../schema.v2.yml")
	// if err != nil {
	// 	t.Fatal(err)
	// }

	// ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	// defer cancel()

	// for _, s := range schema.Contracts {
	// 	err = db.CreateTable(ctx, *s)
	// 	if err != nil {
	// 		t.Fatal(err)
	// 	}
	// }

}

// TestOrderedKeys verifies stable column ordering with sorted fallback.
func TestOrderedKeys(t *testing.T) {
	m := map[string]string{
		"zeta":   "1",
		"alpha":  "2",
		"middle": "3",
	}

	got := orderedKeys(m, []string{"alpha", "zeta"})
	want := []string{"alpha", "zeta", "middle"}
	if len(got) != len(want) {
		t.Fatalf("orderedKeys = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("orderedKeys = %v, want %v", got, want)
		}
	}

	// No registered order => fully sorted.
	got = orderedKeys(m, nil)
	want = []string{"alpha", "middle", "zeta"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("nil-order keys = %v, want %v", got, want)
		}
	}
}
