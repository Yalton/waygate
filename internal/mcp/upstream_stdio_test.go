package mcp

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/waygate-ai/waygate/internal/config"
)

// stdioGetenv asks the helper stdio server for one environment variable and
// returns the "env:NAME:found:value" text it answers with.
func stdioGetenv(t *testing.T, sb *Switchboard, name string) string {
	t.Helper()
	req := fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"local__getenv","arguments":{"msg":%q}}}`, name)
	out, _ := sb.HandleJSONRPC(context.Background(), []byte(req), nil)
	s := string(out)
	i := strings.Index(s, "env:"+name+":")
	if i < 0 {
		t.Fatalf("no getenv answer for %s: %s", name, s)
	}
	s = s[i:]
	if j := strings.IndexByte(s, '"'); j >= 0 {
		s = s[:j]
	}
	return s
}

// TestStdioUpstreamGetsOnlyDeclaredEnv shows a stdio server does not inherit
// Waygate's secrets: it sees the basic process variables and its own env.
func TestStdioUpstreamGetsOnlyDeclaredEnv(t *testing.T) {
	t.Setenv("WAYGATE_ADMIN_TOKEN", "admin-secret-value")
	t.Setenv("GITHUB_PERSONAL_ACCESS_TOKEN", "pat-secret-value")
	t.Setenv("WAYGATE_TEST_PASSTHRU", "from-parent")

	sb := NewSwitchboard(config.MCPConfig{
		ToolCacheTTL: 30 * time.Second,
		Servers: map[string]config.MCPServerConfig{
			"local": {
				Transport: "stdio",
				Command:   os.Args[0],
				Args:      []string{"-test.run=TestHelperMCPStdioProcess"},
				Env: map[string]string{
					"WAYGATE_TEST_STDIO_MCP": "1",
					"DECLARED":               "yes",
				},
				TimeoutSeconds: 10,
			},
		},
	})
	defer sb.Close()

	for _, name := range []string{"WAYGATE_ADMIN_TOKEN", "GITHUB_PERSONAL_ACCESS_TOKEN", "WAYGATE_TEST_PASSTHRU"} {
		if got := stdioGetenv(t, sb, name); got != "env:"+name+":false:" {
			t.Errorf("stdio child inherited %s: %s", name, got)
		}
	}
	if got := stdioGetenv(t, sb, "DECLARED"); got != "env:DECLARED:true:yes" {
		t.Errorf("declared env missing: %s", got)
	}
	if os.Getenv("PATH") != "" {
		if got := stdioGetenv(t, sb, "PATH"); !strings.HasPrefix(got, "env:PATH:true:") {
			t.Errorf("PATH not passed to stdio child: %s", got)
		}
	}
}
