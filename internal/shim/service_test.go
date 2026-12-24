package shim

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SuguruOoki/devpool/internal/config"
)

func TestViteEntryPoints(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"scripts":{"dev":"vite"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	project := &config.Project{ServerProfile: "vite"}
	for _, tc := range []struct {
		command string
		port    int
		reject  bool
	}{
		{"pnpm dev", 5173, false},
		{"pnpm run dev --port=4321", 4321, false},
		{"pnpm exec vite --host 127.0.0.1 --port 4312", 4312, false},
		{"node --max-old-space-size=1024 node_modules/vite/bin/vite.js", 5173, false},
		{"pnpm exec vite build", 0, false},
		{"pnpm exec vite preview", 0, false},
		{"pnpm --filter ui dev", 0, false},
		{"pnpm dev --help", 0, false},
		{"node -e node_modules/vite/bin/vite.js", 0, false},
		{"pnpm exec vite --port 1234 --port 5678", 0, true},
		{"pnpm dev --host", 0, true},
		{"pnpm dev --host 0.0.0.0", 0, true},
		{"pnpm exec vite --config elsewhere.ts", 0, true},
	} {
		t.Run(tc.command, func(t *testing.T) {
			args := strings.Fields(tc.command)
			got := MatchServer(args[0], args[1:], root, project, root)
			if (got.Reject != "") != tc.reject || !tc.reject && (got.Port != tc.port || (got.Role == "vite") != (tc.port > 0)) {
				t.Fatal(got)
			}
		})
	}
	if s := MatchServer("pnpm", []string{"dev"}, root, &config.Project{}, root); s.Role != "" {
		t.Fatal("routed without opt-in", s)
	}
	if err := os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"scripts":{"dev":"vite && echo done"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if s := MatchServer("pnpm", []string{"dev"}, root, project, root); s.Role != "" {
		t.Fatal("routed shell script", s)
	}
}

func TestViteInputsArePrivate(t *testing.T) {
	root := t.TempDir()
	read := func(value string) ServerInputs {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, ".env"), []byte("SAMPLE="+value), 0600); err != nil {
			t.Fatal(err)
		}
		in, err := InspectServer(viteArgs(nil), root, "head", root, []string{"vite"}, []string{"EXAMPLE=private"})
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	a, b := read("initial"), read("changed")
	raw, err := json.Marshal(a)
	if err != nil || a.Key == b.Key || string(raw) != `{"role":"vite","watch":true,"port":5173}` {
		t.Fatalf("unexpected public metadata or stale key: %s, %v", raw, err)
	}
}
