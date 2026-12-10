//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package execution

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAmpEngine_CancellationKillsProcessGroup(t *testing.T) {
	fake := newFakeAmp(t, "hang", ampInitOnlyStream)
	engine := startAmpEngine(t, "anthropic/m")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(fake.log + ".started"); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()

	start := time.Now()
	resp, err := engine.Execute(ctx, &ExecutionRequest{Message: "x"})
	require.NoError(t, err)
	// Below cmd.WaitDelay: the process group, not the pipe timeout, ends the run.
	assert.Less(t, time.Since(start), 4*time.Second)
	assert.False(t, resp.Success)
	assert.Contains(t, resp.ErrorMsg, "trial canceled")
	assert.Equal(t, "T-hang", resp.SessionID)

	raw, err := os.ReadFile(fake.log + ".child")
	require.NoError(t, err)
	child, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	require.NoError(t, err)
	assert.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(child, 0), syscall.ESRCH)
	}, 5*time.Second, 20*time.Millisecond, "subprocess started by amp must be killed")
}
