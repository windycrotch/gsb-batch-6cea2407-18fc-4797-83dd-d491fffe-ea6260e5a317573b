//go:build !race && !windows

package core

import (
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestSignalTriggersCoordinatedStop verifies the production Ctrl-C path: a
// real OS SIGINT delivered to the process is received by handleSignals and
// drives Bgpipe.RequestStop to completion (stopDone closes). The platform
// / Windows equivalent is covered by the end-to-end shell sample and by the
// stages-level stop tests that invoke RequestStop directly.
//
// NB: excluded from -race builds together with lifecycle_test.go because the
// bgpfix Pipe.Stop() event/close race is flagged by the race detector there
// (recover() makes it runtime-safe).
func TestSignalTriggersCoordinatedStop(t *testing.T) {
	repo := map[string]NewStage{
		"test": func(base *StageBase) Stage {
			d := &dummyStage{StageBase: base}
			base.Options.IsProducer = true
			return d // default Run blocks on the stage context
		},
	}
	b := newTestBgpipe(repo)
	s, err := b.AddStage(1, "test")
	require.NoError(t, err)
	s.Options.StopTimeout = time.Second

	require.NoError(t, b.AttachStages())
	b.Pipe.Options.OnStart(b.onStart)

	b.Pipe.Start()
	drainPipe(b.Pipe)

	require.Eventually(t, s.Running, 2*time.Second, 10*time.Millisecond)

	go b.handleSignals()

	// send SIGINT to ourselves, exactly as an operator pressing Ctrl-C
	require.NoError(t, syscall.Kill(syscall.Getpid(), syscall.SIGINT))

	select {
	case <-b.stopDone:
	case <-time.After(15 * time.Second):
		t.Fatal("coordinated shutdown did not complete after SIGINT")
	}
	require.True(t, b.Stopping())

	b.Pipe.Stop()
}
