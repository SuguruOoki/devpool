package ipc

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestMCPConfigIsolation(t *testing.T) {
	run := t.TempDir()
	for _, bad := range []string{"", "../mcp-test.json", "mcp-a/../mcp-test.json", "/tmp/mcp-any.json", "other.json", "mcp-123.log"} {
		if _, err := MCPConfigPath(run, bad); err == nil {
			t.Fatalf("unexpected path %q", bad)
		}
	}
	files := map[string]string{}
	for _, endpoint := range []string{"ws://127.0.0.1:1/a", "ws://127.0.0.1:2/b"} {
		name, err := WriteMCPConfig(run, endpoint)
		if err != nil {
			t.Fatal(err)
		}
		path, err := MCPConfigPath(run, name)
		if err != nil || filepath.Dir(path) != run {
			t.Fatalf("invalid path: %q %v", path, err)
		}
		files[path] = endpoint
	}
	if len(files) != 2 {
		t.Fatal("sessions used the same file")
	}
	for path, endpoint := range files {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]string
		if err := json.Unmarshal(b, &got); err != nil || len(got) != 1 || got["wsEndpoint"] != endpoint {
			t.Fatal("wrong session config")
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}
