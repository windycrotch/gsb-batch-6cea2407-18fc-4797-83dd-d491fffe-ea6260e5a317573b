package db

import (
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestGetPassiveMonitoringAgentPublicKeyRequiresMonitoring(t *testing.T) {
	mock := setUserConfigMockDB(t)
	mock.ExpectQuery(`SELECT a.server_id, a.public_key, s.credential_generation FROM agents a JOIN servers s ON a.server_id = s.id WHERE s.type = 2 AND agent_uid = \$1 AND s.allow_monitor = true`).
		WithArgs("agent-uid").
		WillReturnRows(sqlmock.NewRows([]string{"server_id", "public_key", "credential_generation"}).AddRow(91, "public-key", 5))

	serverID, publicKey, generation, err := GetPassiveMonitoringAgentPublicKey("agent-uid")
	if err != nil {
		t.Fatal(err)
	}
	if serverID != 91 || publicKey != "public-key" || generation != 5 {
		t.Fatalf("lookup = (%d, %q, %d), want (91, public-key, 5)", serverID, publicKey, generation)
	}
}

func TestGetPassiveAgentPublicKeyKeepsNonMonitoringRoutesAvailable(t *testing.T) {
	mock := setUserConfigMockDB(t)
	mock.ExpectQuery(`SELECT a.server_id, a.public_key, s.credential_generation FROM agents a JOIN servers s ON a.server_id = s.id WHERE s.type = 2 AND agent_uid = \$1$`).
		WithArgs("agent-uid").
		WillReturnRows(sqlmock.NewRows([]string{"server_id", "public_key", "credential_generation"}).AddRow(91, "public-key", 1))

	if _, _, _, err := GetPassiveAgentPublicKey("agent-uid"); err != nil {
		t.Fatal(err)
	}
}

func TestGetPassiveTerminalAgentPublicKeyRequiresTerminalAndInstalledAgent(t *testing.T) {
	mock := setUserConfigMockDB(t)
	mock.ExpectQuery(`SELECT a.server_id, a.public_key, s.credential_generation FROM agents a JOIN servers s ON a.server_id = s.id WHERE s.type = 2 AND agent_uid = \$1 AND s.allow_terminal = true AND a.status = 1`).
		WithArgs("agent-uid").
		WillReturnRows(sqlmock.NewRows([]string{"server_id", "public_key", "credential_generation"}).AddRow(91, "public-key", 9))

	serverID, publicKey, generation, err := GetPassiveTerminalAgentPublicKey("agent-uid")
	if err != nil {
		t.Fatal(err)
	}
	if serverID != 91 || publicKey != "public-key" || generation != 9 {
		t.Fatalf("lookup = (%d, %q, %d), want (91, public-key, 9)", serverID, publicKey, generation)
	}
}

func TestIsPassiveServerMonitoringEnabled(t *testing.T) {
	mock := setUserConfigMockDB(t)
	mock.ExpectQuery(`SELECT type = 2 AND allow_monitor FROM servers WHERE id = \$1`).
		WithArgs(int64(91)).
		WillReturnRows(sqlmock.NewRows([]string{"allow_monitor"}).AddRow(false))

	enabled, err := IsPassiveServerMonitoringEnabled(91)
	if err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatal("monitoring unexpectedly enabled")
	}
}
