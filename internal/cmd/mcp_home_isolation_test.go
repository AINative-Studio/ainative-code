package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestMCPTests_NeverWriteRealHomeConfig is the regression test for
// ainative-code#187: internal/cmd's MCP tests were writing fixtures into
// the developer's real $HOME/.mcp.json.
//
// Root cause: mcpRegistry is constructed once, in mcp.go's package init(),
// via mcp.NewRegistry() -> NewConfigManager("") -> os.UserHomeDir(). init()
// functions run before TestMain, so setting MCP_CONFIG_PATH (or even $HOME)
// from inside a test — or from TestMain itself — is too late: mcpRegistry
// has already bound its configManager to the real home path by the time any
// test code runs. (Verified empirically: a naive t.Setenv("HOME", ...) in a
// test body still wrote to the real ~/.mcp.json.)
//
// The fix (see TestMain in mcp_test_main_test.go) re-constructs mcpRegistry
// after MCP_CONFIG_PATH is set, which is legal because mcpRegistry is an
// ordinary package-level var, not fixed at init(). This test proves that
// reconstruction actually redirects writes away from the real home.
func TestMCPTests_NeverWriteRealHomeConfig(t *testing.T) {
	realHome, err := os.UserHomeDir()
	require.NoError(t, err)
	realConfigPath := filepath.Join(realHome, ".mcp.json")

	var before []byte
	if b, statErr := os.ReadFile(realConfigPath); statErr == nil {
		before = b
	}

	mcpServerName = "home-isolation-regression-test-server"
	mcpServerURL = "http://127.0.0.1:1"
	mcpServerTimeout = 0
	mcpServerHeaders = nil

	err = runAddServer(mcpCmd, nil)
	require.NoError(t, err)

	after, statErr := os.ReadFile(realConfigPath)
	if statErr != nil {
		require.True(t, os.IsNotExist(statErr), "unexpected error reading real home config: %v", statErr)
		require.Nil(t, before, "real home config existed before the test but is unreadable after — investigate before trusting this pass")
		return
	}
	require.Equal(t, string(before), string(after), "runAddServer must never modify the developer's real $HOME/.mcp.json")
}
