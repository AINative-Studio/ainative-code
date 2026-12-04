package cmd

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AINative-studio/ainative-code/internal/mcp"
)

// TestMain isolates every test in this package from the developer's real
// $HOME/.mcp.json (ainative-code#187).
//
// mcpRegistry is constructed once, in mcp.go's package init(), before
// TestMain or any individual test ever runs. Setting MCP_CONFIG_PATH here
// is therefore not enough by itself: the already-constructed mcpRegistry's
// configManager is already bound to the real home path. The fix is to
// rebuild mcpRegistry — an ordinary package-level var, safe to reassign
// from a test file in the same package — after the env var is set, so
// every test observes a registry pointed at an isolated temp config.
func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "ainative-code-mcp-test-*")
	if err != nil {
		panic("mcp_test_main_test.go: failed to create isolated test config dir: " + err.Error())
	}
	defer os.RemoveAll(tmpDir)

	configPath := filepath.Join(tmpDir, ".mcp.json")
	os.Setenv("MCP_CONFIG_PATH", configPath)

	mcpRegistry = mcp.NewRegistry(1 * time.Minute)

	os.Exit(m.Run())
}
